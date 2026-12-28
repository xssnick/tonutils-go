package cell

import (
	"bytes"
	"testing"
)

func TestAppendBitRangeExactBuffers(t *testing.T) {
	// Compare every alignment and cell length against an independent
	// bit-by-bit reference, including tails with no lookahead byte.
	var src [132]byte
	for i := range src {
		src[i] = byte(0xb7 + i*73)
	}
	for srcBit := uint(8); srcBit < 16; srcBit++ {
		for dstBit := uint(8); dstBit < 16; dstBit++ {
			for n := uint(0); n <= 1023; n++ {
				in := src[:(srcBit+n+7)/8]
				outLen := (dstBit + n + 7) / 8
				var got, want [132]byte
				got[0] = 0xae
				got[1] = byte(0xe5 << (8 - dstBit%8))
				got[outLen] = 0x9d
				want = got
				for j := range n {
					from, to := srcBit+j, dstBit+j
					if in[from/8]&(0x80>>(from%8)) != 0 {
						want[to/8] |= 0x80 >> (to % 8)
					}
				}
				appendBitRange(got[:outLen:outLen], dstBit, in, srcBit, n)
				if !bytes.Equal(got[:], want[:]) {
					t.Fatalf("src=%d dst=%d n=%d got %x want %x", srcBit, dstBit, n, got[:outLen+1], want[:outLen+1])
				}
			}
		}
	}
}
