package cell

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"
)

// Retain every callback result until the entire diff returns. Build both
// tries independently, mixing changed leaves and changes of trie shape.
// The oracle is the sorted input, independent of both walk implementations.
func TestDiffKeepsKeysAndValuesAcrossRealignment(t *testing.T) {
	rnd := rand.New(rand.NewSource(72231))
	for _, width := range []uint{0, 1, 7, 8, 9, 16, 63, 64, 65, 75, 127, 255, 256, 352, 881} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			var keys []string
			for range 98 {
				k := make([]byte, (width+7)/8)
				rnd.Read(k)
				if width%8 != 0 {
					k[len(k)-1] &= 0xff << (-width & 7)
				}
				keys = append(keys, string(k))
			}
			keys = append(keys, string(make([]byte, (width+7)/8)))
			slices.Sort(keys)
			keys = slices.Compact(keys)
			p, q := NewDict(width), NewDict(width)
			a, err := NewAugDict(width, testMetricAugmentation{})
			if err != nil {
				t.Fatal(err)
			}
			b, err := NewAugDict(width, testMetricAugmentation{})
			if err != nil {
				t.Fatal(err)
			}
			type change struct {
				k           Hash
				left, right int
			}
			var want []change
			for i, key := range keys {
				raw := []byte(key)
				before, after := i+1, i+101
				if len(keys) > 2 {
					switch i % 5 {
					case 1:
						before = 0
					case 2:
						after = 0
					case 3:
						after = before
					}
				}
				if before != after {
					want = append(want, change{BeginCell().MustStoreSlice(raw, width).EndCell().HashKey(), before, after})
				}
				for j, set := range []func([]byte, *Builder) error{p.SetBuilderByBytesKey, a.SetBuilderByBytesKey, q.SetBuilderByBytesKey, b.SetBuilderByBytesKey} {
					val := [2]int{before, after}[j/2]
					if val != 0 {
						if err := set(raw, BeginCell().MustStoreUInt(uint64(val), 9)); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			for _, aug := range []bool{false, true} {
				for _, options := range [][]DictDiffOption{nil, {DictDiffCheckNewCanonicalLabels}} {
					type entry struct {
						k           *Cell
						left, right *Slice
					}
					var retained []entry
					fn := func(k *Cell, x, y *Slice) error { retained = append(retained, entry{k, x, y}); return nil }
					if aug {
						err = a.ScanDiff(b, true, fn, options...)
					} else {
						err = p.ScanDiff(q, fn, options...)
					}
					if err != nil {
						t.Fatal(err)
					}
					val := func(s *Slice) int {
						if s == nil {
							return 0
						}
						if aug && s.MustLoadUInt(16) != 9 {
							t.Fatal("wrong extra")
						}
						return int(s.MustLoadUInt(9))
					}
					var got []change
					for _, v := range retained {
						got = append(got, change{v.k.HashKey(), val(v.left), val(v.right)})
					}
					if !slices.Equal(got, want) {
						t.Fatalf("aug %v, options %v: got %d changes, want %d", aug, options, len(got), len(want))
					}
				}
			}
		})
	}
}
