package cell

import (
	"errors"
	"math/big"
	"math/rand"
	"testing"
)

// bitFieldInt uses neither the cell reader nor a word-sized load.
func bitFieldInt(data []byte, start, width uint, signed bool) *big.Int {
	x := new(big.Int)
	for j := uint(0); j < width; j++ {
		bit := start + j
		x.SetBit(x, int(width-1-j), uint((data[bit/8]>>(7-bit%8))&1))
	}
	if signed && width != 0 && x.Bit(int(width-1)) != 0 {
		x.Sub(x, new(big.Int).Lsh(big.NewInt(1), width))
	}
	return x
}
func TestBigFieldBoundaries(t *testing.T) {
	r := rand.New(rand.NewSource(198))
	var reuse big.Int
	reuse.SetBit(&reuse, 256, 1)
	for width := uint(0); width <= 257; width++ {
		for shift := uint(0); shift < 8; shift++ {
			for kind := 0; kind < 5; kind++ {
				start := shift + uint(r.Intn(80))*8
				if kind == 4 {
					start = 1023 - width
				}
				end := start + width
				data := make([]byte, (end+7)/8)
				r.Read(data)
				if kind > 0 && kind < 4 {
					for j := start; j < end; j++ {
						mask := byte(0x80 >> (j & 7))
						if kind == 1 || kind == 2 && j == start {
							data[j/8] |= mask
						} else {
							data[j/8] &^= mask
						}
					}
				}
				src := Slice{cell: &Cell{data: data, bitsSz: uint16(end)}, bitStart: uint16(start), bitEnd: uint16(end)}
				done := src
				done.bitStart = uint16(end)
				want := bitFieldInt(data, start, width, true)
				a := src
				x, e := a.PreloadBigInt(width)
				if e != nil || x.Cmp(want) != 0 || a != src {
					t.Fatalf("signed preload %d at %d: %v %v", width, start, x, e)
				}
				y, e := a.LoadBigInt(width)
				if e != nil || y.Cmp(want) != 0 || a != done {
					t.Fatalf("signed load %d at %d: %v %v", width, start, y, e)
				}
				x.SetInt64(17)
				if y.Cmp(want) != 0 {
					t.Fatal("shared signed result")
				}
				if width > 256 {
					continue
				}
				want = bitFieldInt(data, start, width, false)
				a = src
				x, e = a.PreloadBigUInt(width)
				if e != nil || x.Cmp(want) != 0 || a != src {
					t.Fatalf("unsigned preload %d at %d: %v %v", width, start, x, e)
				}
				y, e = a.LoadBigUInt(width)
				if e != nil || y.Cmp(want) != 0 || a != done {
					t.Fatalf("unsigned load %d at %d: %v %v", width, start, y, e)
				}
				x.Neg(x)
				if y.Cmp(want) != 0 {
					t.Fatal("shared unsigned result")
				}
				reuse.SetInt64(-123)
				a = src
				if e = a.PreloadBigUIntInto(&reuse, width); e != nil || reuse.Cmp(want) != 0 || a != src {
					t.Fatal("reuse preload", width, start, e)
				}
				var fresh big.Int
				if e = a.LoadBigUIntInto(&fresh, width); e != nil || fresh.Cmp(want) != 0 || a != done {
					t.Fatal("fresh load", width, start, e)
				}
				if width > 0 {
					a = src
					a.bitEnd--
					before := a
					reuse.SetInt64(-123)
					if e = a.LoadBigUIntInto(&reuse, width); !IsNotEnoughDataError(e) || a != before || reuse.Int64() != -123 {
						t.Fatal("short load", width, start, e)
					}
					if x, e = a.LoadBigInt(width); !IsNotEnoughDataError(e) || x != nil || a != before {
						t.Fatal("short signed load", width, start, e)
					}
				}
			}
		}
	}
	var empty Slice
	if _, e := empty.LoadBigUInt(257); !errors.Is(e, ErrTooBigSize) {
		t.Fatal(e)
	}
	if _, e := empty.LoadBigInt(258); !errors.Is(e, ErrTooBigSize) {
		t.Fatal(e)
	}
}
