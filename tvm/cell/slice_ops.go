package cell

import (
	"bytes"
	"cmp"
	"encoding/binary"
	mathbits "math/bits"
)

func (c *Slice) PeekRefCellAt(i int) (*Cell, error) {
	return c.peekRefCellAt(i)
}

// PeekRefCellAtWithTrace returns the immutable referenced cell together with its
// effective trace without allocating a traced Cell wrapper. The returned Cell
// must be parsed with BeginParseIntoWithTrace when the trace is to be carried
// into the next traversal step.
func (c *Slice) PeekRefCellAtWithTrace(i int) (*Cell, *Trace, error) {
	return c.refAndTraceAt(i)
}

func (c *Slice) bitAt(offset uint) byte {
	abs := uint(c.bitStart) + offset
	return (c.cell.data[abs/8] >> (7 - (abs % 8))) & 1
}

func (c *Slice) OnlyFirst(bits uint, refs int) bool {
	if refs < 0 || c.BitsLeft() < bits || c.RefsNum() < refs {
		return false
	}
	c.bitEnd = c.bitStart + uint16(bits)
	c.refEnd = c.refStart + uint8(refs)
	return true
}

func (c *Slice) SkipFirst(bits uint, refs int) bool {
	if refs < 0 || c.BitsLeft() < bits || c.RefsNum() < refs {
		return false
	}
	c.bitStart += uint16(bits)
	c.refStart += uint8(refs)
	return true
}

func (c *Slice) OnlyLast(bits uint, refs int) bool {
	if refs < 0 || c.BitsLeft() < bits || c.RefsNum() < refs {
		return false
	}
	c.bitStart = c.bitEnd - uint16(bits)
	c.refStart = c.refEnd - uint8(refs)
	return true
}

func (c *Slice) SkipLast(bits uint, refs int) bool {
	if refs < 0 || c.BitsLeft() < bits || c.RefsNum() < refs {
		return false
	}
	c.bitEnd -= uint16(bits)
	c.refEnd -= uint8(refs)
	return true
}

func (c *Slice) Subslice(offsetBits uint, offsetRefs int, bits uint, refs int) (*Slice, error) {
	cp := new(Slice)
	if err := c.SubsliceInto(cp, offsetBits, offsetRefs, bits, refs); err != nil {
		return nil, err
	}
	return cp, nil
}

// SubsliceInto stores a bounded view of c in dst without allocating or
// changing c.
func (c *Slice) SubsliceInto(dst *Slice, offsetBits uint, offsetRefs int, bits uint, refs int) error {
	next := *c
	if !next.SkipFirst(offsetBits, offsetRefs) {
		return ErrNotEnoughData(int(c.BitsLeft()), int(offsetBits+bits))
	}
	if !next.OnlyFirst(bits, refs) {
		return ErrNotEnoughData(int(c.BitsLeft()), int(offsetBits+bits))
	}
	*dst = next
	return nil
}

func (c *Slice) HasPrefix(prefix *Slice) bool {
	if prefix == nil {
		return true
	}
	return prefix.IsPrefixOf(c)
}

func (c *Slice) bitsEqualAt(other *Slice, offset, otherOffset, bits uint) bool {
	start := uint(c.bitStart) + offset
	otherStart := uint(other.bitStart) + otherOffset
	if start%8 == otherStart%8 {
		return bitsEqualSameOffset(
			c.cell.data[start/8:],
			other.cell.data[otherStart/8:],
			start%8,
			bits,
		)
	}

	if bits == 0 {
		return true
	}
	if bits <= 64 {
		diff := dictDataWord(c.cell.data, start) ^ dictDataWord(other.cell.data, otherStart)
		return diff>>(64-bits) == 0
	}

	return wideBitsMatch(c.cell.data, other.cell.data, start, otherStart, bits)
}

// A pair of potentially unaligned 56-bit windows fits into two
// full words. Rotate the first to the second word's bit position,
// then discard the leading and trailing bits outside the windows.
func dictWindowDiff(a, b []byte, rotate int, mask uint64) uint64 {
	return (mathbits.RotateLeft64(binary.BigEndian.Uint64(a), rotate) ^ binary.BigEndian.Uint64(b)) & mask
}

