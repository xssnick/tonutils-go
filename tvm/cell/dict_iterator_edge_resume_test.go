package cell

import (
	"math/bits"
	"testing"
)

func TestDictIteratorLongEdgeAfterTrace(t *testing.T) {
	// Force hml_long even for uniform labels. The last label ends at
	// bits 9 through 65, including both sides of the 64-bit cutoff.
	header := func(n uint) *Builder {
		return BeginCell().MustStoreUInt(2, 2).MustStoreUInt(uint64(n), uint(bits.Len(n)))
	}
	ones := func(n uint) uint64 { return uint64(1)<<n - 1 }
	ref := BeginCell().MustStoreUInt(5, 3).EndCell()
	for n := uint(4); n <= 57; n++ {
		width := n + 7
		for _, short := range []bool{false, true} {
			loads := 0
			first := header(n+6).MustStoreUInt(ones(n+6), n+6).EndCell()
			middle := header(n).MustStoreUInt(ones(n), n).MustStoreBoolBit(false).EndCell()
			middle = middle.WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }}))
			last := header(n)
			if short {
				last.MustStoreUInt(0, n-1)
			} else {
				last.MustStoreUInt(0, n).MustStoreBoolBit(true).MustStoreRef(ref)
			}
			// A short label 10101 precedes the second fork. Its traced
			// child forces fallback after the pending stack slot was reused.
			right := BeginCell().MustStoreUInt(0b0111110, 7).MustStoreUInt(0b10101, 5).
				MustStoreRef(middle).MustStoreRef(last.EndCell()).EndCell()
			root := BeginCell().MustStoreUInt(0, 2).MustStoreRef(first).MustStoreRef(right).EndCell()
			it, err := root.AsDict(width).Iterator(false, false)
			if err != nil {
				t.Fatal(err)
			}
			if !it.Next() || it.Key().MustBeginParse().MustLoadUInt(width) != ones(n+6) || loads != 0 {
				t.Fatalf("width %d: unexpected first key or eager trace", width)
			}
			if !it.Next() || loads != 1 {
				t.Fatalf("width %d: fallback loads %d, err %v", width, loads, it.Err())
			}
			view := it.View()
			owned := view.Key.BaseCell()
			item := it.Item()
			if short {
				if it.Next() || it.Err() != ErrNotEnoughData(int(n-1), int(n)) || it.Item() != (DictItem{}) || it.Next() {
					t.Fatalf("width %d: truncated label, err %v", width, it.Err())
				}
			} else {
				if !it.Next() {
					t.Fatalf("width %d: missing last key, err %v", width, it.Err())
				}
				v := it.View()
				want := BeginCell().MustStoreUInt(0b1101011<<n, width).EndCell()
				if v.Key.MustToCell().HashKey() != want.HashKey() || it.Key().HashKey() != want.HashKey() ||
					v.Value.BitsLeft() != 1 || !v.Value.MustLoadBoolBit() || v.Value.MustLoadRef().MustLoadUInt(3) != 5 {
					t.Fatalf("width %d: stale key or misplaced value", width)
				}
				if it.Next() || it.Err() != nil {
					t.Fatalf("width %d: unexpected end state %v", width, it.Err())
				}
			}
			it.Reset()
			want := BeginCell().MustStoreUInt(0b1101010<<n|ones(n), width).EndCell()
			if it.Err() != nil || it.Key() != nil || !it.Next() || loads != 1 ||
				owned.HashKey() != want.HashKey() || item.Key.HashKey() != want.HashKey() || item.Value.MustLoadBoolBit() {
				t.Fatalf("width %d, truncated %t: retained item, trace or reset changed", width, short)
			}
		}
	}
}
