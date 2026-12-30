package cell

import (
	"slices"
	"testing"
)

func TestBOCIndexChunkOrder(t *testing.T) {
	for _, width := range []int{2, 3} {
		start := uint32(0x5210)
		if width == 3 {
			start = 0x521000
		}
		for shift := range uint(2) {
			for n := 1; n <= 37; n++ {
				data := make([]byte, n*width)
				want, got := make([]uint32, n), make([]uint32, n)
				// Include duplicates, both cache flags and a decrease at
				// every position, including the first after a chunk split.
				for bad := -1; bad < n; bad++ {
					for i := range n {
						v := start + uint32(i/2)
						if i == bad {
							v = start - 1
						}
						want[i], got[i] = v, ^uint32(0)
						raw := v<<shift | (uint32(i+1) & uint32(shift))
						for j := width - 1; j >= 0; j-- {
							data[i*width+j] = byte(raw)
							raw >>= 8
						}
					}
					last, flags := unpackBOCIndex(got, data, width, shift, start)
					if last != want[n-1] || (flags>>31 != 0) != (bad >= 0) || !slices.Equal(got, want) {
						t.Fatalf("width=%d shift=%d size=%d decrease=%d last=%d flags=%x offsets=%v", width, shift, n, bad, last, flags, got)
					}
				}
			}
		}
	}
}
