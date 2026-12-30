package cell

import (
	"math/rand"
	"testing"
)

func TestWideUnalignedEqualityTail(t *testing.T) {
	r := rand.New(rand.NewSource(827))
	for n := uint(0); n <= 1016; n++ {
		var v [128]byte
		r.Read(v[:])
		for offset := uint(0); offset < 8; offset++ {
			off2 := (offset + n*3) % 8
			a, b := Builder{}, Builder{}
			a.MustStoreUInt(0, offset).MustStoreSlice(v[:], n)
			b.MustStoreUInt(0, off2).MustStoreSlice(v[:], n)
			ac, bc := Cell{data: a.dataSlice()}, Cell{data: b.dataSlice()}
			av, bv := Slice{cell: &ac, bitStart: uint16(offset), bitEnd: uint16(n + offset)}, Slice{cell: &bc, bitStart: uint16(off2), bitEnd: uint16(n + off2)}
			if !av.bitsEqualAt(&bv, 0, 0, n) {
				t.Fatalf("equal n %d offsets %d %d", n, offset, off2)
			}
			if n == 0 {
				continue
			}
			for _, pos := range []uint{0, n / 2, n - 1, uint(r.Intn(int(n)))} {
				bit := off2 + pos
				mask := byte(0x80) >> (bit % 8)
				bc.data[bit/8] ^= mask
				if av.bitsEqualAt(&bv, 0, 0, n) {
					t.Fatalf("missed bit %d n %d offsets %d %d", pos, n, offset, off2)
				}
				bc.data[bit/8] ^= mask
			}
		}
	}
}
