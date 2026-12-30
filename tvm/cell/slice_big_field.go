package cell

import (
	"encoding/binary"
	"math/big"
	"math/bits"

	"github.com/xssnick/tonutils-go/internal/bigint"
)

// readBigField decodes a 65..257-bit field. Width 257 is signed only.
// Write the digits directly into the returned allocation.
func (c *Slice) readBigField(n uint, preload, signed bool) (*big.Int, error) {
	if left := c.BitsLeft(); n > left {
		return nil, ErrNotEnoughData(int(left), int(n))
	}
	const width = bits.UintSize
	start, end := uint(c.bitStart), uint(c.bitStart)+n
	data := c.cell.data
	neg := signed && data[start/8]&(0x80>>(start&7)) != 0
	// Except for -2^256 the sign bit at width 257 is not a magnitude bit.
	if n == 257 {
		n--
		start++
	}
	// Skip a redundant 128-bit sign extension before choosing the allocation.
	if width == 64 && n == 256 {
		var fill uint64
		if neg {
			fill = ^uint64(0)
		}
		raw := data[start/8:]
		if readHighWord(raw, start&7, 64) == fill && readHighWord(raw[8:], start&7, 64) == fill {
			start += 128
			n = 128
		}
	}
	count := (n + width - 1) / width
	var dst *big.Int
	if count <= 2 {
		dst = bigint.New()
	} else {
		dst = bigint.NewWide()
	}
	words := dst.Bits()[:count]
	readMagnitude(words, data, start, n, neg)
	dst.SetBits(words)
	if neg {
		if dst.Sign() == 0 {
			dst.SetBit(dst, int(n), 1)
		}
		dst.Neg(dst)
	}
	if !preload {
		c.bitStart = uint16(end)
	}
	return dst, nil
}

// readMagnitude writes all limbs in native little-endian word order. On
// the wire, the most significant bits come first, even on unaligned reads.
func readMagnitude(out []big.Word, data []byte, start, n uint, neg bool) {
	const width = bits.UintSize
	top := (n - 1) / width
	last := n - top*width
	p := data[start/8:]
	if width == 64 && n == 256 {
		_ = out[3]
		shift := start & 7
		_ = p[31]
		a := binary.BigEndian.Uint64(p[24:])
		b := binary.BigEndian.Uint64(p[16:])
		c := binary.BigEndian.Uint64(p[8:])
		d := binary.BigEndian.Uint64(p)
		if shift != 0 {
			k := 64 - shift
			d = d<<shift | c>>k
			c = c<<shift | b>>k
			b = b<<shift | a>>k
			a = a<<shift | uint64(p[32])>>((8-shift)&7)
		}
		out[0], out[1], out[2], out[3] = big.Word(a), big.Word(b), big.Word(c), big.Word(d)
	} else {
		out[top] = big.Word(readHighWord(p, start&7, last) >> ((64 - last) & 63))
		end := start + n
		off := end & 7
		if width == 64 {
			q := data[:(end+7)/8]
			k := len(q)
			pad := (-end) & 7
			out[0] = big.Word(readLowWord(q, k, pad))
			if top > 1 {
				out[1] = big.Word(readLowWord(q, k-8, pad))
				if top > 2 {
					out[2] = big.Word(readLowWord(q, k-16, pad))
				}
			}
		} else {
			for i := uint(0); i < top; i++ {
				end -= width
				a := data[end/8:]
				v := binary.BigEndian.Uint32(a) << off
				if off != 0 {
					v |= uint32(a[4]) >> ((8 - off) & 7)
				}
				out[i] = big.Word(v)
			}
		}
	}
	if neg {
		var b uint
		if width == 64 && len(out) == 4 {
			x, k := bits.Sub(0, uint(out[0]), 0)
			out[0] = big.Word(x)
			x, k = bits.Sub(0, uint(out[1]), k)
			out[1] = big.Word(x)
			x, k = bits.Sub(0, uint(out[2]), k)
			out[2] = big.Word(x)
			x, _ = bits.Sub(0, uint(out[3]), k)
			out[3] = big.Word(x)
		} else {
			for i, z := range out {
				v, k := bits.Sub(0, uint(z), b)
				out[i] = big.Word(v)
				b = k
			}
		}
		out[top] &= ^big.Word(0) >> ((-n) & (width - 1))
	}
}

// end is the byte just after the word. A partial byte at the low
// end means that the leading bits are in the ninth byte from the end.
func readLowWord(p []byte, end int, pad uint) uint64 {
	x := binary.BigEndian.Uint64(p[end-8:])
	if pad != 0 {
		x = x>>pad | uint64(p[end-9])<<((64-pad)&63)
	}
	return x
}
