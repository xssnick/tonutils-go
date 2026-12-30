package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"sort"
	"sync"
)

type Dictionary struct {
	keySz uint

	root *Cell

	trace *Trace
}

type HashmapKV struct {
	Key   *Cell
	Value *Cell
}

type DictKV struct {
	Key   *Slice
	Value *Slice
}

var ErrNoSuchKeyInDict = errors.New("no such key in dict")

// DictWalkBudget is the remaining number of logical node visits in a traversal.
// Share the same budget across nested walks in one goroutine. Each occurrence
// of a shared cell counts separately, since it contributes a different key prefix.
type DictWalkBudget int

// DefaultDictWalkBudget bounds a full dictionary traversal.
const DefaultDictWalkBudget DictWalkBudget = 1 << 20

// ErrDictWalkLimit means a traversal exhausted its logical node budget.
var ErrDictWalkLimit = errors.New("dictionary traversal limit exceeded")

// Visit charges one node before processing it. An empty walk costs nothing.
func (b *DictWalkBudget) Visit() error {
	if *b <= 0 {
		return ErrDictWalkLimit
	}
	*b--
	return nil
}

func NewDict(keySz uint) *Dictionary {
	return &Dictionary{
		keySz: keySz,
	}
}

func (c *Cell) AsDict(keySz uint) *Dictionary {
	return &Dictionary{
		keySz: keySz,
		root:  c,
	}
}

// AsDictWithTrace creates a traced dictionary view without copying the root
// cell. Dictionary traversals carry trace separately through child edges.
func (c *Cell) AsDictWithTrace(keySz uint, trace *Trace) *Dictionary {
	return &Dictionary{
		keySz: keySz,
		root:  c,
		trace: trace,
	}
}

// DictBulkKV is a key/value pair for NewDictFromItems. Only the first key-size
// bits of Key are used as the key.
type DictBulkKV struct {
	Key   []byte
	Value *Builder
}

// NewDictFromItems builds a dictionary from all key/value pairs at once,
// constructing the tree bottom-up so every node is finalized (hashed) exactly
// once instead of re-hashing the insert path per key. Dict serialization is
// canonical, so the result is bit-identical to sequential Set calls over the
// same items; on duplicate keys the last item wins, matching sequential Set.
// The items slice is reordered in place.
func NewDictFromItems(keySz uint, items []DictBulkKV) (*Dictionary, error) {
	if err := validateDictKeySize(keySz); err != nil {
		return nil, err
	}

	d := NewDict(keySz)
	if len(items) == 0 {
		return d, nil
	}

	keyBytes := int(keySz+7) / 8
	for i := range items {
		if len(items[i].Key) < keyBytes {
			return nil, fmt.Errorf("key of item %d is shorter than %d bits", i, keySz)
		}
		if items[i].Value == nil {
			return nil, fmt.Errorf("value builder of item %d is nil", i)
		}
	}

	sortDictBulkItems(items, keySz)

	// keep the last item of each equal-key run, like sequential Set
	unique := items[:0]
	for i := 0; i < len(items); {
		j := i + 1
		for j < len(items) && compareDictBulkKeys(items[i].Key, items[j].Key, keySz) == 0 {
			j++
		}
		unique = append(unique, items[j-1])
		i = j
	}
	items = unique

	arena := newDictBuildArena(2*len(items)-1, dictBulkArenaDataBytes(items, keySz))
	root, err := d.buildFromSorted(items, 0, arena, 1)
	if err != nil {
		return nil, err
	}
	d.root = root
	return d, nil
}

// buildFromSorted builds the subtree over items whose keys all share the
// first pos bits and returns its finalized node cell.
func (d *Dictionary) buildFromSorted(items []DictBulkKV, pos uint, arena *dictBuildArena, workers int) (*Cell, error) {
	remaining := d.keySz - pos
	// Only the endpoints of this sorted range are needed. The label is copied
	// into the result, so these key views stay on this recursion frame.
	firstCell := Cell{data: items[0].Key, bitsSz: uint16(d.keySz)}
	first := Slice{cell: &firstCell, bitStart: uint16(pos), bitEnd: uint16(d.keySz)}
	if len(items) == 1 {
		return d.storeLeafArena(arena, &first, items[0].Value, remaining)
	}

	// with sorted distinct keys the common prefix of the whole run equals the
	// common prefix of its first and last keys, and they diverge before the end
	lastCell := Cell{data: items[len(items)-1].Key, bitsSz: uint16(d.keySz)}
	last := Slice{cell: &lastCell, bitStart: uint16(pos), bitEnd: uint16(d.keySz)}
	common, err := commonSlicePrefix(&first, &last, remaining)
	if err != nil {
		return nil, err
	}

	split := pos + common
	mid := sort.Search(len(items), func(i int) bool {
		return items[i].Key[split/8]>>(7-split%8)&1 != 0
	})

	var left, right *Cell
	if workers > 1 && mid >= dictMultisetParallelMinKeys && len(items)-mid >= dictMultisetParallelMinKeys {
		left, right, err = d.buildParallelFork(items, mid, split+1, arena, workers)
	} else {
		left, err = d.buildFromSorted(items[:mid], split+1, arena, workers)
		if err != nil {
			return nil, err
		}
		right, err = d.buildFromSorted(items[mid:], split+1, arena, workers)
	}
	if err != nil {
		return nil, err
	}

	first.bitEnd = uint16(split)
	return d.storeForkArena(arena, &first, left, right, remaining)
}

// Split the arena before the two branches start. Each owns its window
// exclusively, and the parent retains the remaining space for its fork.
func (d *Dictionary) buildParallelFork(items []DictBulkKV, mid int, pos uint, arena *dictBuildArena, workers int) (*Cell, *Cell, error) {
	leftWorkers := max(1, min(workers*mid/len(items), workers-1))
	var window dictBuildArena
	arena.carveShareInto(&window, mid, len(items))

	var left *Cell
	var leftErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		left, leftErr = d.buildFromSorted(items[:mid], pos, &window, leftWorkers)
	})
	right, err := d.buildFromSorted(items[mid:], pos, arena, workers-leftWorkers)
	wg.Wait()
	if leftErr != nil {
		return nil, nil, leftErr
	}
	return left, right, err
}

// compareDictBulkKeys compares the first keySz bits of two keys.
func compareDictBulkKeys(a, b []byte, keySz uint) int {
	full := keySz / 8
	if c := bytes.Compare(a[:full], b[:full]); c != 0 {
		return c
	}

	rest := keySz % 8
	if rest == 0 {
		return 0
	}
	mask := byte(0xFF) << (8 - rest)
	av, bv := a[full]&mask, b[full]&mask
	switch {
	case av < bv:
		return -1
	case av > bv:
		return 1
	}
	return 0
}

func (c *Slice) ToDict(keySz uint) (*Dictionary, error) {
	root, err := c.WithoutTrace().ToCell()
	if err != nil {
		return nil, err
	}

	if err = validateDictKeySize(keySz); err != nil {
		return nil, fmt.Errorf("failed to validate dict: %w", err)
	}

	return (&Dictionary{
		keySz: keySz,
		root:  root,
	}).SetTrace(c.trace), nil
}

func (c *Slice) MustLoadDict(keySz uint) *Dictionary {
	ld, err := c.LoadDict(keySz)
	if err != nil {
		panic(err)
	}
	return ld
}

func (c *Slice) LoadDict(keySz uint) (*Dictionary, error) {
	root, has, err := c.loadMaybeRefCell()
	if err != nil {
		return nil, fmt.Errorf("failed to load ref for dict, err: %w", err)
	}

	if !has {
		return (&Dictionary{
			keySz: keySz,
		}).SetTrace(c.trace), nil
	}

	if err = validateDictKeySize(keySz); err != nil {
		return nil, fmt.Errorf("failed to validate dict: %w", err)
	}

	return (&Dictionary{
		keySz: keySz,
		root:  root,
	}).SetTrace(root.Trace()), nil
}

// LoadOptionalDict loads a HashmapE and returns nil for its empty encoding.
// Use this when nil and an allocated empty Dictionary have the same domain
// meaning; LoadDict retains its historical always-non-nil result.
func (c *Slice) LoadOptionalDict(keySz uint) (*Dictionary, error) {
	if err := validateDictKeySize(keySz); err != nil {
		return nil, fmt.Errorf("failed to validate dict: %w", err)
	}

	root, has, err := c.loadMaybeRefCell()
	if err != nil {
		return nil, fmt.Errorf("failed to load ref for dict, err: %w", err)
	}
	if !has {
		return nil, nil
	}

	return (&Dictionary{
		keySz: keySz,
		root:  root,
	}).SetTrace(root.Trace()), nil
}

func (d *Dictionary) GetKeySize() uint {
	if d == nil {
		return 0
	}
	return d.keySz
}

