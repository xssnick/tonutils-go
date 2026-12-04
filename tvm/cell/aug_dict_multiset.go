package cell

import (
	"fmt"
	"slices"
)

// augMultisetParallelMinKeys is the smallest batch share worth a goroutine in
// AugmentedDictionary.Multiset: the two sides of a fork run concurrently only
// when each of them carries at least this many keys. Keys spread over a large
// tree rebuild most of their paths alone, so a side of a dozen or so keys
// already outweighs starting and joining a worker. On order-book freezes at
// parallelism 8, thresholds of 32 and more left batches of up to several
// hundred keys on too few workers, while 8 and 16 measured alike.
const augMultisetParallelMinKeys = 16

// Multiset applies a whole batch of sets and deletes in one merged pass over
// the tree; it is the augmented counterpart of Dictionary.Multiset. A nil
// Value deletes its key, any other value inserts or replaces it and is written
// straight from its builder into the leaf. Every node on the union of the
// update paths is parsed once, rebuilt once and has its augmentation combined
// once, so an ancestor shared by a deleted and a set key is not rebuilt once
// per pass, as it is by DeleteMany followed by SetMany. The exception is a
// subtree whose sibling the batch empties: its root can be built once more
// when it is pulled up under the merged edge, as a single delete does.
//
// The result is the tree of the final key set: nodes on the update paths and
// survivors pulled up by a deletion are encoded canonically, untouched subtrees
// are carried over as they are. On a canonically encoded dictionary that is
// the dictionary DeleteMany followed by SetMany, or repeated Set and Delete,
// would produce: same cells, same augmentations. On one holding a non-canonical
// label encoding the result can differ, because the two passes re-encode a
// sibling that the deletes merge up and the sets then split again, while
// Multiset leaves it untouched.
//
// Keys are the first key-size bits of each Key and are read in place by bit
// position. The batch fails as a whole and leaves the dictionary unchanged
// when a key is shorter than the key size, when a key appears twice, when a
// deletion names an absent key, when a node it opens is malformed, or when a
// node of the final tree does not fit in a cell. No tree between the deletes
// and the sets is built, so a batch is accepted even when DeleteMany alone
// would fail on a survivor that overflows a cell under a merged label.
//
// The updates slice is reordered in place; a batch already in ascending or
// descending key order is recognized by one linear scan and not sorted. Value
// builders must stay unchanged until the call returns.
//
// parallelism is optional and defaults to 1. A larger value bounds the number
// of branch workers, including the caller. A fork runs its sides on separate
// goroutines only when both hold at least augMultisetParallelMinKeys keys of
// the batch. Augmentation and trace callbacks may then run concurrently.
func (d *AugmentedDictionary) Multiset(updates []DictBulkKV, parallelism ...int) error {
	workers, err := augmentedBulkParallelism(parallelism)
	if err != nil {
		return err
	}
	if len(updates) == 0 {
		return nil
	}
	if err = validateDictKeySize(d.keySz); err != nil {
		return err
	}
	if err = d.ensureWritable(); err != nil {
		return err
	}

	keyBytes := int(d.keySz+7) / 8
	sets, valueBits := 0, uint64(0)
	for i := range updates {
		if len(updates[i].Key) < keyBytes {
			return fmt.Errorf("key of update %d is shorter than %d bits", i, d.keySz)
		}
		if value := updates[i].Value; value != nil {
			sets++
			valueBits += uint64(value.bitsSz)
		}
	}

	sortAugMultisetUpdates(updates, d.keySz)
	for i := 1; i < len(updates); i++ {
		if compareDictBulkKeys(updates[i-1].Key, updates[i].Key, d.keySz) == 0 {
			return fmt.Errorf("duplicate key in bulk update")
		}
	}

	state := augmentedMutationState{parallelism: min(workers, len(updates))}
	if d.bornEmpty && sets >= dictBulkMutationArenaMinItems {
		state.arena = newAugBulkArena(sets, valueBits, d.keySz)
	}
	root, rootExtra, err := d.multisetBranch(d.root, combinedCellTrace(d.root, d.trace), updates, 0, &state)
	if err != nil {
		return err
	}
	if root == nil {
		return d.setRootWithExtra(nil, nil)
	}
	rootExtraCell, err := rootExtra.ToCell()
	if err != nil {
		return err
	}
	return d.setRootWithExtra(root, rootExtraCell)
}

