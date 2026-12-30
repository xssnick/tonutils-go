package cell

import (
	"math/rand"
	"testing"
)

func TestCommonWideBitsEnds(t *testing.T) {
	r := rand.New(rand.NewSource(439))
	var data [128]byte
	for _, a := range []uint{0, 1, 7, 9, 13, 63, 127, 257, 339} {
		for _, b := range []uint{0, 1, 2, 7, 12, 16, 30, 255, 343} {
			for _, n := range []uint{64, 65, 71, 112, 113, 168, 169, 223, 224, 225, 256, 337, 352, 768, 1023 - max(a, b)} {
				if max(a, b)+n > 1023 {
					continue
				}
				r.Read(data[:])
				makeBits := func(start uint, ones bool) []byte {
					var w Builder
					for i := uint(0); i < start; i++ {
						w.MustStoreBoolBit(ones)
					}
					w.MustStoreSlice(data[:], n)
					p := w.dataSlice()
					if end := (start + n) % 8; end != 0 && ones {
						p[len(p)-1] |= 0xff >> end
					}
					return p[:len(p):len(p)]
				}
				x, y := makeBits(a, false), makeBits(b, true)
				for _, pos := range []uint{n, 0, 55, 56, 111, 112, 167, 168, n / 2, n - 1} {
					if pos > n {
						continue
					}
					idx := b + pos
					if pos < n {
						y[idx/8] ^= 0x80 >> (idx % 8)
					}
					left := Slice{cell: &Cell{data: x, bitsSz: uint16(a + n)}, bitStart: uint16(a), bitEnd: uint16(a + n)}
					right := Slice{cell: &Cell{data: y, bitsSz: uint16(b + n)}, bitStart: uint16(b), bitEnd: uint16(b + n)}
					want := 0
					if pos < n {
						want = int((x[(a+pos)/8]>>(7-((a+pos)&7)))&1)*2 - 1
					}
					if left.LexCompare(&right) != want || right.LexCompare(&left) != -want {
						t.Fatalf("offsets %d,%d n=%d diff=%d lex order want %d", a, b, n, pos, want)
					}
					right.bitEnd--
					if pos >= n-1 {
						want = 1
					}
					if left.LexCompare(&right) != want || right.LexCompare(&left) != -want {
						t.Fatalf("offsets %d,%d n=%d diff=%d shortened order want %d", a, b, n, pos, want)
					}
					if wideBitsMatch(x, y, a, b, n) != (pos == n) || wideBitsMatch(y, x, b, a, n) != (pos == n) {
						t.Fatalf("offsets %d,%d n=%d diff=%d equality", a, b, n, pos)
					}
					if p, q := commonWideBits(x, y, a, b, n), commonWideBits(y, x, b, a, n); p != pos || q != pos {
						t.Fatalf("offsets %d,%d n=%d diff=%d got %d,%d", a, b, n, pos, p, q)
					}
					if pos < n {
						y[idx/8] ^= 0x80 >> (idx % 8)
					}
				}
			}
		}
	}
}

func TestLexShiftedWindows(t *testing.T) {
	var data [17]byte
	for i := range data {
		data[i] = byte(0xc3 + i*53)
	}
	for _, a := range []uint{0, 1, 3, 7, 10} {
		for _, b := range []uint{0, 2, 4, 5, 6, 11} {
			for n := uint(0); n <= 129; n++ {
				var x, y Builder
				for i := uint(0); i < a; i++ {
					x.MustStoreBoolBit(false)
				}
				x.MustStoreSlice(data[:], n)
				for i := uint(0); i < b; i++ {
					y.MustStoreBoolBit(true)
				}
				y.MustStoreSlice(data[:], n)
				if n > 0 {
					y.MustStoreBoolBit(true)
				}
				left, right := x.EndCell().MustBeginParse(), y.EndCell().MustBeginParse()
				if err := left.SkipBits(a); err != nil {
					t.Fatal(err)
				}
				if err := right.SkipBits(b); err != nil {
					t.Fatal(err)
				}
				want := 0
				if n != 0 {
					want = -1
				}
				if left.LexCompare(right) != want || right.LexCompare(left) != -want {
					t.Fatalf("offsets %d,%d n=%d order with extension", a, b, n)
				}
				right.bitEnd = uint16(b + n)
				if left.LexCompare(right) != 0 || right.LexCompare(left) != 0 {
					t.Fatalf("offsets %d,%d n=%d order with padding", a, b, n)
				}
				if n == 0 {
					continue
				}
				for _, at := range []uint{0, n / 2, n - 1, min(n-1, 55), min(n-1, 56), min(n-1, 63), min(n-1, 64)} {
					z := y
					z.data[(b+at)>>3] ^= 0x80 >> ((b + at) & 7)
					other := z.EndCell().MustBeginParse()
					if err := other.SkipBits(b); err != nil {
						t.Fatal(err)
					}
					other.bitEnd = uint16(b + n)
					sign := int((data[at/8]>>(7-(at&7)))&1)*2 - 1
					if left.LexCompare(other) != sign || other.LexCompare(left) != -sign {
						t.Fatalf("offsets %d,%d n=%d diff=%d", a, b, n, at)
					}
				}
			}
		}
	}
}
