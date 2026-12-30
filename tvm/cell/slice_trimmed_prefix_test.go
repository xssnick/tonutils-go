package cell_test

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestStoreSliceFromTrimmedLexPrefix(t *testing.T) {
	const head = 0xa50fc376e29916
	ref := cell.BeginCell().EndCell()
	for n := uint(65); n <= 112; n++ {
		width := n - 56
		tail := uint64(1) << (width - 1)
		for off := uint(0); off < 8; off++ {
			// Hide both references and the ones past the logical end.
			src := cell.BeginCell().MustStoreUInt(0, off).MustStoreUInt(head, 56).
				MustStoreUInt(tail, width).MustStoreUInt(0xffff, 16).
				MustStoreRef(ref).MustStoreRef(ref).ToSlice()
			view, err := src.Subslice(off, 1, n, 0)
			if err != nil {
				t.Fatal(err)
			}
			before := *view
			shift := (off + 3) & 7
			prefix := uint64(1)<<shift - 1
			dst := cell.BeginCell().MustStoreUInt(prefix, shift)
			if err := dst.StoreSliceFrom(view); err != nil {
				t.Fatal(err)
			}
			if err := dst.StoreSameBit(false, 16); err != nil {
				t.Fatal(err)
			}
			longer := dst.ToSlice()
			if longer.RefsNum() != 0 || longer.BitsLeft() != shift+n+16 || longer.MustLoadUInt(shift) != prefix {
				t.Fatalf("copied bounds or prefix changed at width %d offset %d", n, off)
			}
			check := longer.Copy()
			if check.MustLoadUInt(56) != head || check.MustLoadUInt(width) != tail || check.MustLoadUInt(16) != 0 {
				t.Fatalf("copied field or zero suffix changed at width %d offset %d", n, off)
			}
			// The first differing bit is at 56. Every later field bit and
			// the ordering by length would give the opposite answer.
			lower := cell.BeginCell().MustStoreUInt(head, 56).MustStoreUInt(tail-1, width).
				MustStoreBoolBit(true).ToSlice()
			if view.LexCompare(longer) != -1 || longer.LexCompare(view) != 1 ||
				view.LexCompare(lower) != 1 || lower.LexCompare(view) != -1 || *view != before {
				t.Fatalf("trimmed ordering or cursor changed at width %d offset %d", n, off)
			}
			if !src.SkipFirst(off+n, 0) || src.MustLoadUInt(16) != 0xffff {
				t.Fatalf("source suffix changed at width %d offset %d", n, off)
			}
		}
	}
}