// sortAugMultisetUpdates orders a batch by key. Callers usually collect their
// updates from an ordered source — a book side walked by price is ascending
// for asks and descending for bids under complemented price keys — so one
// linear scan settles both of those orders before falling back to the sort.
// Equal keys may come out in either order: Multiset rejects them anyway.
func sortAugMultisetUpdates(items []DictBulkKV, keySz uint) {
	ascending, descending := true, true
	for i := 1; i < len(items) && (ascending || descending); i++ {
		switch compareDictBulkKeys(items[i-1].Key, items[i].Key, keySz) {
		case 1:
			ascending = false
		case -1:
			descending = false
		}
	}
	if ascending {
		return
	}
	if descending {
		slices.Reverse(items)
		return
	}
	sortDictBulkItems(items, keySz)
}

// multisetBranch applies a non-empty, sorted, distinct batch to branch, whose
// label starts at key bit pos. It returns the new subtree with a view of its
// augmentation inside the returned cell, or a nil cell when the batch deletes
// every key of the subtree. The trace travels beside branch, as in setMany.
func (d *AugmentedDictionary) multisetBranch(
	branch *Cell,
	trace *Trace,
	items []DictBulkKV,
	pos uint,
	state *augmentedMutationState,
) (*Cell, Slice, error) {
	if branch == nil {
		return d.buildMultiset(items, pos, state)
	}

	remaining := d.keySz - pos
	node, err := parseFixedDictNodeWithTrace(branch, remaining, trace)
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to load branch: %w", err)
	}
	if err = node.rejectSpecial("augmented dict"); err != nil {
		return nil, Slice{}, err
	}
	if err = node.validateForkShape(remaining, true); err != nil {
		return nil, Slice{}, err
	}
	return d.multisetNode(&node, items, pos, 0, state)
}

// multisetNode applies items to a parsed node. skip is how many leading bits
// of the node's label the caller has already consumed: the node resolves
// d.keySz-pos+skip key bits, and a non-zero skip appears once the label
// outlives the batch's common prefix and the node moves down under a new fork.
// Handing the parsed node down, instead of its cell, keeps that move free of a
// second parse.
func (d *AugmentedDictionary) multisetNode(
	node *fixedDictNode,
	items []DictBulkKV,
	pos, skip uint,
	state *augmentedMutationState,
) (*Cell, Slice, error) {
	remaining := d.keySz - pos
	label := node.label
	label.bitStart += uint16(skip)
	labelLen := node.labelLen - skip

	firstCell := Cell{data: items[0].Key, bitsSz: uint16(d.keySz)}
	first := Slice{cell: &firstCell, bitStart: uint16(pos), bitEnd: uint16(d.keySz)}
	batchLen := remaining
	var err error
	if len(items) > 1 {
		lastCell := Cell{data: items[len(items)-1].Key, bitsSz: uint16(d.keySz)}
		last := Slice{cell: &lastCell, bitStart: uint16(pos), bitEnd: uint16(d.keySz)}
		if batchLen, err = commonSlicePrefix(&first, &last, remaining); err != nil {
			return nil, Slice{}, fmt.Errorf("failed to match batch prefix: %w", err)
		}
	}

	matched := uint(0)
	if limit := min(labelLen, batchLen); limit > 0 {
		if matched, err = commonSlicePrefix(&label, &first, limit); err != nil {
			return nil, Slice{}, fmt.Errorf("failed to match key prefix: %w", err)
		}
	}

	switch {
	case matched < labelLen && matched < batchLen:
		return d.multisetDiverged(node, &label, labelLen, matched, items, pos, skip, state)

	case matched < labelLen:
		return d.multisetMoveDown(node, &label, matched, items, pos, skip, state)

	case matched == remaining:
		// Both describe the same key, and distinct keys make the batch that
		// single key: the leaf is replaced or removed.
		if items[0].Value == nil {
			return nil, Slice{}, nil
		}
		return d.storeLeafWithExtra(&first, items[0].Value, remaining, state)

	case matched < batchLen:
		return d.multisetOneChild(node, &label, matched, items, pos, state)
	}

	// The node forks exactly where the batch does, so each side of the batch
	// lands on its own child.
	mid := splitBatchAt(items, pos+matched)
	left, right := items[:mid], items[mid:]
	var children [2]*Cell
	var extras [2]Slice
	if state.shouldForkMultiset(len(left), len(right)) {
		leftResult, rightResult := d.multisetChildrenParallel(*node, left, right, pos+matched+1, state)
		if leftResult.err != nil {
			return nil, Slice{}, leftResult.err
		}
		if rightResult.err != nil {
			return nil, Slice{}, rightResult.err
		}
		children[0], extras[0] = leftResult.cell, leftResult.extra
		children[1], extras[1] = rightResult.cell, rightResult.extra
	} else {
		for bit, batch := range [2][]DictBulkKV{left, right} {
			ref, trace, err := node.refAndTrace(bit)
			if err != nil {
				return nil, Slice{}, fmt.Errorf("failed to peek %d ref: %w", bit, err)
			}
			children[bit], extras[bit], err = d.multisetBranch(ref, trace, batch, pos+matched+1, state)
			if err != nil {
				return nil, Slice{}, err
			}
		}
	}
	return d.joinMultisetChildren(&label, matched, &children, &extras, remaining, state)
}

