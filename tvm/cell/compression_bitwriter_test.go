package cell

import (
	"bytes"
	"testing"
)

func TestBitWriterBulkParity(t *testing.T) {
	lengths := []int{0, 1, 2, 7, 8, 9, 31, 32, 63, 64, 65, 127, 128, 255, 256, 511, 768, 1023}
	for prefix := 0; prefix < 8; prefix++ {
		for sourceOffset := 0; sourceOffset < 8; sourceOffset++ {
			for _, bitLen := range lengths {
				data := make([]byte, (sourceOffset+bitLen+7)/8)
				for i := range data {
					data[i] = byte(i*73 + prefix*29 + sourceOffset*11 + bitLen)
				}
				span := bitSpan{data: data, bitOffset: sourceOffset, bitLen: bitLen}

				var got, want bitWriter
				for i := 0; i < prefix; i++ {
					bit := byte(i & 1)
					got.WriteBit(bit)
					want.WriteBit(bit)
				}
				got.AppendSpan(span)
				for i := 0; i < span.Len(); i++ {
					want.WriteBit(span.Bit(i))
				}

				if got.Len() != want.Len() || !bytes.Equal(got.Bytes(), want.Bytes()) {
					t.Fatalf("AppendSpan mismatch at prefix=%d source-offset=%d bits=%d: got=%08b want=%08b", prefix, sourceOffset, bitLen, got.Bytes(), want.Bytes())
				}
			}
		}
	}

	values := []uint64{0, 1, 0xA5, 0x1122334455667788, ^uint64(0)}
	for prefix := 0; prefix < 8; prefix++ {
		for width := 0; width <= 64; width++ {
			for _, value := range values {
				var got, want bitWriter
				for i := 0; i < prefix; i++ {
					got.WriteBit(1)
					want.WriteBit(1)
				}
				got.WriteUint(value, width)
				for i := width - 1; i >= 0; i-- {
					want.WriteBit(byte(value >> uint(i) & 1))
				}

				if got.Len() != want.Len() || !bytes.Equal(got.Bytes(), want.Bytes()) {
					t.Fatalf("WriteUint mismatch at prefix=%d width=%d value=%x: got=%08b want=%08b", prefix, width, value, got.Bytes(), want.Bytes())
				}
			}
		}
	}
}

func TestCompressionIntegerFields(t *testing.T) {
	for skip := 0; skip < 8; skip++ {
		for width := 0; width <= 64; width++ {
			for _, extra := range []int{0, 8} {
				size := (skip + width + 7) / 8
				for _, v := range []uint64{0, 1, 0x1122334455667788, ^uint64(0)} {
					w := bitWriter{data: make([]byte, size+extra)}
					for i := range skip {
						w.WriteBit(byte(i & 1))
					}
					w.WriteUint(v, width)
					r := newBitReader(w.data)
					r.pos = skip
					got, err := r.ReadUint(width)
					want := v & ((uint64(1) << width) - 1)
					if err != nil || got != want || r.pos != skip+width {
						t.Fatalf("offset %d width %d extra %d: %x want %x, err %v", skip, width, extra, got, want, err)
					}
					for i := skip + width; i < len(w.data)*8; i++ {
						if w.data[i/8]&(1<<(7-i%8)) != 0 {
							t.Fatal("writer touched the following field")
						}
					}
					if width > 0 {
						r.pos = skip
						r.size = skip + width - 1
						if _, err := r.ReadUint(width); err == nil || r.pos != skip {
							t.Fatal("read beyond declared end")
						}
					}
				}
			}
		}
	}
}
