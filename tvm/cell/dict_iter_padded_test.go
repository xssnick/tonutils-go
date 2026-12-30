package cell

import (
	"bytes"
	"math/rand"
	"slices"
	"testing"
)

func TestDictIteratorPaddedWidths(t *testing.T) {
	// Keep low bits in the last input byte set. The stored value has every
	// bit set too, so an off-by-one shift at the end of a label is visible.
	rng := rand.New(rand.NewSource(329))
	for _, base := range []uint{72, 80, 224, 248, 344, 872, 880, 952, 976} {
		for width := base; width < base+8; width++ {
			d := NewDict(width)
			keys := make([][]byte, 65)
			for i := range keys {
				data := make([]byte, (width+7)/8)
				_, _ = rng.Read(data)
				data[0] = byte(i * 191)
				used := byte(0xff) << ((-width) & 7)
				data[len(data)-1] |= ^used
				if err := d.SetBuilderByBytesKey(data, BeginCell().MustStoreUInt(0xff, 8)); err != nil {
					t.Fatal(width, i, err)
				}
				data[len(data)-1] &= used
				keys[i] = data
			}
			var it DictIterator
			for _, sign := range []bool{false, true} {
				slices.SortFunc(keys, func(a, b []byte) int {
					if sign && (a[0]^b[0])&128 != 0 {
						return int(b[0]) - int(a[0])
					}
					return bytes.Compare(a, b)
				})
				for _, rev := range []bool{false, true} {
					if err := d.IteratorInto(&it, rev, sign); err != nil {
						t.Fatal(err)
					}
					for i := range keys {
						k := i
						if rev {
							k = len(keys) - i - 1
						}
						if !it.Next() {
							t.Fatal(width, i, it.Err())
						}
						v := it.View()
						got := v.Key.MustLoadSlice(width)
						if !bytes.Equal(got, keys[k]) || v.Value.MustLoadUInt(8) != 255 {
							t.Fatalf("width=%d rev=%t signed=%t i=%d key %x want %x", width, rev, sign, i, got, keys[k])
						}
					}
					if it.Next() || it.Err() != nil {
						t.Fatal(width, rev, sign, it.Err())
					}
				}
			}
		}
	}
}
