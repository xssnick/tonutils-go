package cell

import (
	"fmt"
	"math/rand"
	"testing"
)

// BenchmarkDictWordLookup compares the word walk with the generic walk on the
// resident tree shapes the order book reads: a plain 64-bit dictionary, as a
// level's order FIFO, and an augmented 64-bit price tree. Keys are read in
// random order.
func BenchmarkDictWordLookup(b *testing.B) {
	for _, size := range []int{1024, 131072} {
		rnd := rand.New(rand.NewSource(int64(size)))
		seen := make(map[uint64]struct{}, size)
		keys := make([]uint64, 0, size)
		for len(keys) < size {
			key := rnd.Uint64()
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			keys = append(keys, key)
		}

		plain := NewDict(64)
		entries := make([]AugmentedUintEntry, len(keys))
		for i, key := range keys {
			value := BeginCell().MustStoreUInt(uint64(i), 64)
			if err := plain.SetBuilderByUintKey(key, value); err != nil {
				b.Fatal(err)
			}
			entries[i] = AugmentedUintEntry{Key: key, Value: value.EndCell()}
		}
		aug, err := NewAugDict(64, borrowedIntoBenchmarkAugmentation{})
		if err != nil {
			b.Fatal(err)
		}
		if err = aug.SetManyByUint(entries); err != nil {
			b.Fatal(err)
		}

		b.Run(fmt.Sprintf("plain/keys=%d/word", size), func(b *testing.B) {
			var value Slice
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				if err := plain.LoadValueByUintKeyInto(keys[i%len(keys)], &value); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("plain/keys=%d/generic", size), func(b *testing.B) {
			var value Slice
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				if err := genericWordLookup(plain.root, nil, 64, keys[i%len(keys)], dictWalk{}, &value); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("aug/keys=%d/word", size), func(b *testing.B) {
			var value Slice
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				if err := aug.LoadValueByUintKeyInto(keys[i%len(keys)], &value); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("aug/keys=%d/generic", size), func(b *testing.B) {
			var valueExtra, value Slice
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				if err := genericWordLookup(aug.root, nil, 64, keys[i%len(keys)], dictWalk{lenient: true}, &valueExtra); err != nil {
					b.Fatal(err)
				}
				if err := aug.decomposeValueExtraInto(&valueExtra, &value, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