// Rotate the left input to the bit alignment of the right one. Skip
// the padding on both sides of each 56-bit window. Both ranges must
// contain at least 64 bits. All reads end within their source slices.
func wideBitsMatch(a, b []byte, start, otherStart, n uint) bool {
	x, y := a[start/8:], b[otherStart/8:]
	shift := otherStart & 7
	rotate := int(start&7) - int(shift)
	mask := uint64(0xffffffffffffff00) >> shift
	left := n
	for left > 224 {
		_ = x[28]
		_ = y[28]
		if dictWindowDiff(x, y, rotate, mask) != 0 {
			return false
		}
		if dictWindowDiff(x[7:], y[7:], rotate, mask) != 0 {
			return false
		}
		if dictWindowDiff(x[14:], y[14:], rotate, mask) != 0 {
			return false
		}
		if dictWindowDiff(x[21:], y[21:], rotate, mask) != 0 {
			return false
		}
		x, y = x[28:], y[28:]
		left -= 224
	}
	for left > 56 {
		_ = x[7]
		_ = y[7]
		if dictWindowDiff(x, y, rotate, mask) != 0 {
			return false
		}
		x, y = x[7:], y[7:]
		left -= 56
	}
	// The last 56-bit window can overlap a prefix that already matched.
	endA, endB := start+n, otherStart+n
	la := binary.BigEndian.Uint64(a[(endA-57)/8:]) >> (-endA & 7)
	lb := binary.BigEndian.Uint64(b[(endB-57)/8:]) >> (-endB & 7)
	return (la^lb)<<8 == 0
}

// commonWideBits compares two ranges of at least 64 bits each.
func commonWideBits(a, b []byte, start, otherStart, n uint) uint {
	x, y := a[start/8:], b[otherStart/8:]
	shift := otherStart & 7
	rotate := int(start&7) - int(shift)
	mask := uint64(0xffffffffffffff00) >> shift
	left := n
	for left > 224 {
		_ = x[28]
		_ = y[28]
		if diff := dictWindowDiff(x, y, rotate, mask); diff != 0 {
			return n - left + uint(mathbits.LeadingZeros64(diff<<shift))
		}
		if diff := dictWindowDiff(x[7:], y[7:], rotate, mask); diff != 0 {
			return n - left + 56 + uint(mathbits.LeadingZeros64(diff<<shift))
		}
		if diff := dictWindowDiff(x[14:], y[14:], rotate, mask); diff != 0 {
			return n - left + 112 + uint(mathbits.LeadingZeros64(diff<<shift))
		}
		if diff := dictWindowDiff(x[21:], y[21:], rotate, mask); diff != 0 {
			return n - left + 168 + uint(mathbits.LeadingZeros64(diff<<shift))
		}
		x, y = x[28:], y[28:]
		left -= 224
	}
	for left > 56 {
		_ = x[7]
		_ = y[7]
		if diff := dictWindowDiff(x, y, rotate, mask); diff != 0 {
			return n - left + uint(mathbits.LeadingZeros64(diff<<shift))
		}
		x, y = x[7:], y[7:]
		left -= 56
	}
	// The last 56-bit window can overlap a prefix that already matched.
	endA, endB := start+n, otherStart+n
	la := binary.BigEndian.Uint64(a[(endA-57)/8:]) >> (-endA & 7)
	lb := binary.BigEndian.Uint64(b[(endB-57)/8:]) >> (-endB & 7)
	return n - 56 + uint(mathbits.LeadingZeros64((la^lb)<<8|0x80))
}

func bitsEqualSameOffset(left, right []byte, offset, bits uint) bool {
	if bits == 0 {
		return true
	}

	if offset != 0 {
		headBits := min(bits, 8-offset)
		mask := byte(0xFF>>offset) & byte(0xFF<<(8-offset-headBits))
		if left[0]&mask != right[0]&mask {
			return false
		}

		bits -= headBits
		if bits == 0 {
			return true
		}
		left = left[1:]
		right = right[1:]
	}

	wholeBytes := bits / 8
	if !bytes.Equal(left[:wholeBytes], right[:wholeBytes]) {
		return false
	}

	tailBits := bits % 8
	if tailBits == 0 {
		return true
	}
	mask := byte(0xFF << (8 - tailBits))
	return left[wholeBytes]&mask == right[wholeBytes]&mask
}

