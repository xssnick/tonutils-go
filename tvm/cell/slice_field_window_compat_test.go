package cell

import (
	"bytes"
	"math/big"
	"testing"
)

func TestBigFieldReducedSignBoundary(t *testing.T) {
	one := big.NewInt(1)
	power := new(big.Int).Lsh(one, 128)
	minus := new(big.Int).Neg(power)
	// At -2^128 the low half is zero even though the full value is negative.
	for _, want := range []*big.Int{
		new(big.Int).Sub(minus, one), minus, new(big.Int).Add(minus, one),
		new(big.Int).Sub(power, one), power,
	} {
		for _, width := range []uint{256, 257} {
			wire := new(big.Int).Mod(want, new(big.Int).Lsh(one, width))
			for off := uint(0); off < 8; off++ {
				b := BeginCell().MustStoreUInt(0, off)
				for i := int(width) - 1; i >= 0; i-- {
					b.MustStoreBoolBit(wire.Bit(i) != 0)
				}
				s := b.MustStoreUInt(0xa5, 8).ToSlice()
				s.SkipFirst(off, 0)
				before := *s
				data := bytes.Clone(s.cell.data)
				x, err := s.PreloadBigInt(width)
				if err != nil || x.Cmp(want) != 0 || *s != before {
					t.Fatalf("preload width=%d off=%d got %v, %v want %v", width, off, x, err, want)
				}
				y, err := s.LoadBigInt(width)
				x.SetInt64(17)
				if err != nil || y.Cmp(want) != 0 || s.BitsLeft() != 8 || s.MustPreloadUInt(8) != 0xa5 {
					t.Fatalf("load width=%d off=%d got %v, %v want %v", width, off, y, err, want)
				}
				y.SetInt64(-9)
				if !bytes.Equal(data, s.cell.data) {
					t.Fatal("returned integer shares storage with the cell")
				}
			}
		}
	}
}

func TestCompareOverlappingBitWindows(t *testing.T) {
	for _, n := range []uint{8, 16, 55, 56, 63, 64, 65, 112, 113, 224, 225, 256, 257, 352, 960} {
		for off := uint(0); off < 8; off++ {
			for _, gap := range []uint{1, 3, 7, 8, 9, 55, 56} {
				if gap >= n {
					continue
				}
				end := off + gap + n
				for _, different := range []bool{false, true} {
					var data [128]byte
					// Only the right window includes the final bit. Leave a
					// nonzero suffix in the backing cell outside both windows.
					data[end/8] = 0x80 >> (end & 7)
					order := 0
					if different {
						data[(end-1)/8] |= 0x80 >> ((end - 1) & 7)
						order = -1
					}
					old := data
					c := Cell{data: data[:], bitsSz: 1023}
					a := Slice{cell: &c, bitStart: uint16(off), bitEnd: uint16(off + n)}
					b := Slice{cell: &c, bitStart: uint16(off + gap), bitEnd: uint16(end)}
					x, y := a, b
					if a.LexCompare(&b) != order || b.LexCompare(&a) != -order || a.BitsEqual(&b) == different {
						t.Fatalf("width=%d off=%d gap=%d different=%t", n, off, gap, different)
					}
					if a != x || b != y || data != old {
						t.Fatal("comparison changed the inputs")
					}
				}
			}
		}
	}
}
