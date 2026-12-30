package cell

import (
	"fmt"
	"sync"
)

// AugDictDiffFunc receives changed leaves in key order. A nil oldValueExtra or
// newValueExtra means that the key is absent from that side of the diff. The
// slices contain the raw extra followed by the value.
type AugDictDiffFunc func(key *Cell, oldValueExtra, newValueExtra *Slice) error

// AugDictDiffView is one changed augmented-dictionary leaf. The value slices
// contain the raw extra followed by the value. All three slices are borrowed
// and valid only until the callback returns; call ToCell or copy their contents
// to retain them.
type AugDictDiffView struct {
	Key           Slice
	OldValueExtra Slice
	NewValueExtra Slice
	HasOld        bool
	HasNew        bool
}

// AugDictDiffViewFunc receives borrowed changed-leaf views.
type AugDictDiffViewFunc func(AugDictDiffView) error

// AugDictDiffRawView is one changed augmented-dictionary leaf with the key
// exposed as borrowed packed bits. Key, OldValueExtra and NewValueExtra are
// read-only, valid only until the callback returns, and must not be retained;
// the first KeyBits bits of Key are significant.
//
// Unlike AugDictDiffView, this form does not materialize or hash a temporary
// Cell for the key. It is intended for validation paths that either do not use
// the key or only decode it on an error path.
type AugDictDiffRawView struct {
	Key           []byte
	KeyBits       uint
	OldValueExtra Slice
	NewValueExtra Slice
	HasOld        bool
	HasNew        bool
}

// AugDictDiffRawViewFunc receives a borrowed raw-key diff view.
type AugDictDiffRawViewFunc func(AugDictDiffRawView) error

// ScanDiff compares two HashmapAug tries structurally and visits their changed
// leaves in key order. Equal subtrees are skipped by hash. When
// checkOtherAugmentation is set, every changed node in other has its stored
// augmentation checked in the same traversal.
func (d *AugmentedDictionary) ScanDiff(other *AugmentedDictionary, checkOtherAugmentation bool, fn AugDictDiffFunc, options ...DictDiffOption) error {
	if fn == nil {
		return fmt.Errorf("augmented dictionary diff callback is required")
	}
	return d.ScanDiffRaw(other, checkOtherAugmentation, func(view AugDictDiffRawView) error {
		values := [2]Slice{view.OldValueExtra, view.NewValueExtra}
		var left, right *Slice
		if view.HasOld {
			left = &values[0]
		}
		if view.HasNew {
			right = &values[1]
		}
		return fn(ownedDictKey(view.Key, view.KeyBits), left, right)
	}, options...)
}

// ScanDiffBorrowed is ScanDiff without materializing a key Cell for every
// changed leaf. Every Slice in the view is borrowed and must not be retained
// after the callback returns.
func (d *AugmentedDictionary) ScanDiffBorrowed(other *AugmentedDictionary, checkOtherAugmentation bool, fn AugDictDiffViewFunc, options ...DictDiffOption) error {
	if fn == nil {
		return fmt.Errorf("augmented dictionary diff callback is required")
	}
	if d.keySz != other.keySz {
		return fmt.Errorf("cannot compare augmented dictionaries with different key sizes")
	}

	walk := augDictDiffWalk{
		keySz:          d.keySz,
		newAug:         other.aug,
		checkNew:       checkOtherAugmentation,
		viewFn:         fn,
		checkCanonical: dictDiffChecksCanonicalLabels(options),
	}
	oldTrace := combinedCellTrace(d.root, d.trace)
	newTrace := combinedCellTrace(other.root, other.trace)
	if err := walk.node(d.root, oldTrace, other.root, newTrace, d.keySz, 0, 0); err != nil {
		return fmt.Errorf("failed to scan augmented dictionary diff: %w", err)
	}
	return nil
}

// ScanDiffRaw is ScanDiffBorrowed without materializing or hashing a key Cell.
// The callback receives the key as borrowed packed bits.
func (d *AugmentedDictionary) ScanDiffRaw(other *AugmentedDictionary, checkOtherAugmentation bool, fn AugDictDiffRawViewFunc, options ...DictDiffOption) error {
	if fn == nil {
		return fmt.Errorf("augmented dictionary diff callback is required")
	}
	if d.keySz != other.keySz {
		return fmt.Errorf("cannot compare augmented dictionaries with different key sizes")
	}

	walk := augDictDiffWalk{
		keySz:          d.keySz,
		newAug:         other.aug,
		checkNew:       checkOtherAugmentation,
		rawFn:          fn,
		checkCanonical: dictDiffChecksCanonicalLabels(options),
	}
	oldTrace := combinedCellTrace(d.root, d.trace)
	newTrace := combinedCellTrace(other.root, other.trace)
	if err := walk.node(d.root, oldTrace, other.root, newTrace, d.keySz, 0, 0); err != nil {
		return fmt.Errorf("failed to scan augmented dictionary diff: %w", err)
	}
	return nil
}

