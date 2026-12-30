package cell

import "testing"

// Extend TestWindowCopyBounds to an overlapping destination before the
// source, and check the shared store helper with the same borrowed data.
func TestWindowAdvanceBounds(t *testing.T) {
	var seed [128]byte
	for i := range seed {
		seed[i] = byte(i*113 + i*i*7 + 0xd9)
	}
	for _, gap := range []uint{0, 1, 7} {
		for shift := uint(1); shift <= 7; shift++ {
			start := 8*gap + shift
			for _, size := range []uint{3, 4, 5, 6, 7, 8, 9, 15, 16, 22, 23, 29, 30, 31, 32, 33, 50, 51, 91, 119} {
				// Include both sides of the extra source byte boundary.
				for pad := uint(0); pad < 8; pad++ {
					n := size*8 - pad
					end := (start + n + 7) / 8
					want := seed
					clear(want[:size])
					copyWindowReference(want[:], 0, seed[:], start, n)
					buf := seed
					c := Cell{data: buf[:end:end], bitsSz: uint16(start + n)}
					s := Slice{cell: &c, bitStart: uint16(start), bitEnd: c.bitsSz}
					if err := s.LoadSliceInto(buf[:size:size], n); err != nil || s.BitsLeft() != 0 || buf != want {
						t.Fatalf("read gap=%d shift=%d n=%d err=%v", gap, shift, n, err)
					}
					if size >= 8 {
						buf = seed
						shiftBytes(buf[:size:size], buf[gap:end:end], shift, n)
						if buf != want {
							t.Fatalf("shift gap=%d shift=%d n=%d", gap, shift, n)
						}
					}
				}
			}
		}
	}
}