func (d *Dictionary) Copy() *Dictionary {
	return &Dictionary{
		keySz: d.keySz,
		root:  d.root,
		trace: d.trace,
	}
}

func (d *Dictionary) SetTrace(trace *Trace) *Dictionary {
	if d == nil {
		return nil
	}
	d.trace = trace
	d.root = d.root.withTraceCombined(trace)
	return d
}

func (d *Dictionary) tracedRoot() *Cell {
	return d.root.withTraceCombined(d.trace)
}

func (d *Dictionary) setRoot(root *Cell) {
	d.root = root
}

func (d *Dictionary) SetIntKey(key *big.Int, value *Cell) error {
	if value == nil {
		return d.DeleteIntKey(key)
	}
	if d == nil {
		return fmt.Errorf("dict is nil")
	}
	var keyBuilder Builder
	initIntKeyBuilder(key, d.keySz, &keyBuilder)
	keyCell := Cell{data: keyBuilder.data[:keyBuilder.usedBytes()], bitsSz: uint16(keyBuilder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	_, err := d.setValueWithModeSlice(&keySlice, dictSetValue{cell: value}, DictSetModeSet)
	return err
}

// dictSetValue keeps Cell-based setters from allocating a 192-byte Builder at
// the API boundary. The cell is converted into a stack-local builder only at
// the leaf that stores it; builder-based APIs retain their existing path.
type dictSetValue struct {
	builder *Builder
	cell    *Cell
}

func (d *Dictionary) storeLeaf(keyPfx *Slice, value *Builder, keyOffset uint) (*Cell, error) {
	if value == nil {
		return nil, nil
	}
	return storeDictNodeTraced(keyPfx, value, keyOffset, d.trace)
}

func (d *Dictionary) storeSetLeaf(keyPfx *Slice, value dictSetValue, keyOffset uint) (*Cell, error) {
	if value.cell == nil {
		return d.storeLeaf(keyPfx, value.builder, keyOffset)
	}

	var builder Builder
	value.cell.ToBuilderInto(&builder)
	return d.storeLeaf(keyPfx, &builder, keyOffset)
}

func (d *Dictionary) Set(key, value *Cell) error {
	if value == nil {
		return d.Delete(key)
	}

	_, err := d.SetWithMode(key, value, DictSetModeSet)
	return err
}

func (d *Dictionary) SetBuilder(key *Cell, value *Builder) error {
	_, err := d.SetBuilderWithMode(key, value, DictSetModeSet)
	return err
}

func (d *Dictionary) SetWithMode(key, value *Cell, mode DictSetMode) (bool, error) {
	if value == nil {
		return false, fmt.Errorf("value is nil")
	}
	if d == nil {
		return false, fmt.Errorf("dict is nil")
	}
	if key == nil || key.BitsSize() != d.keySz {
		return false, fmt.Errorf("invalid key size")
	}

	var keySlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return false, fmt.Errorf("failed to load key: %w", err)
	}
	return d.setValueWithModeSlice(&keySlice, dictSetValue{cell: value}, mode)
}

func (d *Dictionary) SetBuilderWithMode(key *Cell, value *Builder, mode DictSetMode) (bool, error) {
	if d == nil {
		return false, fmt.Errorf("dict is nil")
	}
	if key == nil || key.BitsSize() != d.keySz {
		return false, fmt.Errorf("invalid key size")
	}
	if value == nil {
		return false, fmt.Errorf("value builder is nil")
	}

	var keySlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return false, fmt.Errorf("failed to load key: %w", err)
	}
	return d.setBuilderWithModeSlice(&keySlice, value, mode)
}

// SetBuilderBySliceKeyWithMode stores a value using the first key-size
// remaining bits of key without materializing a key cell.
func (d *Dictionary) SetBuilderBySliceKeyWithMode(key *Slice, value *Builder, mode DictSetMode) (bool, error) {
	if d == nil {
		return false, fmt.Errorf("dict is nil")
	}
	if value == nil {
		return false, fmt.Errorf("value builder is nil")
	}
	keySlice, err := fixedDictKeySlice(key, d.keySz)
	if err != nil {
		return false, fmt.Errorf("invalid key size")
	}
	return d.setBuilderWithModeSlice(&keySlice, value, mode)
}

