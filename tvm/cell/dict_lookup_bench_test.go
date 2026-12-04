package cell

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"
)

// The first half of each random key set is present and the second half is
// absent. Both dictionary kinds read the same sequence of keys.
func BenchmarkDictLookupHitMiss(b *testing.B) {
	const count = 1024
	for _, width := range []uint{64, 256, 352} {
		keys := uniqueRawAugKeys(rand.New(rand.NewSource(415)), width, 2*count)
		words := make([]uint64, len(keys))
		plain := NewDict(width)
		aug, err := NewAugDict(width, borrowedIntoBenchmarkAugmentation{})
		if err != nil {
			b.Fatal(err)
		}
		for i, key := range keys {
			words[i] = binary.BigEndian.Uint64(key)
			if i < count {
				value := BeginCell().MustStoreUInt(uint64(i), 32)
				if err := plain.SetBuilderByBytesKey(key, value); err != nil {
					b.Fatal(err)
				}
				if err := aug.SetBuilderByBytesKey(key, value); err != nil {
					b.Fatal(err)
				}
			}
		}

		for _, dict := range []struct {
			name string
			word func(uint64, *Slice) error
			raw  func([]byte, *Slice) error
		}{
			{"plain", plain.LoadValueByUintKeyInto, plain.LoadValueByBytesKeyInto},
			{"aug", aug.LoadValueByUintKeyInto, aug.LoadValueByBytesKeyInto},
		} {
			for _, lookup := range []struct {
				name   string
				offset int
				want   error
			}{{"hit", 0, nil}, {"miss", count, ErrNoSuchKeyInDict}} {
				b.Run(fmt.Sprintf("%d/%s/%s", width, dict.name, lookup.name), func(b *testing.B) {
					var result Slice
					b.ReportAllocs()
					if width == 64 {
						for i := 0; b.Loop(); i++ {
							if err := dict.word(words[lookup.offset+i%count], &result); err != lookup.want {
								b.Fatalf("lookup error = %v, want %v", err, lookup.want)
							}
						}
						return
					}
					for i := 0; b.Loop(); i++ {
						if err := dict.raw(keys[lookup.offset+i%count], &result); err != lookup.want {
							b.Fatalf("lookup error = %v, want %v", err, lookup.want)
						}
					}
				})
			}
		}
	}
}
