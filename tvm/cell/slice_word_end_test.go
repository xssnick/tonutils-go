package cell

import (
	"errors"
	"testing"
)

func TestWordEndExactSlices(t *testing.T) {
	var data [128]byte
	for i := range data {
		data[i] = byte(13 + 57*i)
	}
	for length := uint(1); length <= 128; length++ {
		c := Cell{data: data[:length:length], bitsSz: uint16(min(length*8, 1023))}
		// Partially consumed data and logical windows ending before the last byte.
		end := uint(c.bitsSz)
		start := max(72, end) - 72
		for pos := start; pos < end; pos++ {
			var want uint64
			for n := uint(1); n <= min(end-pos, 64); n++ {
				j := pos + n - 1
				want = want<<1 | uint64(data[j>>3]>>(7-j%8)&1)
				x := Slice{cell: &c, bitStart: uint16(pos), bitEnd: uint16(pos + n)}
				y := x
				a, err := x.LoadUInt(n)
				b, err2 := y.LoadInt(n)
				signed := int64(want<<(64-n)) >> (64 - n)
				if err != nil || err2 != nil || a != want || b != signed || x != y || x.BitsLeft() != 0 {
					t.Fatalf("length=%d pos=%d width=%d got %x %d want %x %d", length, pos, n, a, b, want, signed)
				}
			}
		}
	}
}

func TestWordEndCoinsExcess(t *testing.T) {
	for pos := uint(0); pos < 8; pos++ {
		for n := uint(9); n <= 15; n++ {
			for bit := uint(0); bit < (n-8)*8; bit++ {
				var data [15]byte
				data[bit/8] = 0x80 >> (bit & 7)
				b := BeginCell().MustStoreUInt(0, pos).MustStoreUInt(uint64(n), 4).MustStoreSlice(data[:n], 8*n)
				s := b.EndCell().MustBeginParse()
				s.SkipFirst(pos, 0)
				before := *s
				if v, err := s.LoadCoins(); v != 0 || !errors.Is(err, ErrTooBigValue) || *s != before {
					t.Fatalf("offset=%d length=%d bit=%d got %d,%v", pos, n, bit, v, err)
				}
			}
		}
	}
}