// ScanDiffParallel is ScanDiff with shared forks at and below key depth
// scanDiffFrontierBits scanned on up to workers goroutines. The scan's
// observable effect in a collation is the reads it records — the validator's
// augmentation checks replayed so their cells reach the proof — and a set of
// reads is the same in any order. fn is called from the workers and must be
// safe for that; the collator passes one that does nothing. Errors keep the
// sequential priority: every fork reports its left error before its right one,
// regardless of completion order.
//
// The walk is one of the five tasks of the collation's validation closure and,
// on a queue thousands of entries deep, the slowest: two tries of that size
// scanned in lockstep with an augmentation check at every changed fork, on
// one goroutine. Like the account closure it splits by subtree, and for the
// same reason pays off: the work is parsing and loading siblings the
// collation never touched.
func (d *AugmentedDictionary) ScanDiffParallel(other *AugmentedDictionary, checkOtherAugmentation bool, fn AugDictDiffFunc, workers int, options ...DictDiffOption) error {
	return d.scanDiffParallelAt(other, checkOtherAugmentation, fn, workers, scanDiffFrontierBits, options...)
}

// ScanDiffParallelBorrowed is the borrowed-view form of ScanDiffParallel. fn
// can run concurrently and must not retain a view after that invocation
// returns.
func (d *AugmentedDictionary) ScanDiffParallelBorrowed(other *AugmentedDictionary, checkOtherAugmentation bool, fn AugDictDiffViewFunc, workers int, options ...DictDiffOption) error {
	return d.scanDiffParallelBorrowedAt(other, checkOtherAugmentation, fn, workers, scanDiffFrontierBits, options...)
}

// ScanDiffParallelRaw is the raw-key form of ScanDiffParallelBorrowed.
func (d *AugmentedDictionary) ScanDiffParallelRaw(other *AugmentedDictionary, checkOtherAugmentation bool, fn AugDictDiffRawViewFunc, workers int, options ...DictDiffOption) error {
	return d.scanDiffParallelRawAt(other, checkOtherAugmentation, fn, workers, scanDiffFrontierBits, options...)
}

// scanDiffParallelAt is ScanDiffParallel with the frontier depth chosen by the
// caller; tests use it on dictionaries with short keys.
func (d *AugmentedDictionary) scanDiffParallelAt(other *AugmentedDictionary, checkOtherAugmentation bool, fn AugDictDiffFunc, workers int, frontierBits uint, options ...DictDiffOption) error {
	if fn == nil {
		return fmt.Errorf("augmented dictionary diff callback is required")
	}
	return d.scanDiffParallelRawAt(other, checkOtherAugmentation, func(view AugDictDiffRawView) error {
		values := [2]Slice{view.OldValueExtra, view.NewValueExtra}
		var left, right *Slice
		if view.HasOld {
			left = &values[0]
		}
		if view.HasNew {
			right = &values[1]
		}
		return fn(ownedDictKey(view.Key, view.KeyBits), left, right)
	}, workers, frontierBits, options...)
}

func (d *AugmentedDictionary) scanDiffParallelBorrowedAt(other *AugmentedDictionary, checkOtherAugmentation bool, fn AugDictDiffViewFunc, workers int, frontierBits uint, options ...DictDiffOption) error {
	if fn == nil {
		return fmt.Errorf("augmented dictionary diff callback is required")
	}
	if workers < 2 {
		return d.ScanDiffBorrowed(other, checkOtherAugmentation, fn, options...)
	}
	if d.keySz != other.keySz {
		return fmt.Errorf("cannot compare augmented dictionaries with different key sizes")
	}
	walk := augDictDiffWalk{
		keySz:          d.keySz,
		newAug:         other.aug,
		checkNew:       checkOtherAugmentation,
		viewFn:         fn,
		frontierBits:   frontierBits,
		parallelism:    workers,
		checkCanonical: dictDiffChecksCanonicalLabels(options),
	}
	oldTrace := combinedCellTrace(d.root, d.trace)
	newTrace := combinedCellTrace(other.root, other.trace)
	if err := walk.node(d.root, oldTrace, other.root, newTrace, d.keySz, 0, 0); err != nil {
		return fmt.Errorf("failed to scan augmented dictionary diff: %w", err)
	}
	return nil
}

