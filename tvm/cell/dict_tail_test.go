package cell

import (
	"bytes"
	"testing"
)

func TestFillDictKeyTailBoundaries(t *testing.T) {
	for _, width := range []uint{72, 80, 112, 120, 128, 168, 176, 224, 232, 240, 256, 352, 768, 1016} {
		for pos := uint(0); pos <= min(width-72, 39); pos++ {
			for start := uint(0); start <= min(24, 1023-width+pos); start++ {
				data := make([]byte, (width-pos+start+7)/8)
				dst := make([]byte, width/8)
				for i := range data {
					data[i] = byte(181*i + 39)
				}
				for i := range dst {
					dst[i] = 0x55
				}
				if pos%8 != 0 {
					dst[pos/8] &= 0xff << (8 - pos%8)
				}
				expect := bytes.Clone(dst)
				for i := pos; i < width; i++ {
					bit := start + i - pos
					mask := byte(0x80) >> (i % 8)
					expect[i/8] &= ^mask
					if data[bit/8]&(0x80>>(bit%8)) != 0 {
						expect[i/8] |= mask
					}
				}
				fillDictKeyTail(dst, pos, data, start)
				if !bytes.Equal(dst, expect) {
					t.Fatalf("width=%d start=%d pos=%d", width, start, pos)
				}
			}
		}
	}
}

// Check both a tightly packed label and a label followed immediately by
// nonzero value bits. A key must hide those bits and any old sibling.
func TestFillDictKeyTailPartial(t *testing.T) {
	var data [maxCellDataBytes]byte
	for i := range data {
		data[i] = byte(177*i + 51)
	}
	for n := uint(72); n <= maxDictKeyBits; n++ {
		for pos := uint(0); pos < 8 && pos+n <= maxDictKeyBits; pos++ {
			width := pos + n
			end := (width + 7) / 8
			for start := uint(0); start < 8 && start+n <= maxDictKeyBits; start++ {
				var want [maxCellDataBytes]byte
				high := byte(0xb5) & (0xff << (8 - pos))
				want[0] = high
				for i := uint(0); i < n; i++ {
					bit := data[(start+i)/8] >> (7 - (start+i)%8) & 1
					want[(pos+i)/8] |= bit << (7 - (pos+i)%8)
				}
				for _, k := range []uint{(start + n + 7) / 8, maxCellDataBytes} {
					var dst [maxCellDataBytes + 1]byte
					for i := range dst {
						dst[i] = 0x5a
					}
					if pos != 0 {
						dst[0] = high
					}
					writeDictKeyTail(dst[:end:end], width, pos, data[:k:k], start)
					if !bytes.Equal(dst[:end], want[:end]) || dst[end] != 0x5a {
						t.Fatalf("bits=%d pos=%d start=%d input=%d", n, pos, start, k)
					}
				}
			}
		}
	}
}

func TestResidentEdgeAllShortHeaders(t *testing.T) {
	for b := 0; b < 128; b++ {
		for size := uint(2); size <= 16; size++ {
			for n := uint(0); n <= 12; n++ {
				for _, refs := range []int{0, 1, 2, 3} {
					data := []byte{byte(b), 0x51}
					c := Cell{data: data[:(size+7)/8], bitsSz: uint16(size), flags: byte(refs << cellFlagRefsNumShift)}
					length, end, valid := dictLabelBounds(c.data, size, n)
					for _, aug := range []bool{false, true} {
						expected := valid && (length == n || refs == 2 && end == size || aug && refs >= 2)
						a, e, ok := plainDictEdge(&c, n, aug)
						if ok != expected || ok && (a != length || e != end) {
							t.Fatalf("first=%02x bits=%d left=%d refs=%d aug=%v got %d,%d,%v want %d,%d,%v", b, size, n, refs, aug, a, e, ok, length, end, expected)
						}
					}
				}
			}
		}
	}
}