// multisetDiverged handles a batch and a node that part inside both labels:
// a new fork at matched takes the node, relabeled with the rest of its label,
// on one side and a subtree built from the whole batch on the other.
func (d *AugmentedDictionary) multisetDiverged(
	node *fixedDictNode,
	label *Slice,
	labelLen, matched uint,
	items []DictBulkKV,
	pos, skip uint,
	state *augmentedMutationState,
) (*Cell, Slice, error) {
	remaining := d.keySz - pos
	childRemaining := remaining - matched - 1

	oldExtra, err := augmentedNodeExtraViewScratch(*node, remaining+skip, d.aug.SkipExtra, &state.skipScratch)
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to extract old child extra: %w", err)
	}
	state.node = Builder{trace: d.trace}
	if err = storeDictLabel(&state.node, label.slice(matched+1, labelLen-matched-1), childRemaining); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to store old child label: %w", err)
	}
	node.loader.ToBuilderInto(&state.extra)
	if err = state.node.StoreBuilderUncheckedDepth(&state.extra); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to store old child payload: %w", err)
	}
	oldChild := endNodeCellArena(&state.node, state.arena)

	fresh, freshExtra, err := d.buildMultiset(items, pos+matched+1, state)
	if err != nil {
		return nil, Slice{}, err
	}

	left, leftExtra, right, rightExtra := oldChild, &oldExtra, fresh, &freshExtra
	if keyBitAt(items[0].Key, pos+matched) == 0 {
		left, leftExtra, right, rightExtra = fresh, &freshExtra, oldChild, &oldExtra
	}
	return d.storeForkWithExtraSlices(label.slice(0, matched), left, leftExtra, right, rightExtra, remaining, state)
}

