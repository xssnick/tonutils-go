package cell

import (
	"math/bits"
	"testing"
)

func TestBOCViewCellMetaAllMasks(t *testing.T) {
	// A single set bit always adds one hash, including masks 2 and 4.
	// End the arrays at this record so a read past it cannot borrow the
	// next cell's data.
	for mask := byte(0); mask < 8; mask++ {
		count := 1 + bits.OnesCount8(mask)
		for _, idx := range []uint32{0, 3, 7, 8, 11} {
			off := int(idx)
			m := &bocViewMetaStore{
				offsets:    make([]uint32, idx+1),
				levelMasks: make([]byte, idx+1),
				hashes:     make([]Hash, off+count),
				depths:     make([]uint16, off+count),
			}
			for j := range m.offsets {
				m.offsets[j] = uint32(j)
			}
			m.levelMasks[idx] = mask
			want := BOCCellMeta{LevelMask: LevelMask{Mask: mask}, Count: uint8(count)}
			for j := 0; j < count; j++ {
				var h Hash
				for b := range h {
					h[b] = byte((j+1)*37 + b)
				}
				depth := uint16(17*j + 11)
				m.hashes[off+j], m.depths[off+j] = h, depth
				want.Hashes[j], want.Depths[j], want.Hash = h, depth, h
			}
			v := &BOCView{cells: idx + 1, meta: m}
			bit := byte(1 << (idx & 7))
			for _, stored := range []int{-1, 0, 1} {
				if stored >= 0 {
					m.stored = make([]byte, idx/8+1)
					if stored == 1 {
						m.stored[idx/8] = bit
					} else {
						m.stored[idx/8] = ^bit
					}
				}
				want.Stored = stored == 1
				var reused BOCCellMeta
				reused.Stored = !want.Stored
				for j := range reused.Hashes {
					for k := range reused.Hashes[j] {
						reused.Hashes[j][k] = 0xff
					}
					reused.Depths[j] = 0xffff
				}
				if err := v.CellMetaInto(idx, &reused); err != nil || reused != want {
					t.Fatalf("reused output mask=%d index=%d stored=%d, got %+v err=%v, want %+v", mask, idx, stored, reused, err, want)
				}
				got, err := v.CellMeta(idx)
				if err != nil || got != want {
					t.Fatalf("mask=%d index=%d stored=%d, got %+v err=%v, want %+v", mask, idx, stored, got, err, want)
				}
			}
		}
	}
}

func TestBOCViewMetaOutputOnError(t *testing.T) {
	before := BOCCellMeta{Count: 3, Stored: true}
	dst := before
	view := &BOCView{cells: 1}
	if err := view.CellMetaInto(0, nil); err == nil {
		t.Fatal("nil destination")
	}
	if err := view.CellMetaInto(1, &dst); err == nil || dst != before {
		t.Fatal("invalid index", err, dst)
	}
	if err := (*BOCView)(nil).CellMetaInto(0, &dst); err == nil || dst != before {
		t.Fatal("nil view", err, dst)
	}
}
