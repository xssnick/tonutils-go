package cell

import (
	"cmp"
	"slices"
	"testing"
)

func TestDictIteratorWordLeafWidths(t *testing.T) {
	// At each word boundary, cover full-width keys, padding in the key
	// and a value that begins inside the last byte of the label.
	for _, limit := range []uint{16, 32, 64} {
		for width := limit - 7; width <= limit; width++ {
			mask := ^uint64(0) >> (64 - width)
			d := NewDict(width)
			type item struct{ key, value uint64 }
			items := make([]item, 257)
			for i := range items {
				k := uint64(i) * 0x9e3779b97f4a7c15 & mask
				value := uint64(0xff00) ^ uint64(i)
				items[i] = item{k, value}
				if err := d.SetBuilderByUintKey(k, BeginCell().MustStoreUInt(value, 16)); err != nil {
					t.Fatal(width, k, err)
				}
			}
			var it DictIterator
			for _, signed := range []bool{false, true} {
				var sign uint64
				if signed {
					sign = 1 << (width - 1)
				}
				slices.SortFunc(items, func(a, b item) int {
					return cmp.Compare(a.key^sign, b.key^sign)
				})
				for _, rev := range []bool{false, true} {
					if err := d.IteratorInto(&it, rev, signed); err != nil {
						t.Fatal(err)
					}
					for i := range items {
						j := i
						if rev {
							j = len(items) - 1 - i
						}
						if !it.Next() {
							t.Fatal(width, signed, rev, i, it.Err())
						}
						v := it.View()
						k, value := v.Key.MustLoadUInt(width), v.Value.MustLoadUInt(16)
						if k != items[j].key || value != items[j].value {
							t.Fatalf("width=%d signed=%t rev=%t i=%d got %x/%x want %x/%x", width, signed, rev, i, k, value, items[j].key, items[j].value)
						}
					}
					if it.Next() || it.Err() != nil {
						t.Fatal(width, signed, rev, it.Err())
					}
				}
			}
		}
	}
}