// multisetMoveDown handles a node whose label outlives the batch's common
// prefix: a new fork at matched takes the node, moved down under the rest of
// its label, on one side and a subtree built from the batch keys that leave
// the label on the other. Both sides hold keys of the batch, because the
// batch's first and last keys differ at matched.
func (d *AugmentedDictionary) multisetMoveDown(
	node *fixedDictNode,
	label *Slice,
	matched uint,
	items []DictBulkKV,
	pos, skip uint,
	state *augmentedMutationState,
) (*Cell, Slice, error) {
	side, err := label.BitAt(matched)
	if err != nil {
		return nil, Slice{}, err
	}
	mid := splitBatchAt(items, pos+matched)
	own, fresh := items[:mid], items[mid:]
	if side != 0 {
		own, fresh = fresh, own
	}

	childPos, childSkip := pos+matched+1, skip+matched+1
	var children [2]*Cell
	var extras [2]Slice
	if state.shouldForkMultiset(len(own), len(fresh)) {
		ownResult, freshResult := d.multisetMoveDownParallel(*node, own, fresh, childPos, childSkip, side, state)
		if ownResult.err != nil {
			return nil, Slice{}, ownResult.err
		}
		if freshResult.err != nil {
			return nil, Slice{}, freshResult.err
		}
		children[side], extras[side] = ownResult.cell, ownResult.extra
		children[side^1], extras[side^1] = freshResult.cell, freshResult.extra
	} else {
		children[side], extras[side], err = d.multisetNode(node, own, childPos, childSkip, state)
		if err != nil {
			return nil, Slice{}, err
		}
		if children[side] == nil {
			// The batch empties the old node, so the fresh keys are all that is
			// left below pos. Built from pos, their subtree already starts with
			// the merged edge: nothing is built under the fork only to be pulled
			// up again.
			return d.buildMultiset(fresh, pos, state)
		}
		children[side^1], extras[side^1], err = d.buildMultiset(fresh, childPos, state)
		if err != nil {
			return nil, Slice{}, err
		}
	}
	return d.joinMultisetChildren(label, matched, &children, &extras, d.keySz-pos, state)
}

// multisetOneChild handles a batch whose common prefix outlives the node's
// label: every key goes under one child and the other is carried over whole.
// The untouched child's augmentation is read only if the touched side
// survives; when the batch empties that side, the untouched child is merged up
// instead, exactly as DeleteMany does.
func (d *AugmentedDictionary) multisetOneChild(
	node *fixedDictNode,
	label *Slice,
	matched uint,
	items []DictBulkKV,
	pos uint,
	state *augmentedMutationState,
) (*Cell, Slice, error) {
	remaining := d.keySz - pos
	descend := keyBitAt(items[0].Key, pos+matched)
	target, targetTrace, err := node.refAndTrace(int(descend))
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to peek %d ref: %w", descend, err)
	}
	updated, updatedExtra, err := d.multisetBranch(target, targetTrace, items, pos+matched+1, state)
	if err != nil {
		return nil, Slice{}, err
	}

	kept, keptTrace, err := node.refAndTrace(int(descend ^ 1))
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to peek %d ref: %w", descend^1, err)
	}
	if updated == nil {
		return d.mergeBulkSurvivor(label, matched, uint64(descend^1), kept, keptTrace, remaining, state)
	}

	keptExtra, err := extractAugmentedNodeExtraViewWithTraceScratch(
		kept, keptTrace, remaining-matched-1, d.aug.SkipExtra, &state.skipScratch)
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to extract %d ref extra: %w", descend^1, err)
	}
	// The kept child becomes a ref of the rebuilt fork, so its trace rides on
	// the cell: the merkle update recognizes an untouched subtree by it.
	kept = kept.WithTrace(keptTrace)

	left, leftExtra, right, rightExtra := kept, &keptExtra, updated, &updatedExtra
	if descend == 0 {
		left, leftExtra, right, rightExtra = updated, &updatedExtra, kept, &keptExtra
	}
	return d.storeForkWithExtraSlices(label.slice(0, matched), left, leftExtra, right, rightExtra, remaining, state)
}