func (d *AugmentedDictionary) scanDiffParallelRawAt(other *AugmentedDictionary, checkOtherAugmentation bool, fn AugDictDiffRawViewFunc, workers int, frontierBits uint, options ...DictDiffOption) error {
	if fn == nil {
		return fmt.Errorf("augmented dictionary diff callback is required")
	}
	if workers < 2 {
		return d.ScanDiffRaw(other, checkOtherAugmentation, fn, options...)
	}
	if d.keySz != other.keySz {
		return fmt.Errorf("cannot compare augmented dictionaries with different key sizes")
	}
	walk := augDictDiffWalk{
		keySz:          d.keySz,
		newAug:         other.aug,
		checkNew:       checkOtherAugmentation,
		rawFn:          fn,
		frontierBits:   frontierBits,
		parallelism:    workers,
		checkCanonical: dictDiffChecksCanonicalLabels(options),
	}
	oldTrace := combinedCellTrace(d.root, d.trace)
	newTrace := combinedCellTrace(other.root, other.trace)
	if err := walk.node(d.root, oldTrace, other.root, newTrace, d.keySz, 0, 0); err != nil {
		return fmt.Errorf("failed to scan augmented dictionary diff: %w", err)
	}
	return nil
}

// scanDiffFrontierBits is the minimum key depth at which ScanDiffParallel may
// split a shared fork. After that point the worker budget keeps splitting
// recursively, instead of stopping at the first fork and leaving only two
// coarse tasks for a structured key prefix.
const scanDiffFrontierBits = 38

type augDictDiffWalk struct {
	keySz   uint
	key     dictDiffKey
	keyCell Cell
	newAug  Augmentation

	checkNew       bool
	viewFn         AugDictDiffViewFunc
	rawFn          AugDictDiffRawViewFunc
	checkCanonical bool

	checker augmentedNodeChecker

	// frontierBits is the minimum shared-fork depth for parallel descent.
	// parallelism is an exact subtree budget: every split partitions it between
	// children, bounding live workers without a semaphore or task queue.
	frontierBits uint
	parallelism  int
}

func (w *augDictDiffWalk) node(old *Cell, oldTrace *Trace, new *Cell, newTrace *Trace, remaining, skipOld, skipNew uint) error {
	// A subtree reached after different label skips cannot be skipped by
	// identity. Keep aligned paths outside the larger realignment frame.
	if old == nil {
		if new == nil {
			return nil
		}
		if skipNew != 0 {
			return fmt.Errorf("invalid new dictionary alignment")
		}
		return w.oneSide(new, newTrace, remaining, false)
	}
	if new == nil {
		if skipOld != 0 {
			return fmt.Errorf("invalid old dictionary alignment")
		}
		return w.oneSide(old, oldTrace, remaining, true)
	}

	if skipOld == skipNew {
		if skipOld == 0 && oldTrace == nil && newTrace == nil && old.meta == nil && new.meta == nil && w.parallelism <= 1 {
			path := diffPath{key: &w.key, keySz: w.keySz, checkCanonical: w.checkCanonical, aug: w}
			return path.aligned(old, new, remaining)
		}
		if skipOld == 0 {
			return w.compareAligned(Slice{cell: old, trace: oldTrace}, Slice{cell: new, trace: newTrace}, remaining, false)
		}
		if sameDictSubtree(old, new) {
			return nil
		}
	}
	return w.nodeGeneral(old, oldTrace, new, newTrace, remaining, skipOld, skipNew)
}

