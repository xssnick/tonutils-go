package cell

import (
	"encoding/binary"
	"errors"
	"math/bits"
)

// StorageStat describes the cells reachable from one or more roots.
// InternalRefs counts every traversed edge, including roots. Cells and Bits
// count unique cells by hash. ExternalRefs is used for usage-tree proof
// boundaries.
type StorageStat struct {
	Cells        uint64
	Bits         uint64
	InternalRefs uint64
	ExternalRefs uint64
}

// Each slot points to an immutable top hash already owned by a cell.
// Identity settles repeated edges. Distinct cells still compare all 32 bytes.
// The table uses the same keyed position as TableFingerprint.
type storageSeenSet struct {
	slots []*Hash
	used  int
	sized bool
}

const storageSeenMaxPresizedCells = 1 << 20

// Keep the load at or below 5/8. Capacities are powers of two.
// Divide first so even a large table does not overflow a 32-bit int.
func storageSeenLimit(n int) int { return n / 8 * 5 }

func (s *storageSeenSet) presize(expected int) {
	if expected <= 0 {
		return
	}
	// A 16-slot table holds ten entries. Each added
	// address bit doubles the number of entries it can hold.
	n := 16 << bits.Len(uint(min(expected, storageSeenMaxPresizedCells)-1)/10)
	s.slots = make([]*Hash, n)
	s.sized = true
}

func (s *storageSeenSet) grow(tag uint64) int {
	old := s.slots

	// Begin with a small table for a single transaction. With no
	// estimate, grow faster at the smallest sizes and skip two
	// allocations at 4096 slots to avoid rehashing a large block.
	// Double for missed hints and larger tables.
	n := max(len(old)*2, 16)
	if !s.sized {
		switch len(old) {
		case 16, 64:
			n = len(old) * 4
		case 4096:
			n = len(old) * 8
		}
	}
	slots := make([]*Hash, n)
	mask := n - 1
	s.slots = slots
	for _, hash := range old {
		if hash != nil {
			pos := int(tableHash(binary.LittleEndian.Uint64(hash[:8]))) & mask
			for slots[pos] != nil {
				pos = (pos + 1) & mask
			}
			slots[pos] = hash
		}
	}
	pos := int(tag) & mask
	for slots[pos] != nil {
		pos = (pos + 1) & mask
	}
	return pos
}

// ErrCellStorageStatProofBoundary is returned by CellStorageStat when its walk
// loads a pruned branch of a virtualized Merkle proof: a cell that stands in
// for content the proof left out and has no size of its own to count. A pruned
// branch that is not virtualized is content, and is counted.
var ErrCellStorageStatProofBoundary = errors.New("storage stat walk reached a pruned branch of a virtualized proof")

// CellStorageStat incrementally counts ordinary cell storage and the part of a
// Merkle proof that lies outside a ReadSet. Cells shared by multiple
// roots are counted once while references to them are counted for every edge.
// A CellStorageStat is mutable and must have a single writer.
type CellStorageStat struct {
	seen      storageSeenSet
	proofSeen storageSeenSet
	stat      StorageStat
	proofStat StorageStat
}

func NewCellStorageStat() *CellStorageStat {
	return &CellStorageStat{}
}

// NewCellStorageStatSized allocates both dedup sets for the populations the
// caller expects: expectedCells distinct ordinary cells and expectedProofCells
// distinct cells outside the read set. The two differ by an order of magnitude
// on the same walk, which is why they are estimated separately and why sizing
// one for the other was measured to cost more than it saved.
//
// The counts to hand back are CellCounts() of the previous walk of the same
// shape. Capacity only: nothing is carried across instances, and a wrong
// estimate costs only the growth it failed to avoid.
func NewCellStorageStatSized(expectedCells, expectedProofCells int) *CellStorageStat {
	s := &CellStorageStat{}
	s.seen.presize(expectedCells)
	s.proofSeen.presize(expectedProofCells)
	return s
}

// CellCounts returns how many distinct cells each dedup set ended up holding —
// the ordinary walk and the proof walk. It is what NewCellStorageStatSized wants
// for the next walk of the same shape.
func (s *CellStorageStat) CellCounts() (cells, proofCells uint64) {
	return s.stat.Cells, s.proofStat.Cells
}

func (s *CellStorageStat) TotalStat() StorageStat {
	return StorageStat{
		Cells:        s.stat.Cells + s.proofStat.Cells,
		Bits:         s.stat.Bits + s.proofStat.Bits,
		InternalRefs: s.stat.InternalRefs + s.proofStat.InternalRefs,
		ExternalRefs: s.stat.ExternalRefs + s.proofStat.ExternalRefs,
	}
}

