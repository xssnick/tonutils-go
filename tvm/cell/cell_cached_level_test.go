package cell

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"testing"
)

// Read the stored representation directly. Count significant levels
// one by one to avoid sharing the lookup logic with the implementation.
func savedLevelReference(c *Cell, level int) (Hash, uint16) {
	if level < 0 {
		level = 3
	}
	for c.IsVirtualized() {
		level = min(level, int(c.meta.viewLevel)-1)
		c = c.meta.viewOf
	}
	n, total := 0, 0
	for i := range 3 {
		if c.getLevelMask().Mask&(1<<i) != 0 {
			total++
			if level > i {
				n++
			}
		}
	}
	if c.GetType() == PrunedCellType {
		if n == total {
			return c.hash0, c.depth0
		}
		offset := 2 + hashSize*total + 2*n
		return Hash(c.data[2+hashSize*n : 2+hashSize*(n+1)]), binary.BigEndian.Uint16(c.data[offset:])
	}
	if n == 0 {
		return c.hash0, c.depth0
	}
	var found Hash
	var depth uint16
	if c.meta != nil {
		depth = c.meta.extraDepths[n-1]
		if c.meta.extraHashes != nil {
			found = c.meta.extraHashes[n-1]
		}
	}
	return found, depth
}

func checkSavedLevels(t *testing.T, c *Cell) {
	t.Helper()
	top, dep := savedLevelReference(c, 3)
	if c.HashKey() != top || c.Depth() != dep || !bytes.Equal(c.Hash(), top[:]) {
		t.Fatal("wrong visible top")
	}
	for _, level := range []int{-int(^uint(0)>>1) - 1, -9, -1, 0, 1, 2, 3, 4, 8, bits.UintSize, int(^uint(0) >> 1)} {
		h, d := savedLevelReference(c, level)
		if c.HashKeyAt(level) != h || c.HashKey(level) != h || c.HashKey(level, 0) != h || c.Depth(level, 0) != d || !bytes.Equal(c.Hash(level), h[:]) {
			t.Fatalf("type=%d mask=%d view=%v level=%d: hash or depth differs", c.GetType(), c.getLevelMask().Mask, c.IsVirtualized(), level)
		}
		out := c.Hash(level)
		out[0] ^= 1
		if c.HashKeyAt(level) != h {
			t.Fatal("Hash aliases the cell")
		}
	}
	for j := 0; j < c.refsCount(); j++ {
		if !c.IsLazy() && c.MustRefHashAt(j) != c.WithoutTrace().MustPeekRef(j).HashKey() {
			t.Fatal("reference level", j)
		}
	}
}

func TestCachedLevelsAllMasks(t *testing.T) {
	trace := NewTrace(TraceHooks{OnLoad: func(*Cell) { t.Fatal("unexpected body load") }})
	for mask := 0; mask <= 7; mask++ {
		leaf := BeginCell().MustStoreUInt(uint64(mask), 3).EndCell()
		parent := BeginCell().MustStoreUInt(uint64(mask+1), 8).MustStoreRef(leaf).EndCell()
		list := []*Cell{leaf, parent}
		for l := 1; l <= 3; l++ {
			if mask&(1<<(l-1)) == 0 {
				continue
			}
			p, err := CreatePrunedBranch(parent, l, 3)
			if err != nil {
				t.Fatal(err)
			}
			parent = BeginCell().MustStoreUInt(uint64(l), 2).MustStoreRef(p).MustStoreRef(leaf).EndCell()
			list = append(list, p, parent)
		}
		if int(parent.getLevelMask().Mask) != mask {
			t.Fatal("constructed mask", mask)
		}
		p, err := CreateMerkleProof(parent)
		if err != nil {
			t.Fatal(err)
		}
		u, err := CreateMerkleUpdate(parent, parent)
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, p, u)
		for _, c := range list {
			unk := c.copy()
			unk.typ = cellTypeCacheNone
			checkSavedLevels(t, unk)
			for level := 0; level <= 3; level++ {
				x := c.Virtualize(uint8(level))
				checkSavedLevels(t, x)
				checkSavedLevels(t, x.WithTrace(trace))
				b := BeginCell().MustStoreRef(x)
				stored := BeginCell().MustStoreRef(x.copy()).EndCell()
				if !b.EqualsCell(stored) {
					t.Fatal("equal reference rejected", mask, level)
				}
				if c.HashKey() != x.HashKey() && b.EqualsCell(BeginCell().MustStoreRef(c).EndCell()) {
					t.Fatal("reference compared at the wrong level")
				}
			}
		}
	}
}

func TestCachedLevelsWithoutBody(t *testing.T) {
	c := BeginCell().MustStoreUInt(9001, 16).MustStoreRef(BeginCell().EndCell()).EndCell()
	var calls uint64
	lazy := benchmarkDictCachedLazyRoot(t, c, &calls)
	checkSavedLevels(t, lazy)
	if calls != 0 {
		t.Fatal("metadata access called lazy loader", calls)
	}
	// Incomplete cells can appear while a BOC is being assembled. A
	// missing extra hash has always been returned as a zero value.
	for mask := 1; mask < 8; mask++ {
		tmp := &Cell{}
		tmp.setLevelMask(LevelMask{Mask: uint8(mask)})
		checkSavedLevels(t, tmp)
		tmp.meta = &cellMeta{extraDepths: [3]uint16{3, 5, 7}}
		checkSavedLevels(t, tmp)
	}
}

func TestCachedKeyIndexAllBytes(t *testing.T) {
	src := BeginCell().MustStoreUInt(511, 9).MustStoreRef(BeginCell().EndCell()).EndCell()
	p, err := CreatePrunedBranch(src, 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	root := BeginCell().MustStoreRef(p).EndCell()
	for _, c := range []*Cell{src, p, p.Virtualize(0), root, root.Virtualize(0)} {
		v := c.HashKey()
		if !bocCellHashEqual(c, v[:]) {
			t.Fatal("equal hash rejected")
		}
		for j := 0; j < len(v)*8; j++ {
			other := v
			other[j/8] ^= 1 << (j % 8)
			if bocCellHashEqual(c, other[:]) {
				t.Fatal("different hash accepted", j)
			}
		}
	}
}