// compareAligned follows a common path. Only a second changed subtree
// needs another stack frame. After a label realignment, nodeGeneral has
// already notified both traces and supplies the parsed payloads.
func (w *augDictDiffWalk) compareAligned(oldValue, newValue Slice, remaining uint, parsed bool) error {
	for {
		if !parsed {
			old, oldTrace, new, newTrace := oldValue.cell, oldValue.trace, newValue.cell, newValue.trace
			n, end, ok := alignedDiffEdge(old, new, remaining, true, w.checkCanonical)
			if !ok {
				return w.nodeGeneral(old, oldTrace, new, newTrace, remaining, 0, 0)
			}
			if end == 0 {
				return nil
			}
			if oldTrace != nil {
				if err := oldTrace.NotifyLoadError(old); err != nil {
					return fmt.Errorf("invalid old dictionary node: %w", err)
				}
			}
			if newTrace != nil {
				if err := newTrace.NotifyLoadError(new); err != nil {
					return fmt.Errorf("invalid new dictionary node: %w", err)
				}
			}
			if n != 0 {
				w.key.storeEdge(old, w.keySz-remaining, n, end, remaining)
			}

			if remaining == n {
				oldValue = diffPayload(old, end)
				oldValue.trace = oldTrace
			}
			if remaining == n || w.checkNew {
				newValue = diffPayload(new, end)
				newValue.trace = newTrace
			}
			remaining -= n
		}
		parsed = false

		var err error
		if remaining == 0 {
			equal := equalSliceContents(&oldValue, &newValue)
			if w.checkNew {
				if equal {
					// A nearby insertion or deletion can rebuild the same logical
					// leaf under a different Patricia path. C++ then validates the
					// new leaf through references shared with the predecessor. Carry
					// both path identities so its LeafExtra reads retain that exact
					// predecessor closure in a path-based usage tree.
					newValue.trace = CombineTraces(newValue.trace, oldValue.trace)
				}
				if err = w.checker.leafValue(newValue, w.newAug); err != nil {
					return fmt.Errorf("invalid new dictionary leaf augmentation: %w", err)
				}
			}
			if equal {
				return nil
			}

			return w.emit(oldValue, true, newValue, true)
		}

		var loadedChildren [2]*Cell
		if w.checkNew {
			if err = w.checker.fork(newValue, remaining, w.newAug, &loadedChildren); err != nil {
				return fmt.Errorf("invalid new dictionary fork augmentation: %w", err)
			}
		}

		nextRemaining := remaining - 1
		depth := w.keySz - remaining
		// Check the new augmentation first, then obtain child traces in
		// old0, new0, old1, new1 order even when a child is unchanged.
		var oldChildren, newChildren [2]*Cell
		var oldChildTraces, newChildTraces [2]*Trace
		if oldValue.cell.meta == nil && newValue.cell.meta == nil {
			oldChildren[0], oldChildren[1] = oldValue.cell.refs[0], oldValue.cell.refs[1]
			newChildren[0], newChildren[1] = newValue.cell.refs[0], newValue.cell.refs[1]
			// Child returns the same trace for a hook without OnChild.
			// Listener and combined traces still require all four calls.
			if t := oldValue.trace; t != nil && t == newValue.trace &&
				t.kind == traceKindHooks && t.backend.(*traceHooksState).hooks.OnChild == nil {
				oldChildTraces = [2]*Trace{t, t}
				newChildTraces = oldChildTraces
			} else if oldValue.trace != nil && newValue.trace != nil {
				oldChildTraces[0], newChildTraces[0] = oldValue.trace.Child(0), newValue.trace.Child(0)
				oldChildTraces[1], newChildTraces[1] = oldValue.trace.Child(1), newValue.trace.Child(1)
			} else {
				if oldValue.trace != nil {
					oldChildTraces[0], oldChildTraces[1] = oldValue.trace.Child(0), oldValue.trace.Child(1)
				} else {
					oldChildTraces[0], oldChildTraces[1] = oldChildren[0].Trace(), oldChildren[1].Trace()
				}
				if newValue.trace != nil {
					newChildTraces[0], newChildTraces[1] = newValue.trace.Child(0), newValue.trace.Child(1)
				} else {
					newChildTraces[0], newChildTraces[1] = newChildren[0].Trace(), newChildren[1].Trace()
				}
			}
			if loadedChildren[0] != nil {
				newChildren = loadedChildren
			}
		} else {
			for child := range 2 {
				oldChildren[child], oldChildTraces[child], err = oldValue.refAndTraceAt(child)
				if err != nil {
					return fmt.Errorf("failed to load old dictionary child: %w", err)
				}
				newChildren[child], newChildTraces[child], err = newValue.refAndTraceAt(child)
				if err != nil {
					return fmt.Errorf("failed to load new dictionary child: %w", err)
				}
				if loadedChildren[child] != nil {
					newChildren[child] = loadedChildren[child]
				}
			}
		}
		if w.parallelism > 1 && depth+1 >= w.frontierBits {
			return w.parallelSharedFork(oldChildren, oldChildTraces, newChildren, newChildTraces, nextRemaining, depth)
		}
		i := 1
		if oldChildren[0] != newChildren[0] {
			if oldChildren[1] == newChildren[1] {
				i = 0
			} else {
				w.key.setBit(depth, 0)
				if err = w.node(oldChildren[0], oldChildTraces[0], newChildren[0], newChildTraces[0], nextRemaining, 0, 0); err != nil {
					return err
				}
			}
		} else if oldChildren[1] == newChildren[1] {
			return nil
		}
		w.key.setBit(depth, byte(i))
		oldValue = Slice{cell: oldChildren[i], trace: oldChildTraces[i]}
		newValue = Slice{cell: newChildren[i], trace: newChildTraces[i]}
		remaining = nextRemaining
	}
}