// joinMultisetChildren rebuilds a node over the two subtrees the batch left
// behind: a fork while both survive, nothing when neither does, and the
// survivor pulled up under a merged edge when one side is gone.
func (d *AugmentedDictionary) joinMultisetChildren(
	label *Slice,
	labelLen uint,
	children *[2]*Cell,
	extras *[2]Slice,
	remaining uint,
	state *augmentedMutationState,
) (*Cell, Slice, error) {
	if children[0] != nil && children[1] != nil {
		return d.storeForkWithExtraSlices(
			label.slice(0, labelLen), children[0], &extras[0], children[1], &extras[1], remaining, state)
	}
	if children[0] == nil && children[1] == nil {
		return nil, Slice{}, nil
	}

	survivor := 0
	if children[0] == nil {
		survivor = 1
	}
	return d.mergeBulkSurvivor(
		label, labelLen, uint64(survivor), children[survivor], children[survivor].Trace(), remaining, state)
}

// mergeBulkSurvivor pulls the one child left under a node up into it: the
// node's label, the survivor's edge bit and the survivor's own label become a
// single edge, exactly the merge a single delete performs.
func (d *AugmentedDictionary) mergeBulkSurvivor(
	label *Slice,
	labelLen uint,
	edge uint64,
	survivor *Cell,
	trace *Trace,
	remaining uint,
	state *augmentedMutationState,
) (*Cell, Slice, error) {
	childRemaining := remaining - labelLen - 1
	survivorNode, err := parseFixedDictNodeWithTrace(survivor, childRemaining, trace)
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to load surviving child: %w", err)
	}
	if err = survivorNode.rejectSpecial("augmented dict"); err != nil {
		return nil, Slice{}, err
	}
	survivorExtra, err := augmentedNodeExtraViewScratch(survivorNode, childRemaining, d.aug.SkipExtra, &state.skipScratch)
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to extract surviving child extra: %w", err)
	}

	var mergedLabel Builder
	if err = mergedLabel.storeSliceFromSlice(label.slice(0, labelLen), labelLen); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to append base label: %w", err)
	}
	if err = mergedLabel.StoreUInt(edge, 1); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to append survivor edge bit: %w", err)
	}
	survivorLabel := survivorNode.labelSlice()
	if err = mergedLabel.storeSliceFromSlice(&survivorLabel, survivorNode.labelLen); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to append survivor label: %w", err)
	}
	survivorNode.loader.ToBuilderInto(&state.extra)
	merged, err := d.storeNode(builderSliceView(&mergedLabel), &state.extra, remaining)
	if err != nil {
		return nil, Slice{}, err
	}
	return merged, survivorExtra, nil
}

// buildMultiset builds a fresh subtree from a non-empty batch whose entries
// reach no existing node. Every entry has to carry a value there: a deletion
// that arrives at its leaf names a key the dictionary does not hold.
func (d *AugmentedDictionary) buildMultiset(items []DictBulkKV, pos uint, state *augmentedMutationState) (*Cell, Slice, error) {
	remaining := d.keySz - pos
	firstCell := Cell{data: items[0].Key, bitsSz: uint16(d.keySz)}
	first := Slice{cell: &firstCell, bitStart: uint16(pos), bitEnd: uint16(d.keySz)}
	if len(items) == 1 {
		if items[0].Value == nil {
			return nil, Slice{}, fmt.Errorf("cannot delete key %x: %w", items[0].Key[:(d.keySz+7)/8], ErrNoSuchKeyInDict)
		}
		return d.storeLeafWithExtra(&first, items[0].Value, remaining, state)
	}

	// Distinct sorted keys share the common prefix of the first and the last,
	// and they diverge before the end.
	lastCell := Cell{data: items[len(items)-1].Key, bitsSz: uint16(d.keySz)}
	last := Slice{cell: &lastCell, bitStart: uint16(pos), bitEnd: uint16(d.keySz)}
	common, err := commonSlicePrefix(&first, &last, remaining)
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to match batch prefix: %w", err)
	}
	split := pos + common
	mid := splitBatchAt(items, split)
	left, right := items[:mid], items[mid:]

	var children [2]*Cell
	var extras [2]Slice
	if state.shouldForkMultiset(len(left), len(right)) {
		leftResult, rightResult := d.buildMultisetParallel(left, right, split+1, state)
		if leftResult.err != nil {
			return nil, Slice{}, leftResult.err
		}
		if rightResult.err != nil {
			return nil, Slice{}, rightResult.err
		}
		children[0], extras[0] = leftResult.cell, leftResult.extra
		children[1], extras[1] = rightResult.cell, rightResult.extra
	} else {
		if children[0], extras[0], err = d.buildMultiset(left, split+1, state); err != nil {
			return nil, Slice{}, err
		}
		if children[1], extras[1], err = d.buildMultiset(right, split+1, state); err != nil {
			return nil, Slice{}, err
		}
	}

	first.bitEnd = first.bitStart + uint16(common)
	return d.storeForkWithExtraSlices(&first, children[0], &extras[0], children[1], &extras[1], remaining, state)
}

