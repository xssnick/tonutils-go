package cell

import (
	"errors"
	"math/big"
	"testing"
)

func TestStoreBigSignedLimits(t *testing.T) {
	one := big.NewInt(1)
	for width := uint(1); width <= 257; width++ {
		limit := new(big.Int).Lsh(one, width-1)
		minV := new(big.Int).Neg(limit)
		for _, v := range []*big.Int{minV, new(big.Int).Sub(minV, one), new(big.Int).Add(minV, one), new(big.Int).Sub(limit, one), limit} {
			for _, offset := range []uint{0, 3, 7} {
				b := BeginCell().MustStoreUInt(0, offset)
				input := new(big.Int).Set(v)
				err := b.StoreBigInt(input, width)
				fits := v.Cmp(minV) >= 0 && v.Cmp(limit) < 0
				if fits != (err == nil) || v.Cmp(input) != 0 {
					t.Fatalf("width=%d value=%s err=%v changed=%t", width, v, err, v.Cmp(input) != 0)
				}
				if fits {
					s := b.ToSlice()
					if err := s.SkipBits(offset); err != nil {
						t.Fatal(err)
					}
					x, e := s.LoadBigInt(width)
					if e != nil || v.Cmp(x) != 0 {
						t.Fatalf("width=%d offset=%d value=%s got=%v err=%v", width, offset, v, x, e)
					}
				} else if b.BitsUsed() != offset {
					t.Fatal("failed store wrote bits")
				}
			}
		}
	}
}

func TestStoreBigUnsignedLimits(t *testing.T) {
	one := big.NewInt(1)
	for _, width := range []uint{0, 1, 7, 8, 9, 31, 32, 63, 64, 65, 128, 256} {
		limit := new(big.Int).Lsh(one, width)
		value := new(big.Int).Sub(limit, one)
		b := BeginCell().MustStoreUInt(5, 3)
		if err := b.StoreBigUInt(limit, width); !errors.Is(err, ErrTooBigValue) || b.BitsUsed() != 3 {
			t.Fatalf("width=%d overflow: bits=%d err=%v", width, b.BitsUsed(), err)
		}
		if err := b.StoreBigUInt(value, width); err != nil {
			t.Fatalf("width=%d: %v", width, err)
		}
		if err := b.StoreBigVarUInt(value, 33); err != nil {
			t.Fatalf("width=%d varuint: %v", width, err)
		}

		// Compare both encodings to raw bits, independent of the decoder.
		raw := value.Bytes()
		want := BeginCell().MustStoreUInt(5, 3)
		if err := want.StoreSameBit(true, width); err != nil {
			t.Fatal(err)
		}
		want.MustStoreUInt(uint64(len(raw)), 6).MustStoreSlice(raw, uint(len(raw))*8)
		if b.EndCell().HashKey() != want.EndCell().HashKey() {
			t.Fatalf("width=%d encoded unsigned value differs", width)
		}
	}
}
