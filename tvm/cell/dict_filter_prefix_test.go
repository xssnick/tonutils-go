package cell

import (
	"fmt"
	"slices"
	"testing"
)

// The left subtree leaves ones below a shared prefix. In the right
// subtree, a short label starting on a byte boundary must replace them.
func TestDictFilterSiblingPrefix(t *testing.T) {
	for _, width := range []uint{0, 1, 7, 8, 9, 10, 16, 19, 64, 65, 72, 78, 79, 80, 81, 255, 256, 257, 352, 511, 918, 1023} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			for shift := uint(0); shift < 8; shift++ {
				var prefix uint
				if width > 10 {
					prefix = 7 + shift
				}
				if width > 900 {
					prefix += 128
				}
				if prefix >= width && width != 0 {
					continue
				}
				a := mustNewRawKeyTestAugDict(t, width)
				d := NewDict(width)
				var keys []*Cell
				var next [128]byte
				add := func() {
					k := rawKeyTestCell(t, next[:], width)
					v := rawKeyTestValue(uint64(len(keys)))
					if err := a.Set(k, v); err != nil {
						t.Fatal(err)
					}
					if err := d.Set(k, v); err != nil {
						t.Fatal(err)
					}
					keys = append(keys, k)
				}
				add()
				set := func(i uint) { next[i/8] |= 0x80 >> (i & 7) }
				if prefix+1 < width {
					for i := prefix + 1; i < width; i++ {
						set(i)
					}
					add()
				}
				if prefix < width {
					clear(next[:])
					set(prefix)
					add()
				}
				if prefix+2 < width {
					set(prefix + 2)
					add()
				}
				if prefix+4 < width {
					set(prefix + 4)
					add()
				}
				for _, fork := range []int{1, 2, 5, 6} {
					var want, got []Hash
					_, _, err := a.TraverseExtra(func(k *Cell, _, v *Slice) (int, error) {
						want = append(want, k.HashKey())
						if v == nil {
							return fork, nil
						}
						return 0, nil
					})
					if err != nil {
						t.Fatal(err)
					}
					err = a.TraverseExtraBorrowed(func(k, _, v *Slice) (int, error) {
						got = append(got, k.MustToCell().HashKey())
						if v == nil {
							return fork, nil
						}
						return 0, nil
					})
					if err != nil || !slices.Equal(got, want) {
						t.Fatalf("prefix %d order %d: different traversal, err=%v", prefix, fork, err)
					}
				}
				var retained []*Cell
				visit := func(v *Slice, k *Cell) (DictFilterAction, error) {
					index := v.MustLoadUInt(32)
					if index != uint64(len(retained)%len(keys)) {
						t.Fatalf("unexpected key index %d", index)
					}
					retained = append(retained, k)
					return DictFilterKeep, nil
				}
				if n, err := d.Filter(visit); err != nil || n != 0 {
					t.Fatalf("plain: %d changes, err=%v", n, err)
				}
				if n, err := a.Filter(func(v, _ *Slice, k *Cell) (DictFilterAction, error) {
					return visit(v, k)
				}); err != nil || n != 0 {
					t.Fatalf("augmented: %d changes, err=%v", n, err)
				}
				if len(retained) != 2*len(keys) {
					t.Fatalf("retained %d keys", len(retained))
				}
				for i, k := range retained {
					if k.HashKey() != keys[i%len(keys)].HashKey() || !slices.Equal(k.data, keys[i%len(keys)].data) {
						t.Fatalf("prefix %d: changed key %d", prefix, i)
					}
				}
			}
		})
	}
}
