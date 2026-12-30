package tlb

import (
	"fmt"
	"slices"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestImmediateImportPreservesRawFee(t *testing.T) {
	ref := cell.BeginCell().MustStoreUInt(1, 1).EndCell()
	var fee [15]byte
	for i := range fee {
		fee[i] = byte(0xb9*i + 1)
	}
	for n := uint(0); n <= 15; n++ {
		for shift := uint(0); shift < 8; shift++ {
			fee[0] = 0
			if shift&1 == 0 {
				fee[0] = 0xa1
			}
			b := cell.BeginCell().MustStoreUInt((1<<shift)-1, shift).MustStoreUInt(3, 3).MustStoreUInt(uint64(n), 4)
			b.MustStoreSlice(fee[:n], 8*n).MustStoreUInt(0x7f, 7).MustStoreRef(ref).MustStoreRef(ref).MustStoreRef(ref)
			v := b.EndCell().MustBeginParse()
			if !v.SkipFirst(shift, 1) {
				t.Fatal("cursor")
			}
			var children []int
			var tr *cell.Trace
			tr = cell.NewTrace(cell.TraceHooks{
				OnChild: func(i int) *cell.Trace { children = append(children, i); return tr },
				OnLoad:  func(*cell.Cell) { t.Fatal("an ignored reference was parsed") },
			})
			v.SetTrace(tr)
			saved := *v
			for _, prefix := range []uint{0, shift, 13, 1023 - 9 - 8*n, 1023 - 8 - 8*n, 1023 - 4 - 8*n, 1019, 1020, 1023} {
				children = children[:0]
				var head [128]byte
				for i := range head {
					head[i] = byte(i*7 + 0x97)
				}
				dst := cell.BeginCell().MustStoreSlice(head[:], prefix)
				expected := cell.BeginCell().MustStoreSlice(head[:], prefix)
				// Original field boundaries matter if only the length fits.
				err := expected.StoreUInt(uint64(n), 4)
				if err == nil && n > 0 {
					err = expected.StoreSlice(fee[:n], 8*n)
				}
				if err == nil {
					err = expected.StoreUInt(0, 5)
				}
				got := (AugInMsgDescr{}).LeafExtra(v, dst)
				if fmt.Sprint(got) != fmt.Sprint(err) || *v != saved || !slices.Equal(children, []int{1, 2}) ||
					dst.BitsUsed() != expected.BitsUsed() || dst.EndCell().HashKey() != expected.EndCell().HashKey() {
					t.Fatalf("n=%d shift=%d prefix=%d refs=%v err=%v want=%v", n, shift, prefix, children, got, err)
				}
			}
		}
	}
}

func TestMessageZeroChargeBoundaries(t *testing.T) {
	ref := cell.BeginCell().EndCell()
	for _, tc := range []struct {
		tag          uint64
		header, bits uint
		refs         int
	}{{0, 3, 3, 2}, {2, 3, 3, 3}, {4, 3, 3, 2}, {12, 4, 67, 1}, {13, 4, 420, 0}} {
		for length := tc.header - 1; length <= tc.bits+1; length++ {
			for r := 0; r <= tc.refs+1; r++ {
				b := cell.BeginCell().MustStoreUInt(tc.tag, tc.header).MustStoreSlice(make([]byte, 53), tc.bits+1-tc.header)
				for range r {
					b.MustStoreRef(ref)
				}
				s := b.EndCell().MustBeginParse()
				if !s.OnlyFirst(length, r) {
					t.Fatal("trim")
				}
				s.SetTrace(cell.NewTrace(cell.TraceHooks{OnChild: func(int) *cell.Trace { t.Fatal("zero-valued export touched a ref"); return nil }}))
				saved := *s
				var dst cell.Builder
				err := (AugOutMsgDescr{}).LeafExtra(s, &dst)
				ok := length >= tc.bits && r >= tc.refs
				if *s != saved || (err == nil) != ok || ok && (dst.BitsUsed() != 5 || dst.EndCell().MustBeginParse().MustLoadUInt(5) != 0) || !ok && dst.BitsUsed() != 0 {
					t.Fatalf("tag=%b length=%d refs=%d err=%v", tc.tag, length, r, err)
				}
			}
		}
	}
}
