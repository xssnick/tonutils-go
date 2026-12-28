package crc16

import (
	"math/rand"
	"testing"
)

// Independent bit-wise reference. Include non-aligned subslices and all tails.
func TestXMODEMSlices(t *testing.T) {
	data := make([]byte, 1032)
	rand.New(rand.NewSource(121)).Read(data)
	for start := 0; start < 8; start++ {
		var want uint16
		for n := 0; n <= 1024; n++ {
			if got := ChecksumXMODEM(data[start : start+n]); got != want {
				t.Fatalf("offset %d len %d crc %x want %x", start, n, got, want)
			}
			want ^= uint16(data[start+n]) << 8
			for range 8 {
				if want&0x8000 != 0 {
					want = want<<1 ^ 0x1021
				} else {
					want <<= 1
				}
			}
		}
	}
}