func (w *augDictDiffWalk) nodeGeneral(old *Cell, oldTrace *Trace, new *Cell, newTrace *Trace, remaining, skipOld, skipNew uint) error {
	var oldNode, newNode fixedDictNode
	err := parseDictDiffNode(&oldNode, old, oldTrace, remaining+skipOld, false, true)
	if err != nil {
		return fmt.Errorf("invalid old dictionary node: %w", err)
	}
	err = parseDictDiffNode(&newNode, new, newTrace, remaining+skipNew, w.checkCanonical, true)
	if err != nil {
		return fmt.Errorf("invalid new dictionary node: %w", err)
	}
	if oldNode.labelLen < skipOld || newNode.labelLen < skipNew {
		return fmt.Errorf("invalid dictionary diff alignment")
	}

	// Realigning labels may revisit a root. Retain its validated resident
	// cell, with the original path trace still supplied to each logical parse.
	old, new = oldNode.cell, newNode.cell

	oldLabel, newLabel := oldNode.label, newNode.label
	oldEffective, newEffective := oldLabel, newLabel
	oldEffective.bitStart += uint16(skipOld)
	newEffective.bitStart += uint16(skipNew)
	depth := w.keySz - remaining
	if skipOld != 0 && !w.key.matchesSkippedLabel(&oldLabel, depth, skipOld) || skipNew != 0 && !w.key.matchesSkippedLabel(&newLabel, depth, skipNew) {
		return fmt.Errorf("invalid dictionary diff prefix")
	}

	oldLen, newLen := oldNode.labelLen-skipOld, newNode.labelLen-skipNew
	common := min(oldLen, newLen)
	if common != 0 {
		common, err = commonSlicePrefix(&oldEffective, &newEffective, common)
		if err != nil {
			return err
		}
	}
	if common < oldLen && common < newLen {
		if oldEffective.bitAt(common) == 0 {
			if err = w.node(old, oldTrace, nil, nil, remaining+skipOld, 0, 0); err != nil {
				return err
			}
			return w.node(nil, nil, new, newTrace, remaining+skipNew, 0, 0)
		}
		if err = w.node(nil, nil, new, newTrace, remaining+skipNew, 0, 0); err != nil {
			return err
		}
		return w.node(old, oldTrace, nil, nil, remaining+skipOld, 0, 0)
	}

	// Each one-sided walk writes its own label. When the two
	// paths overlap, write only the common part consumed at this level.
	if common != 0 && common != remaining {
		if common == oldLen {
			w.key.storeLabel(&oldEffective, depth)
		} else {
			w.key.storeLabel(&newEffective, depth)
		}
	}
	if common == oldLen && common == newLen {
		if common == remaining && common != 0 {
			w.key.storeLabel(&oldEffective, depth)
		}
		return w.compareAligned(oldNode.loader, newNode.loader, remaining-common, true)
	}

	if common == oldLen {
		oldLeft, oldLeftTrace, err := oldNode.refAndTrace(0)
		if err != nil {
			return fmt.Errorf("failed to load old dictionary left child: %w", err)
		}
		oldRight, oldRightTrace, err := oldNode.refAndTrace(1)
		if err != nil {
			return fmt.Errorf("failed to load old dictionary right child: %w", err)
		}

		nextRemaining := remaining - common - 1
		branch := int(newEffective.bitAt(common))
		w.key.setBit(depth+common, byte(branch))
		if branch == 0 {
			if err = w.node(oldLeft, oldLeftTrace, new, newTrace, nextRemaining, 0, skipNew+common+1); err != nil {
				return err
			}
			w.key.setBit(depth+common, 1)
			return w.node(oldRight, oldRightTrace, nil, nil, nextRemaining, 0, 0)
		}
		w.key.setBit(depth+common, 0)
		if err = w.node(oldLeft, oldLeftTrace, nil, nil, nextRemaining, 0, 0); err != nil {
			return err
		}
		w.key.setBit(depth+common, 1)
		return w.node(oldRight, oldRightTrace, new, newTrace, nextRemaining, 0, skipNew+common+1)
	}

	var loadedChildren [2]*Cell
	if w.checkNew {
		if err = w.checker.fork(newNode.loader, remaining-common, w.newAug, &loadedChildren); err != nil {
			return fmt.Errorf("invalid new dictionary fork augmentation: %w", err)
		}
	}
	newLeft, newLeftTrace, err := newNode.refAndTrace(0)
	if err != nil {
		return fmt.Errorf("failed to load new dictionary left child: %w", err)
	}
	newRight, newRightTrace, err := newNode.refAndTrace(1)
	if err != nil {
		return fmt.Errorf("failed to load new dictionary right child: %w", err)
	}
	if loadedChildren[0] != nil {
		newLeft, newRight = loadedChildren[0], loadedChildren[1]
	}

	nextRemaining := remaining - common - 1
	branch := int(oldEffective.bitAt(common))
	if branch == 0 {
		w.key.setBit(depth+common, 0)
		if err = w.node(old, oldTrace, newLeft, newLeftTrace, nextRemaining, skipOld+common+1, 0); err != nil {
			return err
		}
		w.key.setBit(depth+common, 1)
		return w.node(nil, nil, newRight, newRightTrace, nextRemaining, 0, 0)
	}
	w.key.setBit(depth+common, 0)
	if err = w.node(nil, nil, newLeft, newLeftTrace, nextRemaining, 0, 0); err != nil {
		return err
	}
	w.key.setBit(depth+common, 1)
	return w.node(old, oldTrace, newRight, newRightTrace, nextRemaining, skipOld+common+1, 0)
}

