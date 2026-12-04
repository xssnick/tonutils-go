package cell

import "testing"

// referenceLoadBits reads sz bits one at a time, the way the format defines it.
func referenceLoadBits(data []byte, start, sz uint) uint64 {
	var value uint64
	for i := start; i < start+sz; i++ {
		value = value<<1 | uint64(data[i/8]>>(7-i%8)&1)
	}
	return value
}

// loadUintFast picks between a whole-word read and a byte loop by how many
// bytes the cell holds past the read position, so every width is checked at
// every bit offset of cells on both sides of that eight-byte boundary.
func TestSliceLoadUIntMatchesBitwiseReference(t *testing.T) {
	seed := uint32(0x9E3779B9)
	for length := 1; length <= 20; length++ {
		data := make([]byte, length)
		for i := range data {
			seed = seed*1664525 + 1013904223
			data[i] = byte(seed >> 24)
		}

		bits := uint(length) * 8
		cl := &Cell{data: data, bitsSz: uint16(bits)}
		for start := uint(0); start < bits; start++ {
			for sz := uint(1); sz <= 64 && start+sz <= bits; sz++ {
				want := referenceLoadBits(data, start, sz)

				// the tightest slice that still holds the value
				s := Slice{cell: cl, bitStart: uint16(start), bitEnd: uint16(start + sz)}
				got, err := s.PreloadUInt(sz)
				if err != nil {
					t.Fatalf("len=%d start=%d sz=%d: preload: %v", length, start, sz, err)
				}
				if got != want {
					t.Fatalf("len=%d start=%d sz=%d: preload = %#x, want %#x", length, start, sz, got, want)
				}
				if s.bitStart != uint16(start) {
					t.Fatalf("len=%d start=%d sz=%d: preload advanced the slice", length, start, sz)
				}

				got, err = s.LoadUInt(sz)
				if err != nil {
					t.Fatalf("len=%d start=%d sz=%d: load: %v", length, start, sz, err)
				}
				if got != want {
					t.Fatalf("len=%d start=%d sz=%d: load = %#x, want %#x", length, start, sz, got, want)
				}
				if s.bitStart != uint16(start+sz) {
					t.Fatalf("len=%d start=%d sz=%d: load left the slice at %d", length, start, sz, s.bitStart)
				}
			}
		}
	}
}
