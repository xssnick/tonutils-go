package cell

import (
	"math/bits"
	"testing"
)

func TestAlignedDiffEdgeTails(t *testing.T) {
	// In the last byte, bits following a label belong to the value.
	// Changing just those bits keeps the same edge. Changing the first
	// or last label bit must send the pair to the general parser.
	var key [125]byte
	for n := uint(1); n <= 1000; n++ {
		length := uint(bits.Len(n))
		label := func(value uint64) *Cell {
			return BeginCell().MustStoreUInt(0b10, 2).MustStoreUInt(uint64(n), length).
				MustStoreSlice(key[:], n).MustStoreUInt(value, 8).EndCell()
		}
		a := label(0)
		b := label(255)
		size, end, ok := alignedDiffEdge(a, b, n, false, false)
		if !ok || size != n || end != n+length+2 {
			t.Fatalf("same label, %d bits: got %d %d %v", n, size, end, ok)
		}
		for _, at := range []uint{0, n / 2, n - 1} {
			key[at/8] = 0x80 >> (at & 7)
			c := label(0)
			key[at/8] = 0
			if _, _, ok = alignedDiffEdge(a, c, n, true, false); ok {
				t.Fatalf("different labels, %d bits: bit %d", n, at)
			}
		}
	}
}
