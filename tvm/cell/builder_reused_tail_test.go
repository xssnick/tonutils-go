package cell_test

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestBuilderReusedTailAfterShortCopy(t *testing.T) {
	ref := cell.BeginCell().MustStoreUInt(1, 1).EndCell()
	other := cell.BeginCell().EndCell()
	prefix := cell.BeginCell().MustStoreUInt(5, 3).MustStoreRef(ref)
	parsed, err := cell.FromBOC(prefix.EndCell().ToBOC())
	if err != nil {
		t.Fatal(err)
	}
	// The same 101 prefix, with ones and a second reference outside the view.
	src := cell.BeginCell().MustStoreUInt(0xdf, 8).MustStoreRef(ref).MustStoreRef(other)
	view, err := src.ToSlice().Subslice(1, 0, 3, 1)
	if err != nil {
		t.Fatal(err)
	}

	half := new(big.Int).Lsh(big.NewInt(1), 255)
	limit := new(big.Int).Lsh(half, 1)
	unsigned := new(big.Int).Add(half, big.NewInt(1))
	// Expected set bits in wire order, independent of the integer readers.
	var want [128]byte
	for _, i := range []int{0, 2, 129, 192, 193, 450, 705, 706, 707, 1022} {
		want[i/8] |= 0x80 >> (i & 7)
	}

	for _, tc := range []struct {
		name string
		copy func(*cell.Builder) *cell.Builder
	}{
		{"Builder", prefix.CopyInto},
		{"Cell", parsed.ToBuilderInto},
		{"Slice", view.ToBuilderInto},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := cell.BeginCell().MustStoreRef(other).MustStoreRef(other)
			if err := b.StoreSameBit(true, 1023); err != nil {
				t.Fatal(err)
			}
			tc.copy(b)
			if err := b.StoreSameBit(false, 62); err != nil {
				t.Fatal(err)
			}
			b.MustStoreUInt(1<<63|1, 128).
				MustStoreBigInt(new(big.Int).Neg(limit), 257).
				MustStoreBigUInt(unsigned, 256).
				MustStoreBigInt(new(big.Int).Neg(half), 257)
			if err := b.StoreSameBit(false, 7); err != nil {
				t.Fatal(err)
			}
			if b.StoreBigInt(limit, 257) != cell.ErrTooBigValue ||
				b.StoreBigUInt(limit, 256) != cell.ErrTooBigValue ||
				b.StoreSameBit(true, 54) != cell.ErrNotFit1023 ||
				b.StoreUInt(1, 54) != cell.ErrNotFit1023 || b.BitsLeft() != 53 {
				t.Fatal("wrong error or cursor before the final field")
			}
			c := b.MustStoreUInt(1, 53).EndCell()
			if c.BitsSize() != 1023 || c.RefsNum() != 1 || c.MustPeekRef(0).HashKey() != ref.HashKey() {
				t.Fatal("the copied prefix or references changed")
			}
			if got := c.MustBeginParse().MustLoadSlice(1023); !bytes.Equal(got, want[:]) {
				t.Fatalf("reused builder produced %x, want %x", got, want)
			}
		})
	}
}