// SetBuilderByIntKeyWithMode stores a value using a stack-local integer key
// representation, avoiding key cell finalization and hashing.
func (d *Dictionary) SetBuilderByIntKeyWithMode(key *big.Int, value *Builder, mode DictSetMode) (bool, error) {
	if d == nil {
		return false, fmt.Errorf("dict is nil")
	}
	if value == nil {
		return false, fmt.Errorf("value builder is nil")
	}
	var builder Builder
	initIntKeyBuilder(key, d.keySz, &builder)
	keyCell := Cell{data: builder.data[:builder.usedBytes()], bitsSz: uint16(builder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.setBuilderWithModeSlice(&keySlice, value, mode)
}

func (d *Dictionary) setBuilderWithModeSlice(keySlice *Slice, value *Builder, mode DictSetMode) (bool, error) {
	return d.setValueWithModeSlice(keySlice, dictSetValue{builder: value}, mode)
}

func (d *Dictionary) setValueWithModeSlice(keySlice *Slice, value dictSetValue, mode DictSetMode) (bool, error) {
	newRoot, _, changed, err := d.set(d.root, CombineTraces(d.root.Trace(), d.trace), keySlice, d.keySz, value, mode)
	if err != nil {
		return false, fmt.Errorf("failed to set value in dict, err: %w", err)
	}
	if changed {
		d.setRoot(newRoot)
	}
	return changed, nil
}

// A resident ordinary fork with a canonical empty label needs only the next
// key bit. Traces and virtual views must still descend through the node parser.
func directMutationFork(branch *Cell, trace *Trace, remaining uint, key *Slice) bool {
	return trace == nil && branch.meta == nil && branch.flags&(cellFlagSpecial|cellFlagLazy) == 0 &&
		remaining != 0 && key.BitsLeft() == remaining && isEmptyLabelDictFork(branch, false)
}

// set walks down to the key and rebuilds the path on the way back up. The trace
// travels beside branch instead of on it: the descent reaches a child through
// its parent's Slice, which already holds the child trace, and attaching that
// trace to the child cell would allocate a copy of the cell per visited node.
func (d *Dictionary) set(branch *Cell, trace *Trace, pfx *Slice, keyOffset uint, value dictSetValue, mode DictSetMode) (*Cell, *Slice, bool, error) {
	if branch == nil {
		if mode == DictSetModeReplace {
			return nil, nil, false, nil
		}
		leaf, err := d.storeSetLeaf(pfx, value, keyOffset)
		return leaf, nil, err == nil, err
	}

	if directMutationFork(branch, trace, keyOffset, pfx) {
		refIdx := int(keyBitAt(pfx.cell.data, uint(pfx.bitStart)))
		pfx.bitStart++
		child := branch.refs[refIdx]
		ref, oldValue, changed, err := d.set(child, child.Trace(), pfx, keyOffset-1, value, mode)
		if err != nil {
			return nil, nil, false, fmt.Errorf("failed to dive into %d ref of branch: %w", refIdx, err)
		}
		if !changed {
			return branch, oldValue, false, nil
		}
		view := newCellRefView(branch)
		cloned, changed, err := view.cloneWithRef(refIdx, ref, d.trace)
		return cloned, oldValue, changed, err
	}

	var node fixedDictNode
	err := node.load(branch, keyOffset, trace)
	if err != nil {
		return nil, nil, false, err
	}
	if err = node.resolveIfSpecial(keyOffset, trace, nil); err != nil {
		return nil, nil, false, err
	}
	if err = node.rejectSpecial("dict"); err != nil {
		return nil, nil, false, err
	}
	if err = node.validateForkShape(keyOffset, false); err != nil {
		return nil, nil, false, err
	}

	bitsMatches, isNewRight, _, err := matchLabelView(node.label, node.labelLen, pfx)
	if err != nil {
		return nil, nil, false, fmt.Errorf("failed to match key prefix: %w", err)
	}

	if bitsMatches == node.labelLen {
		if pfx.BitsLeft() == 0 {
			if mode == DictSetModeAdd {
				return node.cell, node.value(), false, nil
			}
			nodeLabel := node.labelSlice()
			leaf, err := d.storeSetLeaf(&nodeLabel, value, keyOffset)
			return leaf, node.value(), err == nil, err
		}

		refIdx := int(pfx.MustLoadUInt(1))
		ref, refTrace, err := node.refAndTrace(refIdx)
		if err != nil {
			return nil, nil, false, fmt.Errorf("failed to load %d ref: %w", refIdx, err)
		}

		ref, oldValue, changed, err := d.set(ref, refTrace, pfx, keyOffset-(bitsMatches+1), value, mode)
		if err != nil {
			return nil, nil, false, fmt.Errorf("failed to dive into %d ref of branch: %w", refIdx, err)
		}
		if !changed {
			return node.cell, oldValue, false, nil
		}

		canonical, decided := node.canonicalLabelFast(keyOffset)
		if !decided {
			canonical, err = node.hasCanonicalLabel(keyOffset)
			if err != nil {
				return nil, nil, false, err
			}
		}
		if canonical {
			cloned, changed, err := node.cloneWithRef(refIdx, ref, d.trace)
			return cloned, oldValue, changed, err
		}
		cloned, changed, err := node.rebuildNonCanonicalFixedForkWithRef(refIdx, ref, keyOffset, d.trace)
		return cloned, oldValue, changed, err
	}

	if mode == DictSetModeReplace {
		return node.cell, nil, false, nil
	}

	prefixLabel, labelRemainder, err := node.splitLabel(bitsMatches)
	if err != nil {
		return nil, nil, false, fmt.Errorf("failed to split old child label: %w", err)
	}

	oldChild := BeginCell().SetTrace(d.trace)
	if err = storeDictLabel(oldChild, &labelRemainder, keyOffset-(bitsMatches+1)); err != nil {
		return nil, nil, false, fmt.Errorf("failed to store old child label: %w", err)
	}
	var oldPayload Builder
	node.loader.ToBuilderInto(&oldPayload)
	if err = oldChild.StoreBuilderUncheckedDepth(&oldPayload); err != nil {
		return nil, nil, false, fmt.Errorf("failed to store old child payload: %w", err)
	}

	newChild, err := d.storeSetLeaf(pfx, value, keyOffset-(bitsMatches+1))
	if err != nil {
		return nil, nil, false, fmt.Errorf("failed to store new child leaf: %w", err)
	}

	oldChildCell, err := oldChild.EndCellSpecial(false)
	if err != nil {
		return nil, nil, false, err
	}

	left, right := newChild, oldChildCell
	if isNewRight {
		left, right = right, left
	}

	newBranch, err := d.storeForkArena(nil, &prefixLabel, left, right, keyOffset)
	return newBranch, nil, err == nil, err
}

// lookupDelete carries the trace beside branch for the same reason set does.
func (d *Dictionary) lookupDelete(branch *Cell, trace *Trace, pfx *Slice, keyOffset uint) (*Slice, *Cell, bool, error) {
	if branch == nil {
		return nil, nil, false, nil
	}

	var node fixedDictNode
	var ref *Cell
	var refTrace *Trace
	var refIdx int
	var err error
	direct := directMutationFork(branch, trace, keyOffset, pfx)
	if direct {
		refIdx = int(keyBitAt(pfx.cell.data, uint(pfx.bitStart)))
		pfx.bitStart++
		ref = branch.refs[refIdx]
		refTrace = ref.Trace()
	} else {
		err = node.load(branch, keyOffset, trace)
		if err != nil {
			return nil, nil, false, err
		}
		if err = node.resolveIfSpecial(keyOffset, trace, nil); err != nil {
			return nil, nil, false, err
		}
		if err = node.rejectSpecial("dict"); err != nil {
			return nil, nil, false, err
		}
		if err = node.validateForkShape(keyOffset, false); err != nil {
			return nil, nil, false, err
		}

		nodeLabel := node.labelSlice()
		bitsMatches, err := consumeCommonPrefix(&nodeLabel, pfx, node.labelLen)
		if err != nil {
			return nil, nil, false, fmt.Errorf("failed to match key prefix: %w", err)
		}
		if bitsMatches < node.labelLen {
			return nil, nil, false, nil
		}
		if pfx.BitsLeft() == 0 {
			return node.value(), nil, true, nil
		}

		refIdx = int(pfx.MustLoadUInt(1))
		ref, refTrace, err = node.refAndTrace(refIdx)
		if err != nil {
			return nil, nil, false, fmt.Errorf("failed to load %d ref: %w", refIdx, err)
		}
	}

	nextKeyOffset := keyOffset - node.labelLen - 1
	removed, newChild, changed, err := d.lookupDelete(ref, refTrace, pfx, nextKeyOffset)
	if err != nil {
		return nil, nil, false, fmt.Errorf("failed to dive into %d ref of branch: %w", refIdx, err)
	}
	if !changed {
		return nil, nil, false, nil
	}

	if direct {
		if newChild != nil {
			view := newCellRefView(branch)
			cloned, changed, err := view.cloneWithRef(refIdx, newChild, d.trace)
			return removed, cloned, changed, err
		}
		// Only the collapsed fork needs its label and payload cursor for
		// the sibling merge. The direct descent left this parent unparsed.
		err = node.load(branch, keyOffset, nil)
		if err != nil {
			return nil, nil, false, err
		}
	}

	if newChild == nil {
		otherIdx := refIdx ^ 1
		otherRef, otherTrace, err := node.refAndTrace(otherIdx)
		if err != nil {
			return nil, nil, false, fmt.Errorf("failed to load neighbour ref %d: %w", otherIdx, err)
		}

		// The merge reads the surviving sibling's content — a node the descent
		// never visited. Parse through the same boundary-aware path as ordinary
		// descent: a lazy CellDB placeholder must materialize before special-cell
		// classification, while a real library/pruned node keeps the VM resolver
		// and error semantics attached to the walk trace.
		var otherNode fixedDictNode
		err = otherNode.load(otherRef, nextKeyOffset, otherTrace)
		if err != nil {
			return nil, nil, false, fmt.Errorf("failed to load neighbour ref %d: %w", otherIdx, err)
		}
		if err = otherNode.resolveIfSpecial(nextKeyOffset, otherTrace, nil); err != nil {
			return nil, nil, false, fmt.Errorf("failed to load neighbour ref %d: %w", otherIdx, err)
		}
		if err = otherNode.rejectSpecial("dict"); err != nil {
			return nil, nil, false, fmt.Errorf("failed to load neighbour ref %d: %w", otherIdx, err)
		}
		if trace := otherNode.loader.Trace(); trace != nil {
			if err = trace.PendingError(); err != nil {
				return nil, nil, false, err
			}
		}
		if err = otherNode.validateForkShape(nextKeyOffset, false); err != nil {
			return nil, nil, false, fmt.Errorf("failed to load neighbour ref %d: %w", otherIdx, err)
		}

		otherLabel := otherNode.labelSlice()
		mergedLabel, err := node.mergedEdgeLabel(uint64(otherIdx), &otherLabel, "neighbour")
		if err != nil {
			return nil, nil, false, err
		}

		var survivorPayload Builder
		otherNode.loader.ToBuilderInto(&survivorPayload)
		merged, err := d.storeLeaf(mergedLabel, &survivorPayload, keyOffset)
		if err != nil {
			return nil, nil, false, err
		}
		return removed, merged, true, nil
	}

	canonical, decided := node.canonicalLabelFast(keyOffset)
	if !decided {
		canonical, err = node.hasCanonicalLabel(keyOffset)
		if err != nil {
			return nil, nil, false, err
		}
	}
	if canonical {
		cloned, changed, err := node.cloneWithRef(refIdx, newChild, d.trace)
		return removed, cloned, changed, err
	}
	cloned, changed, err := node.rebuildNonCanonicalFixedForkWithRef(refIdx, newChild, keyOffset, d.trace)
	return removed, cloned, changed, err
}

func (d *Dictionary) Delete(key *Cell) error {
	if d == nil {
		return nil
	}
	if key == nil || key.BitsSize() != d.keySz {
		return fmt.Errorf("incorrect key size")
	}

	var keySlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return fmt.Errorf("failed to load key: %w", err)
	}
	_, err := d.deleteBySliceKey(&keySlice)
	return err
}

// DeleteBySliceKey removes the entry selected by the first key-size remaining
// bits of key without materializing a key cell. It reports whether an entry was
// removed.
func (d *Dictionary) DeleteBySliceKey(key *Slice) (bool, error) {
	if d == nil {
		return false, nil
	}
	keySlice, err := fixedDictKeySlice(key, d.keySz)
	if err != nil {
		return false, err
	}
	return d.deleteBySliceKey(&keySlice)
}

// DeleteByIntKey removes an integer key using stack-local key storage.
func (d *Dictionary) DeleteByIntKey(key *big.Int) (bool, error) {
	if d == nil {
		return false, nil
	}
	var builder Builder
	initIntKeyBuilder(key, d.keySz, &builder)
	keyCell := Cell{data: builder.data[:builder.usedBytes()], bitsSz: uint16(builder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.deleteBySliceKey(&keySlice)
}

func (d *Dictionary) deleteBySliceKey(keySlice *Slice) (bool, error) {

	_, newRoot, changed, err := d.lookupDelete(d.root, CombineTraces(d.root.Trace(), d.trace), keySlice, d.keySz)
	if err != nil {
		return false, err
	}
	if changed {
		d.setRoot(newRoot)
	}
	return changed, nil
}

func (d *Dictionary) DeleteIntKey(key *big.Int) error {
	_, err := d.DeleteByIntKey(key)
	return err
}

// LoadValueByIntKey is the same as LoadValue, but constructs the key cell from int.
func (d *Dictionary) LoadValueByIntKey(key *big.Int) (*Slice, error) {
	value := new(Slice)
	if err := d.LoadValueByIntKeyInto(key, value); err != nil {
		return nil, err
	}
	return value, nil
}

// LoadValueByIntKeyInto is LoadValueByIntKey with caller-owned result storage.
func (d *Dictionary) LoadValueByIntKeyInto(key *big.Int, value *Slice) error {
	var builder Builder
	initIntKeyBuilder(key, d.keySz, &builder)
	cell := Cell{data: builder.data[:builder.usedBytes()], bitsSz: uint16(builder.bitsSz)}
	keySlice := Slice{cell: &cell, bitEnd: cell.bitsSz}
	return d.findKeySliceInto(&keySlice, value, dictWalk{})
}

// LoadValueByUintKey is the same as LoadValue, but constructs the key cell from uint,
// without a big.Int allocation.
func (d *Dictionary) LoadValueByUintKey(key uint64) (*Slice, error) {
	value := new(Slice)
	if err := d.LoadValueByUintKeyInto(key, value); err != nil {
		return nil, err
	}
	return value, nil
}

// LoadValueByUintKeyInto is LoadValueByUintKey with caller-owned result storage.
func (d *Dictionary) LoadValueByUintKeyInto(key uint64, value *Slice) error {
	if key>>d.keySz != 0 {
		panic(ErrTooBigValue)
	}
	if d.keySz > maxDictKeyBits {
		panic(ErrTooBigSize)
	}
	return findKeyWordInto(d.root, d.trace, key, d.keySz, value, dictWalk{})
}

// Non-canonical labels, keys sharing fewer than width-64 leading
// zeroes, and traced or lazy roots use the general wide lookup.
func findWideUintSlow(c *Cell, trace *Trace, key uint64, width uint, value *Slice, walk dictWalk) error {
	var b Builder
	if err := initUintKeyBuilder(key, width, &b); err != nil {
		return err
	}
	cell := Cell{data: b.data[:b.usedBytes()], bitsSz: uint16(width)}
	k := Slice{cell: &cell, bitEnd: cell.bitsSz}
	d := Dictionary{root: c, trace: trace, keySz: width}
	return d.findKeySliceInto(&k, value, walk)
}

// LoadValueByBytesKey is the same as LoadValue, but takes the key as raw
// big-endian bytes (the first key-size bits), without building and hashing
// a key cell.
func (d *Dictionary) LoadValueByBytesKey(key []byte) (*Slice, error) {
	value := new(Slice)
	if err := d.LoadValueByBytesKeyInto(key, value); err != nil {
		return nil, err
	}
	return value, nil
}

// LoadValueByBytesKeyInto is LoadValueByBytesKey with caller-owned result storage.
func (d *Dictionary) LoadValueByBytesKeyInto(key []byte, value *Slice) error {
	if uint(len(key))*8 < d.keySz {
		return fmt.Errorf("incorrect key size")
	}

	cell := Cell{data: key, bitsSz: uint16(d.keySz)}
	keySlice := Slice{cell: &cell, bitEnd: cell.bitsSz}
	return d.findKeySliceInto(&keySlice, value, dictWalk{})
}

// LoadValueBySliceKeyInto loads a value using the first key-size remaining
// bits of key without materializing and hashing a key cell.
func (d *Dictionary) LoadValueBySliceKeyInto(key *Slice, value *Slice) error {
	keySlice, err := fixedDictKeySlice(key, d.keySz)
	if err != nil {
		return err
	}
	return d.findKeySliceInto(&keySlice, value, dictWalk{})
}

func fixedDictKeySlice(key *Slice, bits uint) (Slice, error) {
	if key == nil || key.BitsLeft() < bits {
		return Slice{}, fmt.Errorf("incorrect key size")
	}

	keySlice := *key
	keySlice.bitEnd = keySlice.bitStart + uint16(bits)
	keySlice.refEnd = keySlice.refStart
	keySlice.trace = nil
	return keySlice, nil
}

// SetBuilderByBytesKey is the same as SetBuilder, but takes the key as raw
// big-endian bytes (the first key-size bits), without building and hashing
// a key cell.
func (d *Dictionary) SetBuilderByBytesKey(key []byte, value *Builder) error {
	_, err := d.SetBuilderByBytesKeyWithMode(key, value, DictSetModeSet)
	return err
}

// SetBuilderByBytesKeyWithMode is SetBuilderWithMode without materializing a
// key cell.
func (d *Dictionary) SetBuilderByBytesKeyWithMode(key []byte, value *Builder, mode DictSetMode) (bool, error) {
	if d == nil {
		return false, fmt.Errorf("dict is nil")
	}
	if uint(len(key))*8 < d.keySz {
		return false, fmt.Errorf("incorrect key size")
	}
	if value == nil {
		return false, fmt.Errorf("value builder is nil")
	}

	cell := Cell{data: key, bitsSz: uint16(d.keySz)}
	keySlice := Slice{cell: &cell, bitEnd: cell.bitsSz}
	return d.setBuilderWithModeSlice(&keySlice, value, mode)
}

// SetBuilderByUintKey stores a zero-extended unsigned key without a big.Int or
// materialized key cell.
func (d *Dictionary) SetBuilderByUintKey(key uint64, value *Builder) error {
	_, err := d.SetBuilderByUintKeyWithMode(key, value, DictSetModeSet)
	return err
}

// SetBuilderByUintKeyWithMode is SetBuilderWithMode for a zero-extended
// unsigned key.
func (d *Dictionary) SetBuilderByUintKeyWithMode(key uint64, value *Builder, mode DictSetMode) (bool, error) {
	if d == nil {
		return false, fmt.Errorf("dict is nil")
	}
	if value == nil {
		return false, fmt.Errorf("value builder is nil")
	}

	var keyBuilder Builder
	if err := initUintKeyBuilder(key, d.keySz, &keyBuilder); err != nil {
		return false, err
	}
	keyCell := Cell{data: keyBuilder.data[:keyBuilder.usedBytes()], bitsSz: uint16(keyBuilder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.setBuilderWithModeSlice(&keySlice, value, mode)
}

// DeleteByBytesKey is the same as Delete, but takes the key as raw big-endian
// bytes (the first key-size bits), without building and hashing a key cell.
func (d *Dictionary) DeleteByBytesKey(key []byte) error {
	if d == nil {
		return nil
	}
	if uint(len(key))*8 < d.keySz {
		return fmt.Errorf("incorrect key size")
	}

	cell := Cell{data: key, bitsSz: uint16(d.keySz)}
	keySlice := Slice{cell: &cell, bitEnd: cell.bitsSz}
	_, err := d.deleteBySliceKey(&keySlice)
	return err
}

func (d *Dictionary) LoadMin() (*Cell, *Slice, error) {
	return d.LoadMinMax(false, false)
}

func (d *Dictionary) LoadMax() (*Cell, *Slice, error) {
	return d.LoadMinMax(true, false)
}

func (d *Dictionary) LoadMinAndDelete() (*Cell, *Slice, error) {
	return d.LoadMinMaxAndDelete(false, false)
}

func (d *Dictionary) LoadMaxAndDelete() (*Cell, *Slice, error) {
	return d.LoadMinMaxAndDelete(true, false)
}

// LoadValue - searches key in the underline dict cell and returns its value
//
//	If key is not found ErrNoSuchKeyInDict will be returned
func (d *Dictionary) LoadValue(key *Cell) (*Slice, error) {
	value := new(Slice)
	if err := d.LoadValueInto(key, value); err != nil {
		return nil, err
	}
	return value, nil
}

// LoadValueWithResolver performs one lookup with an explicit special-node
// resolver. It is used by unmetered VM library lookup, where no execution
// trace is installed and the resolver must not become dictionary state.
func (d *Dictionary) LoadValueWithResolver(key *Cell, resolver DictSpecialResolver) (*Slice, error) {
	value := new(Slice)
	if key == nil || key.BitsSize() != d.keySz {
		return nil, fmt.Errorf("incorrect key size")
	}

	var keySlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return nil, fmt.Errorf("failed to load lookup key: %w", err)
	}
	if err := d.findKeySliceInto(&keySlice, value, dictWalk{resolver: resolver}); err != nil {
		return nil, err
	}
	return value, nil
}

// LoadValueInto is LoadValue with caller-owned result storage.
func (d *Dictionary) LoadValueInto(key *Cell, value *Slice) error {
	if key == nil || key.BitsSize() != d.keySz {
		return fmt.Errorf("incorrect key size")
	}

	return d.findKeyInto(key, value)
}

func (d *Dictionary) LoadMinMax(fetchMax bool, invertFirst bool) (*Cell, *Slice, error) {
	if d == nil || d.root == nil {
		return nil, nil, ErrNoSuchKeyInDict
	}

	key := BeginCell()
	branch := d.root
	branchTrace := CombineTraces(branch.Trace(), d.trace)
	remaining := d.keySz

	// the descent reuses a value slice, only the found value escapes
	var loader Slice
	for {
		if err := branch.BeginParseIntoWithTrace(&loader, branchTrace); err != nil {
			return nil, nil, err
		}
		if loader.cell.IsSpecial() {
			resolved, err := resolveDictNodeCell(loader.cell, branchTrace, nil, "dict")
			if err != nil {
				return nil, nil, err
			}
			branchTrace = CombineTraces(resolved.Trace(), branchTrace)
			if err = resolved.BeginParseIntoWithTrace(&loader, nil); err != nil {
				return nil, nil, err
			}
			loader.SetTrace(branchTrace)
		}

		labelLen, keyBuilder, err := loadLabel(remaining, &loader, key)
		if err != nil {
			return nil, nil, err
		}
		key = keyBuilder

		// a fork must hold nothing but its label and exactly two references;
		// an augmented tree walked as a plain dictionary keeps its extras
		if labelLen < remaining {
			if loader.BitsLeft() != 0 || loader.RefsNum() != 2 {
				return nil, nil, ErrInvalidDictForkNode
			}
		}
		remaining -= labelLen

		if remaining == 0 {
			value := loader
			return key.EndCell(), &value, nil
		}

		bit := fetchMax
		if key.BitsUsed() == 0 && invertFirst {
			bit = !bit
		}

		if err := key.StoreBoolBit(bit); err != nil {
			return nil, nil, err
		}

		refIdx := 0
		if bit {
			refIdx = 1
		}
		next, nextTrace, err := loader.refAndTraceAt(refIdx)
		if err != nil {
			return nil, nil, err
		}
		branch = next
		branchTrace = nextTrace
		remaining--
	}
}

// LoadMinMaxAndDelete runs a full boundary lookup (charging every node load)
// followed by a separate delete walk over the now-loaded path (reload prices,
// then new-cell creation on the way back up), as the reference does. Keeping
// the two walks distinct keeps the point at which an exhausted gas limit
// interrupts the operation — and so the reported gas usage — identical.
func (d *Dictionary) LoadMinMaxAndDelete(fetchMax bool, invertFirst bool) (*Cell, *Slice, error) {
	if d == nil || d.root == nil {
		return nil, nil, ErrNoSuchKeyInDict
	}

	key, value, err := d.LoadMinMax(fetchMax, invertFirst)
	if err != nil {
		return nil, nil, err
	}

	var keySlice Slice
	if err = key.BeginParseInto(&keySlice); err != nil {
		return nil, nil, fmt.Errorf("failed to load boundary key: %w", err)
	}
	_, newRoot, changed, err := d.lookupDelete(d.root, CombineTraces(d.root.Trace(), d.trace), &keySlice, d.keySz)
	if err != nil {
		return nil, nil, err
	}
	if !changed {
		return nil, nil, ErrNoSuchKeyInDict
	}
	d.setRoot(newRoot)
	return key, value, nil
}

func (d *Dictionary) LoadValueAndSet(key, value *Cell) (*Slice, bool, error) {
	return d.LoadValueAndSetWithMode(key, value, DictSetModeSet)
}

func (d *Dictionary) LoadValueAndSetWithMode(key, value *Cell, mode DictSetMode) (*Slice, bool, error) {
	if value == nil {
		return nil, false, fmt.Errorf("value is nil")
	}
	if d == nil {
		return nil, false, fmt.Errorf("dict is nil")
	}
	if key == nil || key.BitsSize() != d.keySz {
		return nil, false, fmt.Errorf("incorrect key size")
	}

	var keySlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return nil, false, fmt.Errorf("failed to load key: %w", err)
	}
	return d.loadValueAndSetBySliceKey(&keySlice, dictSetValue{cell: value}, mode)
}

func (d *Dictionary) LoadValueAndSetBuilder(key *Cell, value *Builder) (*Slice, bool, error) {
	return d.LoadValueAndSetBuilderWithMode(key, value, DictSetModeSet)
}

func (d *Dictionary) LoadValueAndSetBuilderWithMode(key *Cell, value *Builder, mode DictSetMode) (*Slice, bool, error) {
	if d == nil {
		return nil, false, fmt.Errorf("dict is nil")
	}
	if key == nil || key.BitsSize() != d.keySz {
		return nil, false, fmt.Errorf("incorrect key size")
	}
	if value == nil {
		return nil, false, fmt.Errorf("value builder is nil")
	}

	var keySlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return nil, false, fmt.Errorf("failed to load key: %w", err)
	}
	return d.loadValueAndSetBuilderBySliceKey(&keySlice, value, mode)
}

// LoadValueAndSetBuilderBySliceKeyWithMode replaces a value using a slice key
// without materializing a key cell and returns the previous value when present.
func (d *Dictionary) LoadValueAndSetBuilderBySliceKeyWithMode(key *Slice, value *Builder, mode DictSetMode) (*Slice, bool, error) {
	if d == nil {
		return nil, false, fmt.Errorf("dict is nil")
	}
	if value == nil {
		return nil, false, fmt.Errorf("value builder is nil")
	}
	keySlice, err := fixedDictKeySlice(key, d.keySz)
	if err != nil {
		return nil, false, err
	}
	return d.loadValueAndSetBuilderBySliceKey(&keySlice, value, mode)
}

// LoadValueAndSetBuilderByIntKeyWithMode is the integer-key variant of
// LoadValueAndSetBuilderBySliceKeyWithMode.
func (d *Dictionary) LoadValueAndSetBuilderByIntKeyWithMode(key *big.Int, value *Builder, mode DictSetMode) (*Slice, bool, error) {
	if d == nil {
		return nil, false, fmt.Errorf("dict is nil")
	}
	if value == nil {
		return nil, false, fmt.Errorf("value builder is nil")
	}
	var builder Builder
	initIntKeyBuilder(key, d.keySz, &builder)
	keyCell := Cell{data: builder.data[:builder.usedBytes()], bitsSz: uint16(builder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.loadValueAndSetBuilderBySliceKey(&keySlice, value, mode)
}

func (d *Dictionary) loadValueAndSetBuilderBySliceKey(keySlice *Slice, value *Builder, mode DictSetMode) (*Slice, bool, error) {
	return d.loadValueAndSetBySliceKey(keySlice, dictSetValue{builder: value}, mode)
}

func (d *Dictionary) loadValueAndSetBySliceKey(keySlice *Slice, value dictSetValue, mode DictSetMode) (*Slice, bool, error) {
	newRoot, oldValue, changed, err := d.set(d.root, CombineTraces(d.root.Trace(), d.trace), keySlice, d.keySz, value, mode)
	if err != nil {
		return nil, false, fmt.Errorf("failed to set value in dict, err: %w", err)
	}
	if changed {
		d.setRoot(newRoot)
	}
	return oldValue, changed, nil
}

func (d *Dictionary) LoadValueAndDelete(key *Cell) (*Slice, error) {
	if d == nil {
		return nil, ErrNoSuchKeyInDict
	}
	if key == nil || key.BitsSize() != d.keySz {
		return nil, fmt.Errorf("incorrect key size")
	}

	var keySlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return nil, fmt.Errorf("failed to load key: %w", err)
	}
	return d.loadValueAndDeleteBySliceKey(&keySlice)
}

// LoadValueAndDeleteBySliceKey removes and returns a value using the first
// key-size remaining bits of key without materializing a key cell.
func (d *Dictionary) LoadValueAndDeleteBySliceKey(key *Slice) (*Slice, error) {
	if d == nil {
		return nil, ErrNoSuchKeyInDict
	}
	keySlice, err := fixedDictKeySlice(key, d.keySz)
	if err != nil {
		return nil, err
	}
	return d.loadValueAndDeleteBySliceKey(&keySlice)
}

// LoadValueAndDeleteBySliceKeyInto removes a slice-backed key and writes the
// removed value into caller-owned storage without materializing a key cell.
func (d *Dictionary) LoadValueAndDeleteBySliceKeyInto(key, value *Slice) error {
	if d == nil {
		return ErrNoSuchKeyInDict
	}
	keySlice, err := fixedDictKeySlice(key, d.keySz)
	if err != nil {
		return err
	}
	return d.loadValueAndDeleteBySliceKeyInto(&keySlice, value)
}

// LoadValueAndDeleteByBytesKeyInto is the byte-backed form of
// LoadValueAndDeleteBySliceKeyInto.
func (d *Dictionary) LoadValueAndDeleteByBytesKeyInto(key []byte, value *Slice) error {
	if d == nil {
		return ErrNoSuchKeyInDict
	}
	var keyCell Cell
	var keySlice Slice
	if err := initFixedDictBytesKeySlice(key, d.keySz, &keyCell, &keySlice); err != nil {
		return err
	}
	return d.loadValueAndDeleteBySliceKeyInto(&keySlice, value)
}

// LoadValueAndDeleteByUintKeyInto removes a zero-extended unsigned key without
// a big.Int or materialized key cell.
func (d *Dictionary) LoadValueAndDeleteByUintKeyInto(key uint64, value *Slice) error {
	if d == nil {
		return ErrNoSuchKeyInDict
	}
	var keyBuilder Builder
	if err := initUintKeyBuilder(key, d.keySz, &keyBuilder); err != nil {
		return err
	}
	keyCell := Cell{data: keyBuilder.data[:keyBuilder.usedBytes()], bitsSz: uint16(keyBuilder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.loadValueAndDeleteBySliceKeyInto(&keySlice, value)
}

// LoadValueAndDeleteByIntKey is the integer-key variant of
// LoadValueAndDeleteBySliceKey.
func (d *Dictionary) LoadValueAndDeleteByIntKey(key *big.Int) (*Slice, error) {
	if d == nil {
		return nil, ErrNoSuchKeyInDict
	}
	var builder Builder
	initIntKeyBuilder(key, d.keySz, &builder)
	keyCell := Cell{data: builder.data[:builder.usedBytes()], bitsSz: uint16(builder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.loadValueAndDeleteBySliceKey(&keySlice)
}

func (d *Dictionary) loadValueAndDeleteBySliceKey(keySlice *Slice) (*Slice, error) {

	removed, newRoot, changed, err := d.lookupDelete(d.root, CombineTraces(d.root.Trace(), d.trace), keySlice, d.keySz)
	if err != nil {
		return nil, err
	}
	if !changed || removed == nil || sameDictRoot(d.root, newRoot) {
		return nil, ErrNoSuchKeyInDict
	}

	d.setRoot(newRoot)
	return removed, nil
}

func (d *Dictionary) loadValueAndDeleteBySliceKeyInto(keySlice, value *Slice) error {
	removed, err := d.loadValueAndDeleteBySliceKey(keySlice)
	if err != nil {
		return err
	}
	*value = *removed
	return nil
}

func sameDictRoot(a, b *Cell) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.HashKey() == b.HashKey()
}

// Deprecated: use LoadValue
func (d *Dictionary) Get(key *Cell) *Cell {
	slc, err := d.LoadValue(key)
	if err != nil {
		return nil
	}

	c, err := slc.ToCell()
	if err != nil {
		return nil
	}

	return c
}

func (d *Dictionary) IsEmpty() bool {
	return d == nil || d.root == nil || (d.root.BitsSize() == 0 && d.root.RefsNum() == 0)
}

// LoadAll collects the dictionary entries using DefaultDictWalkBudget.
//
// Deprecated: use [Dictionary.ForEachRaw] or [Dictionary.ForEachRawWithBudget]
// to visit entries without allocating a key cell and two slices per entry.
func (d *Dictionary) LoadAll(skipPruned ...bool) ([]DictKV, error) {
	budget := DefaultDictWalkBudget
	return d.LoadAllWithBudget(&budget, skipPruned...)
}

// LoadAllWithBudget collects every entry, charging even skipped pruned branches.
// It returns no entries when the supplied budget is exhausted before completion.
//
// Deprecated: use [Dictionary.ForEachRawWithBudget] for incremental traversal.
func (d *Dictionary) LoadAllWithBudget(budget *DictWalkBudget, skipPruned ...bool) ([]DictKV, error) {
	if d == nil || d.root == nil {
		return []DictKV{}, nil
	}
	if err := validateDictKeySize(d.keySz); err != nil {
		return nil, err
	}

	var out []DictKV
	root := d.tracedRoot()
	if n := dictRangeCapacity(root, d.keySz, budget); n != 0 {
		out = make([]DictKV, 0, n)
	}
	w := borrowedDictWalk{width: d.keySz, lenient: true, budget: budget}
	w.slow = func(c *Cell, remaining uint, prefix *Builder) error {
		return walkDictEntries(remaining, c, prefix, len(skipPruned) > 0 && skipPruned[0], budget, func(key *Builder, value Slice) error {
			out = append(out, DictKV{Key: key.ToSlice(), Value: &value})
			return nil
		})
	}
	w.emit = func(key []byte, v Slice) error {
		out = append(out, DictKV{Key: ownedDictKeySlice(key, d.keySz), Value: &v})
		return nil
	}
	if err := w.collect(root); err != nil {
		return nil, err
	}
	return out, nil
}

// ForEachRaw visits entries in unsigned key order using [DefaultDictWalkBudget].
// Keys are read-only packed bits. Only the first GetKeySize bits are significant.
// Copy the key before the callback returns to retain it. Each value is an
// independent slice cursor. Returning an error stops the walk.
func (d *Dictionary) ForEachRaw(fn func(key []byte, value Slice) error) error {
	budget := DefaultDictWalkBudget
	return d.ForEachRawWithBudget(&budget, false, fn)
}

// ForEachRawWithBudget is [Dictionary.ForEachRaw] with a shared visit budget.
// It accepts augmented fork payloads. With skipPruned, pruned branches cost
// one visit each but yield no entries. An error can follow earlier callbacks.
func (d *Dictionary) ForEachRawWithBudget(budget *DictWalkBudget, skipPruned bool, fn func(key []byte, value Slice) error) error {
	if d == nil {
		return nil
	}
	if err := validateDictKeySize(d.keySz); err != nil {
		return err
	}
	if d.root == nil {
		return nil
	}

	w := borrowedDictWalk{width: d.keySz, lenient: true, budget: budget}
	w.slow = func(c *Cell, remaining uint, prefix *Builder) error {
		return walkDictEntries(remaining, c, prefix, skipPruned, budget, func(key *Builder, value Slice) error {
			raw := key.dataSlice()
			return fn(raw[:len(raw):len(raw)], value)
		})
	}
	w.emit = fn
	return w.collect(d.tracedRoot())
}

func walkDictEntries(leftKeySz uint, c *Cell, keyPrefix *Builder, skipPruned bool, budget *DictWalkBudget, visit func(*Builder, Slice) error) error {
	if err := budget.Visit(); err != nil {
		return err
	}

	if length, end, ok := dictValueOffset(c, leftKeySz); ok && (length == leftKeySz || c.refsCount() >= 2) {
		// Header and payload bounds were checked by dictValueOffset.
		// A repeated label stores one bit, all others end in the key bits.
		if length != 0 {
			var err error
			if c.data[0]>>6 == 3 {
				err = keyPrefix.StoreSameBit(c.data[0]&0x20 != 0, length)
			} else {
				err = keyPrefix.storeBitRange(c.data, end-length, length)
			}
			if err != nil {
				return err
			}
		}
		if length == leftKeySz {
			return visit(keyPrefix, Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())})
		}
		saved := keyPrefix.bitsSz
		for i := 0; i < 2; i++ {
			keyPrefix.MustStoreBoolBit(i != 0)
			if err := walkDictEntries(leftKeySz-length-1, c.refs[i], keyPrefix, skipPruned, budget, visit); err != nil {
				return err
			}
			keyPrefix.truncateBits(saved)
		}
		return nil
	}

	return walkDictEntriesGeneric(leftKeySz, c, keyPrefix, skipPruned, budget, visit)
}

// The caller already charged this node. Keep special resolution, traces and
// partial callbacks on malformed forks in the original order.
func walkDictEntriesGeneric(leftKeySz uint, c *Cell, keyPrefix *Builder, skipPruned bool, budget *DictWalkBudget, visit func(*Builder, Slice) error) error {
	if c.IsSpecial() && (!c.IsLazy() || skipPruned) {
		if skipPruned && c.GetType() == PrunedCellType {
			// ignore pruned keys
			return nil
		}
		if c.Trace().dictSpecialResolver() == nil {
			return fmt.Errorf("%w, cannot load some values", &DictSpecialCellError{Kind: "dict", Cell: c})
		}
	}

	// the walk reuses a value slice, only leaf values escape
	var loader Slice
	if err := c.BeginParseInto(&loader); err != nil {
		return err
	}
	if loader.cell.IsSpecial() {
		if skipPruned && loader.cell.GetType() == PrunedCellType {
			return nil
		}
		resolved, err := resolveDictNodeCell(loader.cell, loader.Trace(), nil, "dict")
		if err != nil {
			return err
		}
		trace := CombineTraces(resolved.Trace(), loader.Trace())
		if err = resolved.BeginParseIntoWithTrace(&loader, nil); err != nil {
			return err
		}
		loader.SetTrace(trace)
	}

	sz, _, err := loadLabel(leftKeySz, &loader, keyPrefix)
	if err != nil {
		return err
	}
	if sz == leftKeySz {
		return visit(keyPrefix, loader)
	}

	// A HashmapAug fork may carry extra payload after its label. Only the
	// first two refs are children. Share one key builder across both paths.
	saved := keyPrefix.BitsUsed()
	for bit := uint64(0); bit < 2; bit++ {
		child, err := loadDictMapRef(&loader, skipPruned)
		if err != nil {
			return err
		}

		keyPrefix.MustStoreUInt(bit, 1)
		err = walkDictEntries(leftKeySz-sz-1, child, keyPrefix, skipPruned, budget, visit)
		if err != nil {
			return err
		}
		keyPrefix.truncateBits(saved)
	}
	return nil
}

func loadDictMapRef(loader *Slice, skipPruned bool) (*Cell, error) {
	if skipPruned {
		return loader.loadRefCell(true)
	}
	return loader.LoadRefCell()
}

func (d *Dictionary) findKeyInto(lookupKey *Cell, value *Slice) error {
	var lKey Slice
	if err := lookupKey.BeginParseInto(&lKey); err != nil {
		return fmt.Errorf("failed to load lookup key: %w", err)
	}
	return d.findKeySliceInto(&lKey, value, dictWalk{})
}

func (d *Dictionary) findKeySliceInto(lKey *Slice, value *Slice, walk dictWalk) error {
	branch := d.root
	if branch == nil {
		return ErrNoSuchKeyInDict
	}

	rootTrace := branch.Trace()
	if d.trace != nil || rootTrace != nil {
		return findKeyGenericInto(branch, CombineTraces(rootTrace, d.trace), lKey, value, walk)
	}
	if lKey.BitsLeft() > dictWordLookupMaxKeyBits {
		return findWideDictKey(branch, lKey, value, walk)
	}
	keyBits := lKey.BitsLeft()
	key, err := lKey.PreloadUInt(keyBits)
	if err != nil {
		return err
	}
	return findKeyWordInto(branch, nil, key, keyBits, value, walk)
}

// probeWideForks handles up to 56 key bits. A label outside the small
// aligned fast path is handled by the ordinary parser at the same node.
// A nil result indicates a conclusive mismatch. Short forks can consume
// at most four bits, so stopping after offset 52 leaves room at any shift.
func probeWideForks(c *Cell, word uint64, lenient bool) (*Cell, uint) {
	var pos uint
	for pos <= 52 && c.meta == nil && c.bitsSz >= 2 {
		if c.flags&(cellFlagLazy|cellFlagSpecial|cellFlagRefsNumMask) != 2<<cellFlagRefsNumShift {
			break
		}
		b := c.data[0]
		// Fetch the empty-label child while checking the header.
		child := c.refs[word>>63]
		if b < 0x40 {
			if !lenient && c.bitsSz != 2 {
				break
			}
		} else if b < 0x78 {
			n := uint(1)
			if b >= 0x60 {
				n = 2
				if b >= 0x70 {
					n = 3
				}
			}
			end := uint16(2 + 2*n)
			if c.bitsSz < end || !lenient && c.bitsSz != end {
				break
			}
			if (uint64(b)<<((58+n)&63)^word)>>((-n)&63) != 0 {
				return nil, 0
			}
			word <<= n
			pos += n
			child = c.refs[word>>63]
		} else {
			break
		}
		c = child
		pos++
		word <<= 1
	}
	return c, pos
}

// Empty forks dominate the top of an address trie. Keep the current
// key word in a register across those forks. A non-empty label can be
// longer than the window, so compare it directly with the original key.
func findWideDictKey(c *Cell, key, value *Slice, walk dictWalk) error {
	pos, stop := uint(key.bitStart), uint(key.bitEnd)
	data := key.cell.data
	for {
		if stop-pos >= 64 {
			word := binary.BigEndian.Uint64(data[pos/8:]) << (pos & 7)
			next, n := probeWideForks(c, word, walk.lenient)
			if next == nil {
				return ErrNoSuchKeyInDict
			}
			c = next
			pos += n
			if n > 52 {
				continue
			}
		} else if pos < stop {
			word := dictDataWord(data, pos)
			for pos < stop && c.meta == nil && c.flags&(cellFlagLazy|cellFlagSpecial) == 0 && isEmptyLabelDictFork(c, walk.lenient) {
				c = c.refs[word>>63]
				pos++
				word <<= 1
			}
		}
		remaining := stop - pos
		// Long suffixes in wide tries are usually the whole remaining key.
		if remaining >= 64 && remaining <= maxDictKeyBits && c.meta == nil && c.flags&(cellFlagLazy|cellFlagSpecial) == 0 {
			header := uint(bits.Len(remaining)) + 2
			end := header + remaining
			shift := (16 - header) & 15
			if end <= uint(c.bitsSz) && (binary.BigEndian.Uint16(c.data)^0x8000)>>shift == uint16(remaining) {
				match := false
				// A 256- or 352-bit key often has just a short shared
				// prefix. Compare four or six 56-bit windows, then one
				// overlapping window ending at the last bit of the label.
				if remaining > 4*56 && remaining <= 5*56 || remaining > 6*56 && remaining <= 7*56 {
					x := c.data[1:]
					y := data[pos/8:]
					_ = x[28]
					_ = y[28]
					l, r := header&7, pos&7
					k := int(l) - int(r)
					mask := uint64(0xffffffffffffff00) >> r
					if dictWindowDiff(x, y, k, mask) != 0 {
						return ErrNoSuchKeyInDict
					}
					if dictWindowDiff(x[7:], y[7:], k, mask) != 0 {
						return ErrNoSuchKeyInDict
					}
					if dictWindowDiff(x[14:], y[14:], k, mask) != 0 {
						return ErrNoSuchKeyInDict
					}
					if dictWindowDiff(x[21:], y[21:], k, mask) != 0 {
						return ErrNoSuchKeyInDict
					}
					if remaining > 5*56 {
						_ = x[42]
						_ = y[42]
						if dictWindowDiff(x[28:], y[28:], k, mask) != 0 {
							return ErrNoSuchKeyInDict
						}
						if dictWindowDiff(x[35:], y[35:], k, mask) != 0 {
							return ErrNoSuchKeyInDict
						}
					}
					last := binary.BigEndian.Uint64(c.data[(end-57)/8:]) >> ((-end) & 7)
					target := binary.BigEndian.Uint64(data[(stop-57)/8:]) >> ((-stop) & 7)
					match = (target^last)<<8 == 0
				} else {
					match = wideBitsMatch(c.data, data, header, pos, remaining)
				}
				if !match {
					return ErrNoSuchKeyInDict
				}
				*value = Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}
				return nil
			}
		}
		n, end, ok := plainDictEdge(c, remaining, walk.lenient)
		if !ok {
			key.bitStart = uint16(pos)
			return findKeyGenericInto(c, c.Trace(), key, value, walk)
		}
		if n != 0 {
			label := Slice{cell: c}
			if c.data[0]>>6 == 3 {
				label.cell = dictSameZerosCell
				if c.data[0]&0x20 != 0 {
					label.cell = dictSameOnesCell
				}
			} else {
				label.bitStart = uint16(end - n)
			}
			if !label.bitsEqualAt(key, 0, pos-uint(key.bitStart), n) {
				return ErrNoSuchKeyInDict
			}
		}
		if n == remaining {
			*value = Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}
			return nil
		}
		pos += n
		c = c.refs[(data[pos>>3]>>(7-pos%8))&1]
		pos++
	}
}

// dictWordLookupMaxKeyBits is the widest key that always fits in one word.
const dictWordLookupMaxKeyBits = 64

// findKeyWordInto takes a right-aligned unsigned key, zero extended to
// remaining bits. Only ordinary resident nodes without traces are decoded
// here. The generic decoder handles other nodes at the current position.
// Check fork shape even on a mismatch, as the generic decoder does.
func findKeyWordInto(branch *Cell, trace *Trace, key uint64, remaining uint, value *Slice, walk dictWalk) error {
	if branch == nil {
		return ErrNoSuchKeyInDict
	}
	// A zero hml_same can cover the entire high part of a numeric
	// key, including counters stored in a trie shorter than 64 bits.
	// XOR clears the 110 tag of a zero run. A different tag leaves a
	// bit above the length field, so the decoded count exceeds the
	// remaining width and the unsigned difference fails the <= 64 test.
	if trace == nil && branch.meta == nil && branch.flags&(cellFlagLazy|cellFlagSpecial) == 0 && len(branch.data) >= 2 {
		head := binary.BigEndian.Uint16(branch.data)
		width := uint(bits.Len(remaining))
		end := width + 3
		rem := remaining - (uint(head^0xc000) >> ((13 - width) & 15))
		if rem <= 64 && end <= uint(branch.bitsSz) && (rem == 0 || validDictFork(branch, end, walk.lenient)) {
			if uint(bits.Len64(key)) > rem {
				return ErrNoSuchKeyInDict
			}
			if rem == 0 {
				*value = Slice{cell: branch, bitStart: uint16(end), bitEnd: branch.bitsSz, refEnd: uint8(branch.refsCount())}
				return nil
			}
			remaining = rem - 1
			branch = branch.refs[(key>>(remaining&63))&1]
		}
	}
	if remaining > dictWordLookupMaxKeyBits {
		return findWideUintSlow(branch, trace, key, remaining, value, walk)
	}
	key <<= (-remaining) & 63
	if trace != nil {
		return findKeyWordSuffixInto(branch, CombineTraces(branch.Trace(), trace), key, remaining, value, walk)
	}

	// Runs of empty binary forks need only the next key bit.
	for remaining != 0 {
		child := branch.refs[key>>63]
		if branch.flags != 2<<cellFlagRefsNumShift || branch.meta != nil || branch.bitsSz < 2 || branch.data[0] >= 0x40 || !walk.lenient && branch.bitsSz != 2 {
			break
		}
		branch = child
		key <<= 1
		remaining--
	}
	for branch.meta == nil && branch.flags&(cellFlagLazy|cellFlagSpecial) == 0 && branch.bitsSz >= 2 {
		p := branch.data
		b := p[0]
		size := uint(branch.bitsSz)
		if b < 0x40 {
			if remaining == 0 {
				*value = Slice{cell: branch, bitStart: 2, bitEnd: branch.bitsSz, refEnd: uint8(branch.refsCount())}
				return nil
			}
			if !validDictFork(branch, 2, walk.lenient) {
				break
			}
			branch = branch.refs[key>>63]
			key <<= 1
			remaining--
			continue
		}
		var n, end uint
		var label uint64
		if b >= 0xc0 {
			x := uint16(b) << 8
			if len(p) >= 2 {
				x = binary.BigEndian.Uint16(p)
			}
			width := uint(bits.Len(remaining))
			n = uint(x&0x1fff) >> ((13 - width) & 15)
			end = width + 3
			label = -uint64(b >> 5 & 1)
		} else if b < 0x78 {
			n = 1
			if b >= 0x60 {
				n = 2
				if b >= 0x70 {
					n = 3
				}
			}
			end = 2 + 2*n
			label = uint64(b) << ((58 + n) & 63)
		} else if b >= 0x80 && len(p) >= 2 {
			n, end = longDictEdge(p, remaining)
			if end > size {
				break
			}
			if len(p) >= 8 && end <= 64 {
				label = binary.BigEndian.Uint64(p) << ((end - n) & 63)
			} else {
				label = dictDataWord(p, end-n)
			}
		} else {
			var ok bool
			n, end, ok = dictLabelBounds(p, size, remaining)
			if !ok {
				break
			}
			label = dictDataWord(p, end-n)
		}
		if n > remaining || end > size || n != remaining && !validDictFork(branch, end, walk.lenient) {
			break
		}
		if n != 0 && (label^key)>>((-n)&63) != 0 {
			return ErrNoSuchKeyInDict
		}
		if n == remaining {
			*value = Slice{cell: branch, bitStart: uint16(end), bitEnd: branch.bitsSz, refEnd: uint8(branch.refsCount())}
			return nil
		}
		key <<= n
		branch = branch.refs[key>>63]
		key <<= 1
		remaining -= n + 1
	}
	return findKeyWordSuffixInto(branch, branch.Trace(), key, remaining, value, walk)
}

// The word walk keeps the remaining bits left-aligned. Only a node that needs
// the generic decoder or trace needs a slice over those bits.
func findKeyWordSuffixInto(branch *Cell, trace *Trace, key uint64, remaining uint, value *Slice, walk dictWalk) error {
	var data [8]byte
	binary.BigEndian.PutUint64(data[:], key)
	raw := Cell{data: data[:], bitsSz: uint16(remaining)}
	suffix := Slice{cell: &raw, bitEnd: raw.bitsSz}
	return findKeyGenericInto(branch, trace, &suffix, value, walk)
}

func isEmptyLabelDictFork(c *Cell, lenient bool) bool {
	if c.bitsSz < 2 || c.data[0]>>6 != 0 {
		return false
	}
	refs := c.refsCount()
	return (c.bitsSz == 2 && refs == 2) || (lenient && refs >= 2)
}

// findKeyGenericInto is the single-key walk over every node kind: traced and
// special cells, lazy placeholders and malformed nodes.
func findKeyGenericInto(branch *Cell, branchTrace *Trace, lKey, value *Slice, walk dictWalk) error {
	// The descent and result both use caller-owned Slice values.
	var branchSlice Slice
	for {
		// Wide keys also cross runs of empty labels. A resident, untraced fork
		// needs only the next key bit; virtual parents must project child refs.
		if branchTrace == nil && lKey.bitStart < lKey.bitEnd &&
			branch.flags&(cellFlagSpecial|cellFlagLazy) == 0 &&
			(branch.meta == nil || branch.meta.viewLevel == 0) &&
			isEmptyLabelDictFork(branch, walk.lenient) {
			pos := uint(lKey.bitStart)
			idx := (lKey.cell.data[pos/8] >> (7 - pos%8)) & 1
			lKey.bitStart++
			branch = branch.refs[idx]
			branchTrace = branch.Trace()
			continue
		}

		if err := branch.BeginParseIntoWithTrace(&branchSlice, branchTrace); err != nil {
			return err
		}
		if branchSlice.cell.IsSpecial() {
			resolved, err := resolveDictNodeCell(branchSlice.cell, branchTrace, walk.resolver, "dict")
			if err != nil {
				return err
			}
			// the resolver already charged the resolved cell: parse it
			// charge-free, children stay metered through the walk trace
			branchTrace = CombineTraces(resolved.Trace(), branchTrace)
			if err = resolved.BeginParseIntoWithTrace(&branchSlice, nil); err != nil {
				return err
			}
			branchSlice.SetTrace(branchTrace)
		}
		remaining := lKey.BitsLeft()
		var label Slice
		sz, err := loadLabelView(&label, remaining, &branchSlice)
		if err != nil {
			return err
		}
		// A malformed fork must be rejected even when its label misses the key.
		if sz < remaining {
			refs := branchSlice.refEnd - branchSlice.refStart
			if (branchSlice.bitStart != branchSlice.bitEnd || refs != 2) && (!walk.lenient || refs < 2) {
				return ErrInvalidDictForkNode
			}
		}
		if sz != 0 && !dictLabelMatchesKey(&label, lKey, sz) {
			return ErrNoSuchKeyInDict
		}

		if remaining == sz {
			*value = branchSlice
			return nil
		}

		lKey.bitStart += uint16(sz)
		idx, err := lKey.LoadUInt(1)
		if err != nil {
			return err
		}
		next, nextTrace, err := branchSlice.refAndTraceAt(int(idx))
		if err != nil {
			return err
		}
		branch = next
		branchTrace = nextTrace
	}
}

func (d *Dictionary) AsCell() *Cell {
	return d.tracedRoot()
}

func (d *Dictionary) ToCell() (*Cell, error) {
	if d == nil {
		return nil, nil
	}
	return d.tracedRoot(), nil
}

func (d *Dictionary) String() string {
	if d == nil || d.root == nil {
		return "{}"
	}

	w := dumpWriter{limit: defaultDumpLimit}
	budget := DefaultDictWalkBudget
	err := d.ForEachRawWithBudget(&budget, true, func(key []byte, value Slice) error {
		if w.builder.Len() == 0 {
			w.builder.WriteByte('{')
		}
		fmt.Fprintf(&w.builder, "\n\tKey %d[", d.keySz)
		writeDumpHex(&w, key, d.keySz)
		fmt.Fprintf(&w.builder, "]: Value %d bits, %d refs", value.BitsLeft(), value.RefsNum())
		return nil
	})
	if err != nil {
		return "{Corrupted Dict}"
	}
	if w.builder.Len() == 0 {
		return "{}"
	}

	w.builder.WriteString("\n}")
	return w.builder.String()
}
