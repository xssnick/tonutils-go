package cell

import (
	"math/bits"
	"math/rand"
	"testing"
)

// Use the bit-by-bit TL-B definitions independently from the bulk writer.
// On equal sizes, the canonical order is short, long, same.
func TestDictionaryLabelWireEncoding(t *testing.T) {
	rng := rand.New(rand.NewSource(373))
	for _, width := range []uint{1, 2, 7, 8, 15, 16, 31, 32, 63, 64, 65, 128, 256, 288, 512, 1023} {
		size := uint(bits.Len(width))
		for _, n := range []uint{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 15, 16, 31, 63, 64, 65, 127, 128, 129, 255, 256, 287, 288, 511, 512, 1000, 1023} {
			if n > width {
				continue
			}
			for _, style := range []int{0, 1, 2} {
				offset := min(1023-n, uint(rng.Intn(8)))
				src := BeginCell().MustStoreUInt(0, offset)
				var first uint64
				same := true
				for bit := range n {
					v := uint64(style)
					if style == 2 {
						v = uint64(rng.Intn(2))
					}
					if bit == 0 {
						first = v
					}
					same = same && v == first
					src.MustStoreUInt(v, 1)
				}
				cursor := src.EndCell().MustBeginParse()
				if err := cursor.SkipBits(offset); err != nil {
					t.Fatal(err)
				}
				want := BeginCell()
				switch {
				case same && 3+size < 2+n+size && 3+size < 2+n*2:
					want.MustStoreUInt(3, 2).MustStoreUInt(first, 1).MustStoreUInt(uint64(n), size)
				case n <= size:
					want.MustStoreUInt(0, 1)
					for range n {
						want.MustStoreUInt(1, 1)
					}
					want.MustStoreUInt(0, 1)
					if err := want.storeSliceFromSlice(cursor.Copy(), n); err != nil {
						t.Fatal(err)
					}
				default:
					if n+2+size > 1023 {
						continue
					}
					want.MustStoreUInt(2, 2).MustStoreUInt(uint64(n), size)
					if err := want.storeSliceFromSlice(cursor.Copy(), n); err != nil {
						t.Fatal(err)
					}
				}
				got := BeginCell()
				err := storeDictLabel(got, cursor, width)
				if err != nil || cursor.BitsLeft() != 0 || got.EndCell().HashKey() != want.EndCell().HashKey() {
					t.Fatalf("width=%d n=%d style=%d offset=%d: %v", width, n, style, offset, err)
				}
			}
		}
	}
}
