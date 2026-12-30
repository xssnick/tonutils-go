package tlb

import (
	"fmt"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestCanonicalCurrencyCursors(t *testing.T) {
	// Keep the field-by-field implementation as an independent cursor oracle.
	encode := func(s *cell.Slice, b *cell.Builder) error {
		grams, err := loadGramsU128(s)
		if err != nil {
			return fmt.Errorf("failed to load grams: %w", err)
		}
		extra, err := loadRawExtraDict(s)
		if err != nil {
			return fmt.Errorf("failed to load extra currencies: %w", err)
		}
		if err = grams.storeTo(b); err != nil {
			return err
		}
		return extra.appendTo(b)
	}
	ref := cell.BeginCell().MustStoreUInt(5, 3).EndCell()
	for n := uint(0); n < 16; n++ {
		width := 5 + 8*n
		for off := uint(0); off < 8; off++ {
			for mode := 0; mode < 5; mode++ {
				var data [15]byte
				for i := range data {
					data[i] = byte(0x80 + 5*i)
				}
				data[0] = 1
				if mode == 1 {
					data[0] = 0
				}
				present := mode >= 2
				b := cell.BeginCell().MustStoreUInt(0, off).MustStoreUInt(uint64(n), 4).MustStoreSlice(data[:n], n*8).MustStoreBoolBit(present).MustStoreUInt(7, 3)
				if mode != 2 {
					b.MustStoreRef(ref)
				}
				src := b.EndCell().MustBeginParse()
				src.SkipFirst(off, 0)
				check := func(bits, space uint) {
					x := *src
					if !x.OnlyFirst(bits, x.RefsNum()) {
						t.Fatal("slice setup")
					}
					y := x
					a, old := cell.BeginCell(), cell.BeginCell()
					if a.StoreSameBit(true, 1023-space) != nil || old.StoreSameBit(true, 1023-space) != nil {
						t.Fatal("builder setup")
					}
					if mode == 4 {
						for range 4 {
							a.MustStoreRef(ref)
							old.MustStoreRef(ref)
						}
					}
					err := storeCanonicalCurrencyCollectionFromSlice(&x, a)
					want := encode(&y, old)
					if x != y || fmt.Sprint(err) != fmt.Sprint(want) || a.EndCell().HashKey() != old.EndCell().HashKey() {
						t.Fatalf("length=%d offset=%d mode=%d bits=%d space=%d: got %v want %v", n, off, mode, bits, space, err, want)
					}
				}
				for bits := uint(0); bits <= width+3; bits++ {
					check(bits, 1023-off)
				}
				for _, left := range []uint{0, 3, 4, width - 1, width, width + 1} {
					check(width+3, left)
				}
			}
		}
	}
}

// The untraced fast path must produce the same result as capturing the
// inline node before canonicalizing its CurrencyCollection.
func TestAugAccountFeeInlineBounds(t *testing.T) {
	ref := cell.BeginCell().MustStoreUInt(3, 2).EndCell()
	ref2 := cell.BeginCell().MustStoreUInt(1, 2).EndCell()
	var childReads int
	trace := cell.NewTrace(cell.TraceHooks{OnChild: func(i int) *cell.Trace { childReads++; return nil }})
	for off := uint(0); off < 8; off++ {
		for _, n := range []uint{0, 47, 63, 64, 65} {
			for size := uint(0); size < 16; size++ {
				for mode := 0; mode < 4; mode++ {
					b := cell.BeginCell().MustStoreUInt(0, off).MustStoreUInt(5, 4).MustStoreSlice(make([]byte, 32), 256)
					b.MustStoreUInt(2, 2).MustStoreUInt(uint64(n), 7)
					if err := b.StoreSameBit(true, n); err != nil {
						t.Fatal(err)
					}
					data := [15]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
					if mode == 1 {
						data[0] = 0
					}
					present := mode == 2
					b.MustStoreUInt(uint64(size), 4).MustStoreSlice(data[:size], size*8).MustStoreBoolBit(present).MustStoreUInt(7, 3)
					b.MustStoreRef(ref2)
					if n != 64 {
						b.MustStoreRef(ref).MustStoreRef(ref2)
					}
					if present {
						b.MustStoreRef(ref)
					}
					if n == 64 {
						b.MustStoreRef(ref)
					}
					if b.RefsUsed() < 4 {
						b.MustStoreRef(ref2)
					}
					input := b.EndCell().MustBeginParse()
					input.SkipFirst(off, 1)
					if mode == 3 {
						input.SetTrace(trace)
					}
					check := func(width uint, refs int, space uint) {
						v := *input
						if !v.OnlyFirst(width, refs) {
							t.Fatal("limit")
						}
						before := v
						out, want := cell.BeginCell(), cell.BeginCell()
						if out.StoreSameBit(true, 1023-space) != nil || want.StoreSameBit(true, 1023-space) != nil {
							t.Fatal("builder")
						}
						childReads = 0
						err := (AugShardAccountBlocks{}).LeafExtra(&v, out)
						reads := childReads
						childReads = 0
						expected := func() error {
							w := before
							if _, err := w.LoadUInt(4); err != nil {
								return fmt.Errorf("failed to skip account block tag: %w", err)
							}
							if err := w.SkipBits(256); err != nil {
								return fmt.Errorf("failed to skip account block address: %w", err)
							}
							d, err := w.ToAugDictWithValueAndAugmentation(64, AugAccountTransactions{}, skipAugRefValue)
							if err != nil {
								return fmt.Errorf("failed to load account transactions root extra: %w", err)
							}
							var extra cell.Slice
							if err = d.LoadRootExtraInto(&extra); err != nil {
								return fmt.Errorf("failed to load account transactions root extra: %w", err)
							}
							return storeCanonicalCurrencyCollectionFromSlice(&extra, want)
						}()
						if v != before || fmt.Sprint(err) != fmt.Sprint(expected) || reads != childReads || out.EndCell().HashKey() != want.EndCell().HashKey() {
							t.Fatalf("offset=%d label=%d bytes=%d mode=%d bits=%d refs=%d space=%d got %v/%d, expected %v/%d", off, n, size, mode, width, refs, space, err, reads, expected, childReads)
						}
					}
					width, refs := input.BitsLeft(), input.RefsNum()
					check(width, refs, 1023)
					check(width, refs, 4+8*size)
					check(width-4, refs, 1023)
					for i := 0; i < refs; i++ {
						check(width, i, 1023)
					}
					if mode == 0 && size == 1 {
						for pos := uint(0); pos < width; pos++ {
							check(pos, refs, 1023)
						}
					}
				}
			}
		}
	}
}