// parallelSharedFork recursively partitions the available worker budget. A
// structured queue key may not fork until hundreds of bits after the minimum
// frontier; splitting again inside each child keeps all requested workers busy
// instead of freezing the parallelism at the first two children.
func (w *augDictDiffWalk) parallelSharedFork(
	oldChildren [2]*Cell,
	oldTraces [2]*Trace,
	newChildren [2]*Cell,
	newTraces [2]*Trace,
	remaining uint,
	keyBit uint,
) error {
	leftWorkers := (w.parallelism + 1) / 2
	rightWorkers := w.parallelism - leftWorkers

	left := w.childWalk(keyBit, 0, leftWorkers)
	right := w.childWalk(keyBit, 1, rightWorkers)

	var leftErr error
	var wait sync.WaitGroup
	wait.Add(1)
	go func() {
		defer wait.Done()
		leftErr = left.node(oldChildren[0], oldTraces[0], newChildren[0], newTraces[0], remaining, 0, 0)
	}()
	rightErr := right.node(oldChildren[1], oldTraces[1], newChildren[1], newTraces[1], remaining, 0, 0)
	wait.Wait()

	// Trie order defines error priority regardless of which worker finished
	// first. This matches the sequential walk and the previous task collector.
	if leftErr != nil {
		return leftErr
	}
	return rightErr
}

func (w *augDictDiffWalk) childWalk(keyBit uint, value byte, parallelism int) augDictDiffWalk {
	child := *w
	child.keyCell = Cell{}
	child.checker = augmentedNodeChecker{warm: w.checker.warm}
	child.parallelism = parallelism
	child.key.setBit(keyBit, value)
	return child
}

func (w *augDictDiffWalk) oneSide(branch *Cell, trace *Trace, remaining uint, oldOnly bool) error {
	path := diffPath{key: &w.key, keySz: w.keySz, checkCanonical: w.checkCanonical, aug: w}
	return path.oneSide(branch, trace, remaining, oldOnly)
}

