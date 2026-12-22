package cell

// A tiny mutation batch creates too few nodes to amortize the two slabs.
const dictBulkMutationArenaMinItems = 8

// dictBuildArena carves the nodes of a bulk dictionary build out of two
// contiguous slabs — one for the cells, one for their data — instead of
// letting every node take its own size-classed allocation.
//
// A dictionary over n entries has n leaves and n-1 forks, so a build of a
// large account storage stat finalizes thousands of cells whose whole purpose
// is to be handed on as one tree. Allocating them together costs the collector
// two objects instead of a few thousand, and keeps the tree contiguous for the
// hashing pass that immediately walks it.
//
// The tree outlives the build, so the slabs are never recycled: a node that is
// still referenced pins the whole slab. That is the right trade here because a
// dictionary is retained or dropped whole, but it is why the arena is confined
// to the bulk build and is not a general allocator.
type dictBuildArena struct {
	cells []Cell
	data  []byte
}

// newDictBuildArena sizes the slabs for nodes cells holding dataBytes of cell
// data in total. Both bounds are estimates: running past either falls back to
// ordinary allocation, so a wrong estimate costs speed and never correctness.
func newDictBuildArena(nodes, dataBytes int) *dictBuildArena {
	if nodes <= 0 {
		return nil
	}
	return &dictBuildArena{
		cells: make([]Cell, 0, nodes),
		data:  make([]byte, 0, dataBytes),
	}
}

// take returns a zeroed cell and a data window of size bytes, or nil when
// either slab is exhausted.
func (a *dictBuildArena) take(size int) (*Cell, []byte) {
	if a == nil || len(a.cells) == cap(a.cells) || len(a.data)+size > cap(a.data) {
		return nil, nil
	}

	a.cells = a.cells[:len(a.cells)+1]
	cell := &a.cells[len(a.cells)-1]

	start := len(a.data)
	a.data = a.data[:start+size]
	return cell, a.data[start : start+size : start+size]
}

// carveShareInto splits off a window holding the keys/totalKeys share of this
// arena's remaining capacity into dst and advances past it, so the window and
// the remainder never overlap: a parallel branch can fill its window while the
// parent keeps carving from what is left, without a new slab allocation for
// either. Splitting what remains rather than a per-key estimate keeps the two
// sides of every split proportionally funded however deep the splits nest. An
// empty remainder reports false and leaves both arenas untouched — the branch
// then simply allocates its nodes the ordinary way.
func (a *dictBuildArena) carveShareInto(dst *dictBuildArena, keys, totalKeys int) bool {
	if a == nil || keys <= 0 || totalKeys <= 0 {
		return false
	}
	nodes := (cap(a.cells) - len(a.cells)) * keys / totalKeys
	dataBytes := (cap(a.data) - len(a.data)) * keys / totalKeys
	if nodes <= 0 {
		return false
	}

	cellStart := len(a.cells)
	a.cells = a.cells[:cellStart+nodes]
	dataStart := len(a.data)
	a.data = a.data[:dataStart+dataBytes]
	*dst = dictBuildArena{
		cells: a.cells[cellStart : cellStart : cellStart+nodes],
		data:  a.data[dataStart : dataStart : dataStart+dataBytes],
	}
	return true
}

// dictBulkArenaDataBytes estimates the cell data a bulk build over items will
// produce. Every key contributes its bits to the labels along its own path
// exactly once, so the key material is bounded by len(items)*keySz; the rest
// is the values and a generous allowance for per-node label encoding.
func dictBulkArenaDataBytes(items []DictBulkKV, keySz uint) int {
	bits := uint64(len(items)) * uint64(keySz)
	for i := range items {
		if items[i].Value != nil {
			bits += uint64(items[i].Value.BitsUsed())
		}
	}
	// two nodes per entry, each allowed a full long-form label header
	bits += uint64(2*len(items)) * 16
	return int(bits/8) + 128
}

// storeDictNodeArena is storeDictNodeTraced writing its node into the arena.
// With no arena, or once the arena is spent, it falls back to the ordinary
// allocating path.
func storeDictNodeArena(arena *dictBuildArena, label *Slice, payload *Builder, keyLen uint, trace *Trace) (*Cell, error) {
	b := BeginCell().SetTrace(trace)
	if err := storeDictLabel(b, label, keyLen); err != nil {
		return nil, err
	}
	if err := b.StoreBuilderUncheckedDepth(payload); err != nil {
		return nil, err
	}

	return finishDictNode(arena, b)
}

func finishDictNode(arena *dictBuildArena, b *Builder) (*Cell, error) {
	cell, buf := arena.take(b.usedBytes())
	if cell == nil {
		return b.EndCellSpecial(false)
	}
	// Same order as EndCellSpecial: a trace that refuses the creation must
	// refuse it before the cell exists.
	if err := b.trace.NotifyCreate(); err != nil {
		return nil, err
	}
	if err := finalizeCellInto(cell, buf, b, false); err != nil {
		return nil, err
	}
	return cell, nil
}

// Like EndCell, this variant panics if the trace or finalization fails.
func endNodeCellArena(b *Builder, arena *dictBuildArena) *Cell {
	cell, err := finishDictNode(arena, b)
	if err != nil {
		panic(err)
	}
	return cell
}

func (d *Dictionary) storeLeafArena(arena *dictBuildArena, keyPfx *Slice, value *Builder, keyOffset uint) (*Cell, error) {
	if value == nil {
		return nil, nil
	}
	return storeDictNodeArena(arena, keyPfx, value, keyOffset, d.trace)
}

// storeEmptyFork is the ordinary untraced 00 fork. Its two zero bits
// already reside in the freshly allocated payload.
func storeEmptyFork(left, right *Cell) (*Cell, error) {
	c := newCellWithData(1)
	c.bitsSz = 2
	c.refs[0], c.refs[1] = left, right
	c.setRefsCount(2)

	if err := c.refreshLevelMaskForRefs(); err != nil {
		return nil, err
	}
	if err := c.calculateHashes(); err != nil {
		return nil, err
	}

	return c, nil
}

func (d *Dictionary) storeForkArena(arena *dictBuildArena, label *Slice, left, right *Cell, keyOffset uint) (*Cell, error) {
	if left == nil || right == nil {
		return nil, ErrRefCannotBeNil
	}
	if arena == nil && d.trace == nil && label.BitsLeft() == 0 {
		return storeEmptyFork(left, right)
	}
	var b Builder
	b.trace = d.trace
	b.refs[0], b.refs[1], b.refsNum = left, right, 2
	if err := storeDictLabel(&b, label, keyOffset); err != nil {
		return nil, err
	}
	return finishDictNode(arena, &b)
}
