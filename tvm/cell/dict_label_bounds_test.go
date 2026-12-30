package cell

import (
	"fmt"
	"testing"
)

// Include valid encodings with nonzero unused bits, a truncated header or
// payload, and the long unary form that does not fit the two-byte decoder.
func TestDictLabelCursorEquivalence(t *testing.T) {
	var data [128]byte
	c := Cell{data: data[:]}
	check := func(width uint, start, end uint16) {
		c.bitsSz = end
		c.data = data[:(end+7)/8]
		a := Slice{cell: &c, bitStart: start, bitEnd: end, refStart: 1, refEnd: 2}
		b, skip := a, a
		n, v, err := readLabelView(width, &a)
		m, w, orig := readLabelViewSlow(width, &b)
		skipped, skipErr := skipDictLabel(width, &skip)
		if skipped != m || skip != b || (orig != nil || skipErr != nil) && fmt.Sprint(orig) != fmt.Sprint(skipErr) {
			t.Fatalf("skip prefix %x width %d range [%d,%d) length %d/%d cursor %d/%d errors %v/%v", data[:3], width, start, end, skipped, m, skip.bitStart, b.bitStart, skipErr, orig)
		}
		if n != m || v != w || a != b || (err != nil || orig != nil) && fmt.Sprint(err) != fmt.Sprint(orig) {
			t.Fatalf("prefix %x width %d range [%d,%d) length %d/%d cursor %d/%d errors %v/%v", data[:2], width, start, end, n, m, a.bitStart, b.bitStart, err, orig)
		}
	}
	for i := 0; i <= 0xffff; i++ {
		data[0], data[1] = byte(i>>8), byte(i)
		check(256, 0, 1023)
		check(uint(i%1024), 0, uint16(i%37))
		data[2] = byte(i >> 2)
		check(uint(i%1024), uint16(i&7), uint16(32+(i%992)))
	}
	for _, width := range []uint{0, 1, 7, 8, 15, 16, 63, 64, 255, 256, 511, 512, 1023, 1024, 32768} {
		for _, h := range []byte{0, 0x40, 0x7f, 0x80, 0x81, 0xba, 0xc0, 0xdc, 0xe0, 0xff} {
			data[0] = h
			for end := uint16(0); end < 35; end++ {
				check(width, 0, end)
				if end != 0 {
					check(width, 1, end)
				}
			}
		}
	}
}
