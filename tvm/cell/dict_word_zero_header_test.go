package cell

import (
	"math/bits"
	"testing"
)

func TestWideUintLookupSameHeader(t *testing.T) {
	// Keep hml_same even at length zero. The normal builder chooses 00.
	same := func(width, n uint) *Builder {
		return BeginCell().MustStoreUInt(0b110, 3).MustStoreUInt(uint64(n), uint(bits.Len(width)))
	}
	seed := *BeginCell().MustStoreUInt(5, 3).ToSlice()
	loads := 0
	trace := NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }})
	check := func(width uint, root *Cell, key uint64) {
		t.Helper()
		for _, lenient := range []bool{false, true} {
			got, want := wordLookupResult{value: seed}, wordLookupResult{value: seed}
			loads = 0
			if lenient {
				d := AugmentedDictionary{root: root, keySz: width}
				got.err = d.loadValueWithExtraByUintKeyInto(key, &got.value)
			} else {
				d := Dictionary{root: root, keySz: width}
				got.err = d.LoadValueByUintKeyInto(key, &got.value)
			}
			seen := loads
			loads = 0
			want.err = genericWordLookup(root, nil, width, key, dictWalk{lenient: lenient}, &want.value)
			if !sameWordLookupResult(got, want) || seen != loads {
				t.Fatalf("width=%d key=%x lenient=%t root=%x bits=%d refs=%d: got %+v/%d loads, want %+v/%d loads",
					width, key, lenient, root.data, root.bitsSz, root.refsCount(), got, seen, want, loads)
			}
		}
	}

	check(0, same(0, 0).MustStoreUInt(63, 6).EndCell(), 0)
	for _, shape := range []struct{ width, left uint }{
		{1, 1}, {31, 1}, {32, 32}, {63, 63}, {64, 64}, {65, 64},
		{65, 65}, {127, 63}, {128, 1}, {256, 64}, {257, 65}, {1023, 63},
	} {
		width, left := shape.width, shape.left
		label := same(width, width-left)
		leaf := same(left-1, left-1).MustStoreUInt(1, 8).EndCell()
		other := same(left-1, left-1).MustStoreUInt(2, 8).EndCell().WithTrace(trace)
		for refs := 1; refs <= 4; refs++ {
			for _, extra := range []bool{false, true} {
				b := label.Copy().MustStoreRef(leaf)
				for i := 1; i < refs; i++ {
					b.MustStoreRef(other)
				}
				if extra {
					b.MustStoreUInt(7, 3)
				}
				root := b.EndCell()
				check(width, root, 0)
				if left <= 64 {
					check(width, root, 1<<(left-1))
				}
				// A malformed fork must win over the mismatching prefix.
				if left < width && left < 64 {
					check(width, root, 1<<left)
				}
			}
		}
	}
	for _, width := range []uint{64, 65, 128, 256, 512} {
		// An excessive count, a truncated header and a run of ones
		// must all bypass the leading zero shortcut.
		check(width, same(width, width+1).EndCell(), 0)
		check(width, BeginCell().MustStoreUInt(0b110, 3).MustStoreUInt(0, uint(bits.Len(width))-1).EndCell(), 0)
		check(width, BeginCell().MustStoreUInt(0b111, 3).MustStoreUInt(uint64(width), uint(bits.Len(width))).EndCell(), 0)
	}
}