func (w *augDictDiffWalk) oneSideGeneral(branch *Cell, trace *Trace, remaining uint, oldOnly bool) error {
	var node fixedDictNode
	err := parseDictDiffNode(&node, branch, trace, remaining, !oldOnly && w.checkCanonical, true)
	if err != nil {
		return err
	}

	depth := w.keySz - remaining
	label := node.labelSlice()
	w.key.storeLabel(&label, depth)
	if node.isLeaf(remaining) {
		if !oldOnly && w.checkNew {
			if err = w.checker.leafValue(node.loader, w.newAug); err != nil {
				return fmt.Errorf("invalid new dictionary leaf augmentation: %w", err)
			}
		}
		if oldOnly {
			value := node.loader
			return w.emit(value, true, Slice{}, false)
		}
		value := node.loader
		return w.emit(Slice{}, false, value, true)
	}

	var loadedChildren [2]*Cell
	if !oldOnly && w.checkNew {
		if err = w.checker.fork(node.loader, remaining-node.labelLen, w.newAug, &loadedChildren); err != nil {
			return fmt.Errorf("invalid new dictionary fork augmentation: %w", err)
		}
	}

	nextRemaining := remaining - node.labelLen - 1
	for child := 0; child < 2; child++ {
		w.key.setBit(depth+node.labelLen, byte(child))
		ref, childTrace, err := node.refAndTrace(child)
		if err != nil {
			return fmt.Errorf("failed to load dictionary child: %w", err)
		}
		if loadedChildren[child] != nil {
			ref = loadedChildren[child]
		}
		err = w.oneSide(ref, childTrace, nextRemaining, oldOnly)
		if err != nil {
			return err
		}
	}
	return nil
}

type augmentedNodeChecker struct {
	computed Builder
	value    Slice
	left     Slice
	right    Slice
	// warm is the producing mutation's resident cells, empty for a checker
	// that runs outside a replay. See child.
	warm map[Hash]*Cell
	// scratch backs the fork-extra probes; see augmentedNodeExtraViewScratch.
	scratch Slice
}

func (c *augmentedNodeChecker) leaf(node fixedDictNode, aug Augmentation) error {
	return c.leafValue(node.loader, aug)
}

func (c *augmentedNodeChecker) leafValue(stored Slice, aug Augmentation) error {
	c.value = stored
	if err := aug.SkipExtra(&c.value); err != nil {
		return err
	}
	stored.bitEnd, stored.refEnd = c.value.bitStart, c.value.refStart

	c.computed = Builder{}
	if err := aug.LeafExtra(&c.value, &c.computed); err != nil {
		return err
	}
	if !c.computed.equalsSlice(&stored) {
		return fmt.Errorf("augmented dictionary leaf extra mismatch")
	}
	return nil
}

func (c *augmentedNodeChecker) fork(node Slice, remaining uint, aug Augmentation, loadedChildren *[2]*Cell) error {
	var left, right *Cell
	var leftTrace, rightTrace *Trace
	var err error
	if node.cell.meta == nil && node.refStart == 0 && node.refEnd >= 2 && c.warm == nil {
		left, right = node.cell.refs[0], node.cell.refs[1]
		if tr := node.trace; tr != nil {
			leftTrace, rightTrace = tr.Child(0), tr.Child(1)
		} else {
			leftTrace, rightTrace = left.Trace(), right.Trace()
		}
	} else {
		left, leftTrace, err = c.child(node, 0)
		if err != nil {
			return err
		}
		right, rightTrace, err = c.child(node, 1)
		if err != nil {
			return err
		}
	}
	return c.checkFork(node, left, leftTrace, right, rightTrace, remaining, aug, loadedChildren)
}

func (c *augmentedNodeChecker) checkFork(stored Slice, left *Cell, leftTrace *Trace, right *Cell, rightTrace *Trace, remaining uint, aug Augmentation, loadedChildren *[2]*Cell) error {
	var err error
	if err = c.childExtra(&c.left, left, leftTrace, remaining-1, aug); err != nil {
		return err
	}
	if err = c.childExtra(&c.right, right, rightTrace, remaining-1, aug); err != nil {
		return err
	}
	if loadedChildren != nil && (left.IsLazy() || right.IsLazy()) {
		// Only lazy children need a handoff to avoid another storage lookup.
		// Capture before the augmentation callback consumes its borrowed views.
		*loadedChildren = [2]*Cell{c.left.cell, c.right.cell}
	}

	if err = stored.SkipBitsAndRefs(0, 2); err != nil {
		return err
	}
	c.computed = Builder{}
	if err = aug.CombineExtra(&c.left, &c.right, &c.computed); err != nil {
		return err
	}
	if !c.computed.equalsSlice(&stored) {
		return fmt.Errorf("augmented dictionary fork extra mismatch")
	}
	return nil
}