func (c *Slice) LexCompare(other *Slice) int {
	if other == nil {
		if c.BitsLeft() == 0 {
			return 0
		}
		return 1
	}

	left := c.BitsLeft()
	right := other.BitsLeft()
	limit := min(left, right)
	if limit > 56 {
		if (c.bitStart|other.bitStart)&7 == 0 && limit%8 == 0 {
			x := c.cell.data[uint(c.bitStart)/8:]
			y := other.cell.data[uint(other.bitStart)/8:]
			if result := bytes.Compare(x[:limit/8], y[:limit/8]); result != 0 {
				return result
			}
			return cmp.Compare(left, right)
		}
		if limit <= 112 {
			// The last 56 bits overlap the first word. Compare the shared
			// part twice rather than computing the first differing position.
			l, r := uint(c.bitStart), uint(other.bitStart)
			a := binary.BigEndian.Uint64(c.cell.data[l/8:]) << (l & 7)
			b := binary.BigEndian.Uint64(other.cell.data[r/8:]) << (r & 7)
			if (a^b)>>8 != 0 {
				return cmp.Compare(a, b)
			}
			le, re := l+limit, r+limit
			last := binary.BigEndian.Uint64(c.cell.data[(le-57)/8:]) >> ((-le) & 7) << 8
			otherLast := binary.BigEndian.Uint64(other.cell.data[(re-57)/8:]) >> ((-re) & 7) << 8
			if last != otherLast {
				return cmp.Compare(last, otherLast)
			}
			return cmp.Compare(left, right)
		}
		compared := commonWideBits(c.cell.data, other.cell.data, uint(c.bitStart), uint(other.bitStart), limit)
		if compared != limit {
			return int(c.bitAt(compared))*2 - 1
		}
		return cmp.Compare(left, right)
	}
	// The first differing bit in a big-endian word determines the order.
	if limit != 0 {
		x := dictDataWord(c.cell.data, uint(c.bitStart)) >> ((-limit) & 63)
		y := dictDataWord(other.cell.data, uint(other.bitStart)) >> ((-limit) & 63)
		if x != y {
			return cmp.Compare(x, y)
		}
	}
	return cmp.Compare(left, right)
}

func (c *Slice) BitsEqual(other *Slice) bool {
	if other == nil {
		return false
	}
	bits := c.BitsLeft()
	if bits != other.BitsLeft() {
		return false
	}
	if bits > 64 && (c.bitStart^other.bitStart)&7 != 0 {
		return wideBitsMatch(c.cell.data, other.cell.data, uint(c.bitStart), uint(other.bitStart), bits)
	}
	return c.bitsEqualAt(other, 0, 0, bits)
}

func (c *Slice) IsPrefixOf(other *Slice) bool {
	bits := c.BitsLeft()
	if other == nil || bits > other.BitsLeft() {
		return false
	}
	return c.bitsEqualAt(other, 0, 0, bits)
}

func (c *Slice) IsProperPrefixOf(other *Slice) bool {
	if other == nil {
		return false
	}
	bits := c.BitsLeft()
	return bits < other.BitsLeft() && c.bitsEqualAt(other, 0, 0, bits)
}

func (c *Slice) IsSuffixOf(other *Slice) bool {
	bits := c.BitsLeft()
	if other == nil || bits > other.BitsLeft() {
		return false
	}
	return c.bitsEqualAt(other, 0, other.BitsLeft()-bits, bits)
}

func (c *Slice) IsProperSuffixOf(other *Slice) bool {
	if other == nil {
		return false
	}
	bits := c.BitsLeft()
	otherBits := other.BitsLeft()
	return bits < otherBits && c.bitsEqualAt(other, 0, otherBits-bits, bits)
}

func (c *Slice) CountLeading(bit bool) int {
	bits := c.BitsLeft()
	if bits == 0 {
		return 0
	}

	for done := uint(0); done < bits; {
		chunk := min(uint(64), bits-done)
		v, err := preloadSliceUIntAt(c, done, chunk)
		if err != nil {
			return int(done)
		}
		want := sameBitsValue(bit, chunk)
		if v != want {
			// first mismatching bit within the chunk window
			return int(done) + mathbits.LeadingZeros64((v^want)<<(64-chunk))
		}
		done += chunk
	}
	return int(bits)
}

func (c *Slice) CountTrailing(bit bool) int {
	bits := c.BitsLeft()
	if bits == 0 {
		return 0
	}

	for done := uint(0); done < bits; {
		chunk := min(uint(64), bits-done)
		v, err := preloadSliceUIntAt(c, bits-done-chunk, chunk)
		if err != nil {
			return int(done)
		}
		want := sameBitsValue(bit, chunk)
		if v != want {
			// last mismatching bit is the lowest xor bit of the chunk
			return int(done) + mathbits.TrailingZeros64(v^want)
		}
		done += chunk
	}
	return int(bits)
}

func (c *Slice) RemoveTrailing() int {
	bits := c.BitsLeft()
	if bits == 0 {
		return 0
	}

	trailing := c.CountTrailing(false)
	if trailing >= int(bits) {
		c.bitEnd -= uint16(trailing)
		return trailing
	}

	c.bitEnd -= uint16(trailing + 1)
	return trailing + 1
}

func (c *Slice) Depth() uint16 {
	var depth uint16
	refs := c.RefsNum()
	for i := 0; i < refs; i++ {
		childDepth := c.boundaryRefCellAt(i).Depth() + 1
		if childDepth > depth {
			depth = childDepth
		}
	}
	return depth
}
