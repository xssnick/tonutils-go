package cell

import (
	"errors"
	"math/bits"
	"testing"
)

// A zero run can end on either side of the low word. Use explicit labels
// so the test does not depend on the encoding chosen by the dict builder.
func TestWideUintLookupZeroRunBoundary(t *testing.T) {
	same := func(width, n uint) *Builder {
		if n == 0 {
			return BeginCell().MustStoreUInt(0, 2)
		}
		return BeginCell().MustStoreUInt(0b110, 3).MustStoreUInt(uint64(n), uint(bits.Len(width)))
	}
	leaf := func(width uint, id uint64) *Cell {
		return same(width, width).MustStoreUInt(id, 8).EndCell()
	}
	for width := uint(1); width <= maxDictKeyBits; width++ {
		for _, left := range []uint{0, 1, 2, 63, 64, 65} {
			if left > width {
				continue
			}
			var root *Cell
			if left == 0 {
				root = leaf(width, 1)
			} else {
				root = same(width, width-left).
					MustStoreRef(leaf(left-1, 1)).
					MustStoreRef(leaf(left-1, 2)).
					EndCell()
			}
			d := root.AsDict(width)
			check := func(key, want uint64) {
				t.Helper()
				var got Slice
				err := d.LoadValueByUintKeyInto(key, &got)
				if want == 0 {
					if !errors.Is(err, ErrNoSuchKeyInDict) {
						t.Fatalf("width %d left %d miss %x: %v", width, left, key, err)
					}
					return
				}
				if err != nil || got.BitsLeft() != 8 || got.MustLoadUInt(8) != want {
					t.Fatalf("width %d left %d key %x: want leaf %d, err %v", width, left, key, want, err)
				}
			}
			check(0, 1)
			if left > 0 && left <= 64 {
				check(1<<(left-1), 2)
			}
			if left < width && left < 64 {
				check(1<<left, 0)
			}
			if left > 1 {
				check(1, 0)
			}
		}
	}
}