// shouldForkMultiset is the Multiset fork rule: a fork runs its two sides
// concurrently only when workers are left and each side carries at least
// augMultisetParallelMinKeys keys of the batch.
func (s *augmentedMutationState) shouldForkMultiset(leftKeys, rightKeys int) bool {
	return s.parallelism > 1 && leftKeys >= augMultisetParallelMinKeys && rightKeys >= augMultisetParallelMinKeys
}

func (d *AugmentedDictionary) multisetChildrenParallel(
	node fixedDictNode,
	left, right []DictBulkKV,
	pos uint,
	state *augmentedMutationState,
) (augmentedBranchResult, augmentedBranchResult) {
	side := func(bit int, batch []DictBulkKV, branchState *augmentedMutationState) (*Cell, Slice, *augDiffReplayNode, error) {
		ref, trace, err := node.refAndTrace(bit)
		if err != nil {
			return nil, Slice{}, nil, fmt.Errorf("failed to peek %d ref: %w", bit, err)
		}
		cell, extra, err := d.multisetBranch(ref, trace, batch, pos, branchState)
		return cell, extra, nil, err
	}
	return runAugmentedBranches(
		state,
		len(left),
		len(left)+len(right),
		func(branchState *augmentedMutationState) (*Cell, Slice, *augDiffReplayNode, error) {
			return side(0, left, branchState)
		},
		func(branchState *augmentedMutationState) (*Cell, Slice, *augDiffReplayNode, error) {
			return side(1, right, branchState)
		},
	)
}

// multisetMoveDownParallel returns the moved node's result first and the
// fresh subtree's second, whichever side of the new fork each one takes.
func (d *AugmentedDictionary) multisetMoveDownParallel(
	node fixedDictNode,
	own, fresh []DictBulkKV,
	pos, skip uint,
	side uint8,
	state *augmentedMutationState,
) (augmentedBranchResult, augmentedBranchResult) {
	moveDown := func(branchState *augmentedMutationState) (*Cell, Slice, *augDiffReplayNode, error) {
		cell, extra, err := d.multisetNode(&node, own, pos, skip, branchState)
		return cell, extra, nil, err
	}
	build := func(branchState *augmentedMutationState) (*Cell, Slice, *augDiffReplayNode, error) {
		cell, extra, err := d.buildMultiset(fresh, pos, branchState)
		return cell, extra, nil, err
	}
	if side == 0 {
		return runAugmentedBranches(state, len(own), len(own)+len(fresh), moveDown, build)
	}
	freshResult, ownResult := runAugmentedBranches(state, len(fresh), len(own)+len(fresh), build, moveDown)
	return ownResult, freshResult
}

func (d *AugmentedDictionary) buildMultisetParallel(
	left, right []DictBulkKV,
	pos uint,
	state *augmentedMutationState,
) (augmentedBranchResult, augmentedBranchResult) {
	return runAugmentedBranches(
		state,
		len(left),
		len(left)+len(right),
		func(branchState *augmentedMutationState) (*Cell, Slice, *augDiffReplayNode, error) {
			cell, extra, err := d.buildMultiset(left, pos, branchState)
			return cell, extra, nil, err
		},
		func(branchState *augmentedMutationState) (*Cell, Slice, *augDiffReplayNode, error) {
			cell, extra, err := d.buildMultiset(right, pos, branchState)
			return cell, extra, nil, err
		},
	)
}
