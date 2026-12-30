package cell

import "encoding/binary"

// shiftFewBytes copies one to seven bytes. Read the entire source
// before storing to permit shifting in place.
func shiftFewBytes(dst, src []byte, shift uint) {
	n := len(dst)
	var v uint64
	if len(src) >= 8 {
		v = binary.BigEndian.Uint64(src)
	} else {
		v = loadShortWord(src)
	}
	v <<= shift
	switch {
	case n >= 4:
		binary.BigEndian.PutUint32(dst, uint32(v>>32))
		binary.BigEndian.PutUint32(dst[n-4:], uint32(v>>uint((8-n)*8)))
	case n >= 2:
		binary.BigEndian.PutUint16(dst, uint16(v>>48))
		dst[n-1] = byte(v >> uint((8-n)*8))
	default:
		dst[0] = byte(v >> 56)
	}
}

// shiftedFull reads one word with a bit offset in 0..7.
// The caller guarantees that all nine bytes are present.
func shiftedFull(p []byte, s uint) uint64 {
	_ = p[8]
	return binary.BigEndian.Uint64(p)<<(s&7) | uint64(p[8])>>(8-s)
}

// shiftBytes copies an unaligned window into at least eight bytes.
// dst covers exactly n bits rounded up to a whole byte. The shift is 1..7.
// Save the last word before the loop to allow the last two stores to
// overlap. The last source byte can be partial.
func shiftBytes(dst, src []byte, shift, n uint) {
	end := len(dst) - 8
	tail := dst[end:]
	last := binary.BigEndian.Uint64(src[end:]) << (shift & 7)
	if len(src) > len(dst) {
		last |= uint64(src[len(dst)]) >> ((8 - shift) & 7)
	}
	if &dst[0] == &src[0] {
		for len(dst) > 8 {
			binary.BigEndian.PutUint64(dst, shiftedFull(src, shift))
			dst, src = dst[8:], src[8:]
		}
	} else {
		// Only seven bytes of a shifted word are complete. The
		// next word overwrites its eighth byte, saving a second
		// source load. In-place shifts above need the full word.
		for len(dst) >= 29 {
			_ = src[28]
			binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(src)<<(shift&7))
			binary.BigEndian.PutUint64(dst[7:], binary.BigEndian.Uint64(src[7:])<<(shift&7))
			binary.BigEndian.PutUint64(dst[14:], binary.BigEndian.Uint64(src[14:])<<(shift&7))
			binary.BigEndian.PutUint64(dst[21:], binary.BigEndian.Uint64(src[21:])<<(shift&7))
			dst, src = dst[28:], src[28:]
		}
		for len(dst) > 8 {
			binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(src)<<(shift&7))
			dst, src = dst[7:], src[7:]
		}
	}
	binary.BigEndian.PutUint64(tail, last&(^uint64(0)<<(-n&7)))
}
