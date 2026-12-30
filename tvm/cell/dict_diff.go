package cell

import (
	"bytes"
	"errors"
	"fmt"
	"math/bits"
)

// DictDiffOption enables an additional check on changed dictionary nodes.
type DictDiffOption uint8

// DictDiffCheckNewCanonicalLabels requires changed nodes in the new dictionary
// to use the HmLabel encoding chosen by the dictionary writer. Old nodes and
// equal subtrees skipped by hash are not checked.
const DictDiffCheckNewCanonicalLabels DictDiffOption = 1

// ErrNonCanonicalDictLabel means an opted-in diff check found a changed new
// node whose label differs from the dictionary writer's canonical encoding.
var ErrNonCanonicalDictLabel = errors.New("dictionary node label is not canonical")

func dictDiffChecksCanonicalLabels(options []DictDiffOption) bool {
	for _, option := range options {
		if option == DictDiffCheckNewCanonicalLabels {
			return true
		}
	}

	return false
}

// DictDiffFunc receives changed leaves in key order. A nil oldValue or newValue
// means that the key is absent from that side of the diff.
type DictDiffFunc func(key *Cell, oldValue, newValue *Slice) error

// DictDiffView is one changed dictionary leaf. Key, OldValue and NewValue are
// borrowed Slice values backed by the walk's current cells. They are valid only
// until the callback returns; call ToCell or copy the data to retain it.
type DictDiffView struct {
	Key      Slice
	OldValue Slice
	NewValue Slice
	HasOld   bool
	HasNew   bool
}

// DictDiffViewFunc receives borrowed changed-leaf views.
type DictDiffViewFunc func(DictDiffView) error

// DictDiffRawView is one changed dictionary leaf with its key exposed as
// borrowed packed bits. Key, OldValue and NewValue are read-only, valid only
// until the callback returns, and must not be retained; the first KeyBits bits
// of Key are significant.
type DictDiffRawView struct {
	Key      []byte
	KeyBits  uint
	OldValue Slice
	NewValue Slice
	HasOld   bool
	HasNew   bool
}

// DictDiffRawViewFunc receives a borrowed raw-key diff view.
type DictDiffRawViewFunc func(DictDiffRawView) error