// Decode directly into the checker. A resident child still reports
// its load before SkipExtra. The resolving parser handles lazy loads.
func (c *augmentedNodeChecker) childExtra(dst *Slice, ref *Cell, trace *Trace, remaining uint, aug Augmentation) error {
	if ref != nil {
		if dst.loadAugmentedPayload(ref, remaining) {
			if trace != nil {
				if err := trace.NotifyLoadError(ref); err != nil {
					return fmt.Errorf("failed to load augmented dict node: %w", err)
				}
				dst.trace = trace
			}
			bit, first := dst.bitStart, dst.refStart
			if err := aug.SkipExtra(dst); err != nil {
				return err
			}
			dst.bitEnd, dst.refEnd = dst.bitStart, dst.refStart
			dst.bitStart, dst.refStart = bit, first
			dst.cell, dst.trace, dst.forceCopyOnToCell = ref, trace, false
			return nil
		}
	}
	var err error
	*dst, err = extractAugmentedNodeExtraViewWithTraceScratch(ref, trace, remaining, aug.SkipExtra, &c.scratch)
	return err
}

// child is refAndTraceAt with the producing mutation's warm cells consulted first.
// A fork reads both children to recombine their augmentation, and the untouched
// one is exactly the sibling that mutation already resolved; asking storage for
// it again is the closure's single largest cost.
//
// Substituting the resident cell is the cache-hit half of the lazy load the
// parse would perform anyway: resolveLoadedLazyRefWithTrace validates and
// virtualizes the placeholder exactly as the loader result is validated. The
// trace is returned beside the immutable cell, and the next parse notifies it
// with the same cell. The recorded read set, and the proof selected from it,
// are therefore unchanged — only the storage read and traced wrapper disappear.
func (c *augmentedNodeChecker) child(node Slice, i int) (*Cell, *Trace, error) {
	ref, trace, err := node.refAndTraceAt(i)
	if err != nil || c.warm == nil || ref == nil || !ref.IsLazy() {
		return ref, trace, err
	}
	loaded := c.warm[ref.rawCell().HashKey()]
	if loaded == nil {
		return ref, trace, nil
	}
	resolved, err := resolveLoadedLazyRefWithTrace(ref, loaded, nil)
	if err == nil && trace == nil {
		// With no parent path, the legacy ref-based walk inherited a trace
		// already attached to the resident warm cell. Preserve it as the
		// sidecar; a non-nil parent trace still replaces it, as before.
		trace = resolved.Trace()
	}
	return resolved, trace, err
}

func (w *augDictDiffWalk) emit(oldValueExtra Slice, hasOld bool, newValueExtra Slice, hasNew bool) error {
	key := w.key[:(w.keySz+7)/8]
	if w.rawFn != nil {
		return w.rawFn(AugDictDiffRawView{
			Key:           key,
			KeyBits:       w.keySz,
			OldValueExtra: oldValueExtra,
			NewValueExtra: newValueExtra,
			HasOld:        hasOld,
			HasNew:        hasNew,
		})
	}
	w.keyCell = Cell{
		data:   key,
		bitsSz: uint16(w.keySz),
	}
	var hashBuf cellHashBuf
	if err := w.keyCell.calculateHashesOrdinary(&hashBuf); err != nil {
		return err
	}
	view := AugDictDiffView{
		Key: Slice{
			cell:              &w.keyCell,
			bitEnd:            uint16(w.keySz),
			forceCopyOnToCell: true,
		},
		OldValueExtra: oldValueExtra,
		NewValueExtra: newValueExtra,
		HasOld:        hasOld,
		HasNew:        hasNew,
	}
	return w.viewFn(view)
}

func equalSliceContents(a, b *Slice) bool {
	if a.BitsLeft() != b.BitsLeft() || a.RefsNum() != b.RefsNum() || (a.BitsLeft() != 0 && !a.BitsEqual(b)) {
		return false
	}
	if a.RefsNum() == 0 {
		return true
	}
	if a.cell.meta == nil && b.cell.meta == nil {
		for i := 0; i < a.RefsNum(); i++ {
			if !sameDictSubtree(a.cell.refs[int(a.refStart)+i], b.cell.refs[int(b.refStart)+i]) {
				return false
			}
		}
		return true
	}
	for i := 0; i < a.RefsNum(); i++ {
		if a.boundaryRefCellAt(i).HashKey() != b.boundaryRefCellAt(i).HashKey() {
			return false
		}
	}
	return true
}