func (s *CellStorageStat) AddCell(root *Cell) error {
	// An absent root (e.g. an empty dictionary) contributes no storage.
	if root == nil {
		return nil
	}
	return s.seen.walk(root, &s.stat, nil)
}

func (s *CellStorageStat) AddProof(root *Cell, read *ReadSet) error {
	// An empty dictionary has no root cell and contributes no proof storage.
	if root == nil {
		return nil
	}
	return s.proofSeen.walk(root, &s.proofStat, read)
}

// walk checks the memo before consulting the read frontier. Once
// this proof carries the body, subsequent edges to it are internal.
//
// The dedup memo is consulted BEFORE the read set, and that order is the
// whole correctness of this walk. Prunable answers "was this content
// parsed through the recording trace", which is not the same question as
// "does the source tree hold this subtree": a cell the transition rebuilt
// and then read back is recorded even though the predecessor never held
// it (see readset_source_graph.go, which exists to separate exactly these
// two and is what the update builder prunes by). Prunable also grows
// during a collation, so asking it first let such a cell be serialized in
// full early on and then charged as a 40-byte boundary on every later
// edge — a boundary the produced update never emits, because the source
// graph does not hold that hash either.
//
// Measured on the mainnet-heavy fixture at the message the block stopped
// at: 113 hashes, 138 edges, every one of them absent from the source
// graph and every one of them previously serialized in full by this same
// walk. They inflated the admission estimate by 4,732 B on a 1,048,576 B
// budget and cost the block six inbound messages the reference
// implementation admitted. The reference cannot express the mistake at
// all: its predicate is per-object usage-tree provenance
// (NewCellStorageStat::dfs, is_from_tree), which is fixed when the cell
// is created and cannot change under it.
//
// A genuine boundary never reaches this branch. To carry a predecessor
// subtree the destination had to descend to it, which means its parent
// was read, which puts it in the frontier before any proof walk can see
// it — so it is classified external on first sight and never enters the
// memo.
func (s *storageSeenSet) walk(c *Cell, stat *StorageStat, read *ReadSet) error {
	for {
		hash := &c.hash0
		if c.meta != nil || (c.flags&cellFlagLevelMaskMask != 0 && c.typ != cellTypeCachePruned) {
			// A nonvirtual ordinary cell with a level-1 mask keeps its
			// top hash in the first extra slot.
			if c.flags&(cellFlagLevelMaskMask|cellFlagSpecial) == 1<<cellFlagLevelMaskShift &&
				c.meta != nil && c.meta.extraHashes != nil && c.meta.viewLevel == 0 {
				hash = &c.meta.extraHashes[0]
			} else {
				hash = topHashSlow(c)
			}
		}
		tag := tableHash(binary.LittleEndian.Uint64(hash[:8]))
		pos := 0
		if n := len(s.slots); n != 0 {
			mask := n - 1
			pos = int(tag) & mask
			for {
				stored := s.slots[pos]
				if stored == nil {
					break
				}
				if stored == hash || equalHashWords(stored, hash) {
					stat.InternalRefs++
					return nil
				}
				pos = (pos + 1) & mask
			}
		}

		if read != nil {
			if _, known := read.Prunable(*hash); known {
				stat.ExternalRefs++
				return nil
			}
		}

		if s.used >= storageSeenLimit(len(s.slots)) {
			pos = s.grow(tag)
		}
		s.slots[pos] = hash
		s.used++
		stat.InternalRefs++
		stat.Cells++
		loaded := c
		if c.IsLazy() {
			var err error
			loaded, err = c.load()
			if err != nil {
				return err
			}
		}
		if loaded.IsVirtualized() {
			// The reference sizes a cell through load_cell_slice_special
			// (NewCellStorageStat::dfs), which raises VmVirtError on a pruned branch
			// standing in for content a proof left out.
			if loaded.IsSpecial() && loaded.GetType() == PrunedCellType &&
				loaded.currentEffectiveLevel() < loaded.ActualLevel() {
				return ErrCellStorageStatProofBoundary
			}
			stat.Bits += uint64(loaded.bitsSz)

			refs := newCellRefView(loaded)
			for i := 0; i < int(refs.refCnt); i++ {
				if err := s.walk(refs.viewRef(loaded.refs[i]), stat, read); err != nil {
					return err
				}
			}
			return nil
		}
		stat.Bits += uint64(loaded.bitsSz)
		n := loaded.refsCount()
		if n == 0 {
			return nil
		}
		if n > 1 {
			if err := s.walk(loaded.refs[0], stat, read); err != nil {
				return err
			}
			if n > 2 {
				if err := s.walk(loaded.refs[1], stat, read); err != nil {
					return err
				}
				if n > 3 {
					if err := s.walk(loaded.refs[2], stat, read); err != nil {
						return err
					}
				}
			}
		}
		c = loaded.refs[n-1]
	}
}