// ScanDiff compares two Hashmap tries structurally and visits their changed
// leaves in key order. Equal subtrees are skipped by hash, so the walk costs
// O(difference) rather than O(dictionary), and leaves whose values are byte
// identical are not reported even when the two tries reached them by different
// Patricia paths.
//
// It is the plain-dictionary counterpart of AugmentedDictionary.ScanDiff and
// mirrors vm::DictionaryFixed::scan_diff, which is what the reference validator
// uses to check a dictionary update without materializing either side.
//
// Both dictionaries are walked through their own traces. Special cells other
// than a shared subtree skipped by hash fail the walk: a pruned boundary facing
// a real subtree cannot be diffed.
func (d *Dictionary) ScanDiff(other *Dictionary, fn DictDiffFunc, options ...DictDiffOption) error {
	if fn == nil {
		return fmt.Errorf("dictionary diff callback is required")
	}
	return d.ScanDiffRaw(other, func(view DictDiffRawView) error {
		values := [2]Slice{view.OldValue, view.NewValue}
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
func (d *Dictionary) ScanDiffBorrowed(other *Dictionary, fn DictDiffViewFunc, options ...DictDiffOption) error {
	if fn == nil {
		return fmt.Errorf("dictionary diff callback is required")
	}
	keySz := d.GetKeySize()
	if keySz != other.GetKeySize() {
		return fmt.Errorf("cannot compare dictionaries with different key sizes")
	}
	if err := validateDictKeySize(keySz); err != nil {
		return err
	}

	var oldRoot, newRoot *Cell
	var oldTrace, newTrace *Trace
	if d != nil {
		oldRoot = d.root
		oldTrace = combinedCellTrace(d.root, d.trace)
	}
	if other != nil {
		newRoot = other.root
		newTrace = combinedCellTrace(other.root, other.trace)
	}

	walk := dictDiffWalk{keySz: keySz, fn: fn, checkCanonical: dictDiffChecksCanonicalLabels(options)}
	if err := walk.node(oldRoot, oldTrace, newRoot, newTrace, keySz, 0, 0); err != nil {
		return fmt.Errorf("failed to scan dictionary diff: %w", err)
	}
	return nil
}

// ScanDiffRaw is ScanDiffBorrowed without materializing or hashing a key Cell.
// The callback receives the key as borrowed packed bits.
func (d *Dictionary) ScanDiffRaw(other *Dictionary, fn DictDiffRawViewFunc, options ...DictDiffOption) error {
	if fn == nil {
		return fmt.Errorf("dictionary diff callback is required")
	}
	keySz := d.GetKeySize()
	if keySz != other.GetKeySize() {
		return fmt.Errorf("cannot compare dictionaries with different key sizes")
	}
	if err := validateDictKeySize(keySz); err != nil {
		return err
	}

	var oldRoot, newRoot *Cell
	var oldTrace, newTrace *Trace
	if d != nil {
		oldRoot = d.root
		oldTrace = combinedCellTrace(d.root, d.trace)
	}
	if other != nil {
		newRoot = other.root
		newTrace = combinedCellTrace(other.root, other.trace)
	}

	walk := dictDiffWalk{keySz: keySz, rawFn: fn, checkCanonical: dictDiffChecksCanonicalLabels(options)}
	if err := walk.node(oldRoot, oldTrace, newRoot, newTrace, keySz, 0, 0); err != nil {
		return fmt.Errorf("failed to scan dictionary diff: %w", err)
	}
	return nil
}

type dictDiffWalk struct {
	keySz   uint
	key     dictDiffKey
	keyCell Cell
	fn      DictDiffViewFunc
	rawFn   DictDiffRawViewFunc

	checkCanonical bool
}

// Child pointers are frequently shared between persistent versions.
// A plain level-zero cell's top hash is stored directly in the cell.
// Virtualized and higher-level nodes use the usual level selection.
func sameDictSubtree(a, b *Cell) bool {
	if a == b {
		return true
	}
	if a.meta == nil && b.meta == nil && (a.flags|b.flags)&cellFlagLevelMaskMask == 0 {
		return equalHashWords(&a.hash0, &b.hash0)
	}
	return equalHashWords(topHashRef(a), topHashRef(b))
}

// On success, end == 0 denotes an unchanged subtree. Otherwise end
// is the bit offset of the payload in both nodes (always at least 2).
// The full parser owns trace events, lazy loads, errors and realignment.
func alignedDiffEdge(a, b *Cell, remaining uint, lenient, canonical bool) (n, end uint, ok bool) {
	if a == b {
		return 0, 0, true
	}
	if a.meta != nil || b.meta != nil || (a.flags|b.flags)&(cellFlagLevelMaskMask|cellFlagSpecial|cellFlagLazy) != 0 {
		return 0, 0, sameDictSubtree(a, b)
	}
	if equalHashWords(&a.hash0, &b.hash0) {
		return 0, 0, true
	}
	if a.bitsSz < 2 || b.bitsSz < 2 {
		return 0, 0, false
	}
	x, y := a.data[0], b.data[0]
	if x < 0x40 {
		if y >= 0x40 {
			return 0, 0, false
		}
		end = 2
	} else if x < 0x78 && remaining <= maxDictKeyBits {
		n = uint(bits.LeadingZeros8(^(x << 1)))
		end = 2 + 2*n
		if n > remaining || end > uint(a.bitsSz) || end > uint(b.bitsSz) || (x^y)>>(8-end) != 0 {
			return 0, 0, false
		}
		// Even a run of equal bits must be at least as cheap as hml_same.
		if canonical && 2*n > 1+dictLabelSizeBits(remaining) {
			return 0, 0, false
		}
	} else {
		// With six or more length bits even a long header includes
		// the entire first byte. Smaller headers can share it with payload.
		if x != y && remaining >= 32 {
			return 0, 0, false
		}
		if x>>6 == 2 && len(a.data) >= 2 && remaining <= maxDictKeyBits {
			n, end = longDictEdge(a.data, remaining)
			if n > remaining || end > uint(a.bitsSz) {
				return 0, 0, false
			}
		} else {
			n, end, ok = dictLabelBounds(a.data, uint(a.bitsSz), remaining)
			if !ok {
				return 0, 0, false
			}
		}
		if end > uint(b.bitsSz) {
			return 0, 0, false
		}
		p := end / 8
		if end&7 != 0 && (a.data[p]^b.data[p])>>(8-end%8) != 0 || !bytes.Equal(a.data[:p], b.data[:p]) {
			return 0, 0, false
		}
		if canonical {
			node := fixedDictNode{cell: b, labelLen: n, label: dictEdgeLabel(b, n, end)}
			canonical, err := node.hasCanonicalLabel(remaining)
			if !canonical || err != nil {
				return 0, 0, false
			}
		}
	}
	if n < remaining {
		if lenient {
			return n, end, a.refsCount() >= 2 && b.refsCount() >= 2
		}
		return n, end, uint(a.bitsSz) == end && uint(b.bitsSz) == end && a.refsCount() == 2 && b.refsCount() == 2
	}
	return n, end, true
}

func diffPayload(c *Cell, end uint) Slice {
	return Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}
}

// node compares one aligned pair of subtrees. skipOld and skipNew are the label
// bits already consumed on that side by an ancestor whose label was longer, so
// the two sides stay aligned on the same key prefix without materializing
// intermediate nodes — the same device C++ dict_scan_diff uses.
func (w *dictDiffWalk) node(old *Cell, oldTrace *Trace, new *Cell, newTrace *Trace, remaining, skipOld, skipNew uint) error {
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
		if skipOld == 0 && oldTrace == nil && newTrace == nil && old.meta == nil && new.meta == nil {
			path := diffPath{key: &w.key, keySz: w.keySz, checkCanonical: w.checkCanonical, plain: w}
			return path.aligned(old, new, remaining)
		}
		if sameDictSubtree(old, new) {
			return nil
		}
	}
	return w.nodeGeneral(old, oldTrace, new, newTrace, remaining, skipOld, skipNew)
}

// A resident path borrows the key of the originating walk. Exactly
// one walker is set. Traces and realignment return to that walker.
type diffPath struct {
	key            *dictDiffKey
	keySz          uint
	checkCanonical bool
	plain          *dictDiffWalk
	aug            *augDictDiffWalk
}

// Only the first branch of a fork with two changes needs a new frame.
func (w *diffPath) aligned(old, new *Cell, remaining uint) error {
	for {
		n, end, ok := alignedDiffEdge(old, new, remaining, w.aug != nil, w.checkCanonical)
		if !ok {
			break
		}
		if end == 0 {
			return nil
		}
		depth := w.keySz - remaining
		if n != 0 {
			w.key.storeEdge(old, depth, n, end, remaining)
		}
		if n == remaining {
			av, bv := diffPayload(old, end), diffPayload(new, end)

			equal := equalSliceContents(&av, &bv)
			if w.aug != nil && w.aug.checkNew {
				if err := w.aug.checker.leafValue(bv, w.aug.newAug); err != nil {
					return fmt.Errorf("invalid new dictionary leaf augmentation: %w", err)
				}
			}
			if equal {
				return nil
			}
			if w.aug != nil {
				return w.aug.emit(av, true, bv, true)
			}
			return w.plain.emit(&av, &bv)
		}

		if w.aug != nil && w.aug.checkNew {
			if new.refs[0].IsLazy() || new.refs[1].IsLazy() {
				break
			}
			l, r := new.refs[0], new.refs[1]
			if err := w.aug.checker.checkFork(diffPayload(new, end), l, l.Trace(), r, r.Trace(), remaining-n, w.aug.newAug, nil); err != nil {
				return fmt.Errorf("invalid new dictionary fork augmentation: %w", err)
			}
		}

		remaining -= n + 1
		i := 1
		if old.refs[0] != new.refs[0] {
			if old.refs[1] == new.refs[1] {
				i = 0
			} else {
				w.key.setBit(depth+n, 0)
				if err := w.aligned(old.refs[0], new.refs[0], remaining); err != nil {
					return err
				}
			}
		} else if old.refs[1] == new.refs[1] {
			return nil
		}
		w.key.setBit(depth+n, byte(i))
		old, new = old.refs[i], new.refs[i]
	}
	if w.aug != nil {
		return w.aug.nodeGeneral(old, old.Trace(), new, new.Trace(), remaining, 0, 0)
	}
	return w.plain.nodeGeneral(old, old.Trace(), new, new.Trace(), remaining, 0, 0)
}

func (w *diffPath) oneSide(branch *Cell, trace *Trace, remaining uint, oldOnly bool) error {
	for trace == nil && branch.meta == nil && (oldOnly || !w.checkCanonical) {
		n, end, ok := plainDictEdge(branch, remaining, w.aug != nil)
		if !ok {
			break
		}
		depth := w.keySz - remaining
		if n != 0 {
			w.key.storeEdge(branch, depth, n, end, remaining)
		}
		if n == remaining {
			value := diffPayload(branch, end)
			if !oldOnly && w.aug != nil && w.aug.checkNew {
				if err := w.aug.checker.leafValue(value, w.aug.newAug); err != nil {
					return fmt.Errorf("invalid new dictionary leaf augmentation: %w", err)
				}
			}
			if w.plain != nil {
				if oldOnly {
					return w.plain.emit(&value, nil)
				}
				return w.plain.emit(nil, &value)
			}
			if oldOnly {
				return w.aug.emit(value, true, Slice{}, false)
			}
			return w.aug.emit(Slice{}, false, value, true)
		}
		if !oldOnly && w.aug != nil && w.aug.checkNew {
			if branch.refs[0].IsLazy() || branch.refs[1].IsLazy() {
				break
			}
			l, r := branch.refs[0], branch.refs[1]
			if err := w.aug.checker.checkFork(diffPayload(branch, end), l, l.Trace(), r, r.Trace(), remaining-n, w.aug.newAug, nil); err != nil {
				return fmt.Errorf("invalid new dictionary fork augmentation: %w", err)
			}
		}
		remaining -= n + 1
		w.key.setBit(depth+n, 0)
		if err := w.oneSide(branch.refs[0], branch.refs[0].Trace(), remaining, oldOnly); err != nil {
			return err
		}
		w.key.setBit(depth+n, 1)
		branch = branch.refs[1]
		trace = branch.Trace()
	}
	if w.aug != nil {
		return w.aug.oneSideGeneral(branch, trace, remaining, oldOnly)
	}
	return w.plain.oneSideGeneral(branch, trace, remaining, oldOnly)
}

func (w *dictDiffWalk) nodeGeneral(old *Cell, oldTrace *Trace, new *Cell, newTrace *Trace, remaining, skipOld, skipNew uint) error {
	var oldNode, newNode fixedDictNode
	err := parseDictDiffNode(&oldNode, old, oldTrace, remaining+skipOld, false, false)
	if err != nil {
		return fmt.Errorf("invalid old dictionary node: %w", err)
	}
	err = parseDictDiffNode(&newNode, new, newTrace, remaining+skipNew, w.checkCanonical, false)
	if err != nil {
		return fmt.Errorf("invalid new dictionary node: %w", err)
	}
	if oldNode.labelLen < skipOld || newNode.labelLen < skipNew {
		return fmt.Errorf("invalid dictionary diff alignment")
	}

	// Alignment may revisit this root while consuming its label. Keep the
	// validated resident cell, with the path trace still carried separately,
	// so those logical loads do not resolve the same lazy boundary again.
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
		// Disjoint key ranges: the two sides part company inside their own
		// labels, so neither shares a single key with the other. Emit them in
		// key order.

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
		if common == remaining {
			oldValue, newValue := oldNode.value(), newNode.value()
			if equalSliceContents(oldValue, newValue) {
				return nil
			}
			w.key.storeLabel(&oldEffective, depth)
			return w.emit(oldValue, newValue)
		}

		nextRemaining := remaining - common - 1
		for child := 0; child < 2; child++ {
			w.key.setBit(depth+common, byte(child))
			oldChild, oldChildTrace, err := oldNode.refAndTrace(child)
			if err != nil {
				return fmt.Errorf("failed to load old dictionary child: %w", err)
			}
			newChild, newChildTrace, err := newNode.refAndTrace(child)
			if err != nil {
				return fmt.Errorf("failed to load new dictionary child: %w", err)
			}
			if err = w.node(oldChild, oldChildTrace, newChild, newChildTrace, nextRemaining, 0, 0); err != nil {
				return err
			}
		}
		return nil
	}

	if common == oldLen {
		// The old side forks where the new side is still inside its label, so
		// the whole new subtree lives under one old child; the sibling is an
		// old-only subtree.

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

	newLeft, newLeftTrace, err := newNode.refAndTrace(0)
	if err != nil {
		return fmt.Errorf("failed to load new dictionary left child: %w", err)
	}
	newRight, newRightTrace, err := newNode.refAndTrace(1)
	if err != nil {
		return fmt.Errorf("failed to load new dictionary right child: %w", err)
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

// oneSide reports every leaf of a subtree that exists on only one side.
func (w *dictDiffWalk) oneSide(branch *Cell, trace *Trace, remaining uint, oldOnly bool) error {
	path := diffPath{key: &w.key, keySz: w.keySz, checkCanonical: w.checkCanonical, plain: w}
	return path.oneSide(branch, trace, remaining, oldOnly)
}

func (w *dictDiffWalk) oneSideGeneral(branch *Cell, trace *Trace, remaining uint, oldOnly bool) error {
	var node fixedDictNode
	err := parseDictDiffNode(&node, branch, trace, remaining, !oldOnly && w.checkCanonical, false)
	if err != nil {
		return err
	}

	depth := w.keySz - remaining
	label := node.labelSlice()
	w.key.storeLabel(&label, depth)
	if node.isLeaf(remaining) {
		if oldOnly {
			return w.emit(node.value(), nil)
		}
		return w.emit(nil, node.value())
	}

	nextRemaining := remaining - node.labelLen - 1
	for child := 0; child < 2; child++ {
		w.key.setBit(depth+node.labelLen, byte(child))
		ref, childTrace, err := node.refAndTrace(child)
		if err != nil {
			return fmt.Errorf("failed to load dictionary child: %w", err)
		}
		if err = w.oneSide(ref, childTrace, nextRemaining, oldOnly); err != nil {
			return err
		}
	}
	return nil
}

// Fill the caller's node in place. Ordinary edges have no load events.
// The full parser owns error ordering, traces and lazy resolution.
func parseDictDiffNode(node *fixedDictNode, branch *Cell, trace *Trace, remaining uint, checkCanonical, augmented bool) error {
	err := node.load(branch, remaining, trace)
	if err != nil {
		return err
	}
	if node.cell.IsSpecial() {
		kind := "dictionary"
		if augmented {
			kind = "augmented dictionary"
		}
		return node.rejectSpecial(kind)
	}
	if err = node.validateForkShape(remaining, augmented); err != nil {
		return err
	}
	if checkCanonical {
		return checkCanonicalDictNode(node, remaining)
	}
	return nil
}

func checkCanonicalDictNode(node *fixedDictNode, remaining uint) error {
	canonical, err := node.hasCanonicalLabel(remaining)
	if err != nil {
		return err
	}
	if !canonical {
		return ErrNonCanonicalDictLabel
	}
	return nil
}

func (w *dictDiffWalk) emit(oldValue, newValue *Slice) error {
	key := w.key[:(w.keySz+7)/8]
	if w.rawFn != nil {
		view := DictDiffRawView{
			Key:     key,
			KeyBits: w.keySz,
			HasOld:  oldValue != nil,
			HasNew:  newValue != nil,
		}
		if oldValue != nil {
			view.OldValue = *oldValue
		}
		if newValue != nil {
			view.NewValue = *newValue
		}
		return w.rawFn(view)
	}
	w.keyCell = Cell{
		data:   key,
		bitsSz: uint16(w.keySz),
	}
	var hashBuf cellHashBuf
	if err := w.keyCell.calculateHashesOrdinary(&hashBuf); err != nil {
		return err
	}
	view := DictDiffView{
		Key: Slice{
			cell:              &w.keyCell,
			bitEnd:            uint16(w.keySz),
			forceCopyOnToCell: true,
		},
		HasOld: oldValue != nil,
		HasNew: newValue != nil,
	}
	if oldValue != nil {
		view.OldValue = *oldValue
	}
	if newValue != nil {
		view.NewValue = *newValue
	}
	return w.fn(view)
}

// dictDiffKey is the packed path of the current node. Both diff walks reuse
// this buffer as they move between siblings; each parallel child owns a copy.
type dictDiffKey [maxCellDataBytes]byte

func (key *dictDiffKey) matchesSkippedLabel(label *Slice, depth, skip uint) bool {
	if skip == 0 {
		return true
	}
	start := depth - skip
	if skip <= 64 {
		if skip+uint(label.bitStart&7) <= 8 && skip+start%8 <= 8 {
			x, y := key[start/8]<<(start%8), label.cell.data[label.bitStart/8]<<(label.bitStart&7)
			return (x^y)>>(8-skip) == 0
		}
		return (dictDataWord(key[:], start)^dictDataWord(label.cell.data, uint(label.bitStart)))>>(64-skip) == 0
	}
	return commonWideBits(key[:], label.cell.data, start, uint(label.bitStart), skip) == skip
}

func (key *dictDiffKey) storeEdge(c *Cell, depth, n, end, remaining uint) {
	if n == remaining && n >= 72 && c.data[0] < 0xc0 {
		if depth&7 != 0 {
			key[depth/8] &= 0xff << (8 - depth%8)
		}
		width := depth + n
		writeDictKeyTail(key[:(width+7)/8], width, depth, c.data, end-n)
		return
	}
	label := dictEdgeLabel(c, n, end)
	key.storeLabel(&label, depth)
}

func (key *dictDiffKey) storeLabel(label *Slice, start uint) {
	n := label.BitsLeft()
	if n == 0 {
		return
	}

	// appendBitRange appends to a zeroed suffix. Here the key may still
	// contain the previous sibling, so overwrite just the requested window.
	end := start + n
	if n <= 7 && start%8+n <= 8 && uint(label.bitStart&7)+n <= 8 {
		shift := 8 - n - start%8
		mask := byte((1<<n)-1) << shift
		v := label.cell.data[uint(label.bitStart)/8] >> (8 - n - uint(label.bitStart&7))
		key[start/8] = key[start/8]&^mask | (v<<shift)&mask
		return
	}
	var tail byte
	if end%8 != 0 {
		tail = key[end/8] & (0xff >> (end % 8))
	}
	if start%8 != 0 {
		key[start/8] &= 0xff << (8 - start%8)
	}
	if n >= 72 {
		writeDictKeyTail(key[:(end+7)/8], end, start, label.cell.data, uint(label.bitStart))
	} else {
		appendBitRange(key[:], start, label.cell.data, uint(label.bitStart), n)
	}
	if end%8 != 0 {
		key[end/8] |= tail
	}
}

func (key *dictDiffKey) setBit(bit uint, value byte) {
	s := 7 - bit%8
	key[bit/8] = key[bit/8]&^(1<<s) | (value << s)
}
