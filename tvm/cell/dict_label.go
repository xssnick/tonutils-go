package cell

import (
	"encoding/binary"
	"math/bits"
)

func dictLabelSizeBits(maxLen uint) uint {
	return uint(bits.Len(maxLen))
}

// loadUnaryLength consumes the hml_short unary length (n ones then a zero)
// in chunks instead of bit-by-bit reads. Real labels are almost always short,
// so the first probe reads just one byte before falling back to wide chunks.
func loadUnaryLength(loader *Slice) (uint, error) {
	// dense trees mostly have zero-length labels: a single zero bit
	first, err := loader.LoadUInt(1)
	if err != nil {
		return 0, err
	}
	if first == 0 {
		return 0, nil
	}

	ln := uint(1)
	chunkSize := uint(8)
	for {
		chunk := min(chunkSize, loader.BitsLeft())
		if chunk == 0 {
			return 0, ErrNotEnoughData(0, 1)
		}
		v, err := loader.loadUintFast(chunk, true)
		if err != nil {
			return 0, err
		}

		ones := uint(bits.LeadingZeros64(^(v << (64 - chunk))))
		if ones < chunk {
			// terminating zero found within this chunk
			if err = loader.SkipBits(ones + 1); err != nil {
				return 0, err
			}
			return ln + ones, nil
		}
		if err = loader.SkipBits(chunk); err != nil {
			return 0, err
		}
		ln += chunk
		chunkSize = 64
	}
}

// dictDataWord returns the 64 bits of data starting at bit; bits past the end
// of data read as zero. Callers bound every bit they use by the cell's bit size
// themselves, since the last data byte may carry bits beyond it. It is kept
// within the inlining budget, since the lookup walk decodes label headers with
// it at every node that is not an empty-label fork.
func dictDataWord(data []byte, bit uint) uint64 {
	data = data[bit/8:]
	var word uint64
	if len(data) >= 8 {
		word = binary.BigEndian.Uint64(data)
	} else if len(data) != 0 {
		word = loadShortWord(data)
	}

	if shift := bit % 8; shift != 0 {
		word <<= shift
		if len(data) > 8 {
			word |= uint64(data[8]) >> (8 - shift)
		}
	}
	return word
}

// dictValueOffset skips a label when a walk needs only its length and
// the payload position. Ordinary, untraced nodes have no load side effects.
// A truncated or unsupported header must go to the usual parser, which
// preserves the exact error and handles longer unary runs.
func dictValueOffset(c *Cell, remaining uint) (length, end uint, ok bool) {
	if c.flags&(cellFlagLazy|cellFlagSpecial) != 0 || c.bitsSz < 2 || remaining > maxDictKeyBits {
		return 0, 0, false
	}
	if meta := c.meta; meta != nil && (meta.trace != nil || meta.viewLevel != 0) {
		return 0, 0, false
	}
	return dictLabelBounds(c.data, uint(c.bitsSz), remaining)
}

// dictLabelBounds decodes one byte-aligned HmLabel. The two fixed-width
// headers fit in 13 bits for every supported key size. False asks the caller
// to use the bit reader, including for long unary labels and truncated data.
func dictLabelBounds(data []byte, size, remaining uint) (length, end uint, ok bool) {
	if size < 2 {
		return 0, 0, false
	}
	var head uint16
	if len(data) >= 2 {
		head = binary.BigEndian.Uint16(data)
	} else {
		head = uint16(data[0]) << 8
	}
	if head < 0x4000 {
		return 0, 2, true
	}
	if remaining > maxDictKeyBits || head == 0x7fff {
		return 0, 0, false
	}
	length, end = dictLabelFields(head, remaining)
	return length, end, length <= remaining && end <= size
}

// The two fixed-width headers fit in 13 bits. Discard any tail beyond
// the declared width. An unaligned header can use a third byte.
func dictLabelAt(data []byte, shift, size, remaining uint) (length, end uint, ok bool) {
	if size < 2 {
		return 0, 0, false
	}
	head := dictLabelHead(data, shift)
	if head < 0x4000 {
		return 0, 2, true
	}
	if remaining > maxDictKeyBits || head == 0x7fff {
		return 0, 0, false
	}
	length, end = dictLabelFields(head, remaining)
	return length, end, length <= remaining && end <= size
}

// dictLabelHead reads the next 16 bits, padding missing bytes with zeros.
// The caller checks the actual label size before consuming it.
func dictLabelHead(data []byte, shift uint) uint16 {
	if shift == 0 && len(data) >= 2 {
		return binary.BigEndian.Uint16(data)
	}
	if len(data) >= 4 {
		return uint16(binary.BigEndian.Uint32(data) >> ((16 - shift) & 31))
	}
	if len(data) < 2 {
		return uint16(data[0]) << (8 + (shift & 7))
	}
	h := binary.BigEndian.Uint16(data) << (shift & 7)
	if len(data) == 3 {
		h |= uint16(data[2]) >> ((8 - shift) & 15)
	}
	return h
}

// dictLabelFields assumes that a unary length ends inside head.
// Long labels contain the bits themselves. Same labels keep only the repeated bit.
func dictLabelFields(head uint16, remaining uint) (length, end uint) {
	if head < 0x8000 {
		// For 0 followed by unary ones and a zero, XOR turns the first
		// terminating zero into the high set bit after the one-bit tag.
		length = uint(bits.LeadingZeros16(head^0x7fff)) - 1
		return length, 2 + 2*length
	}
	width := dictLabelSizeBits(remaining)
	if head < 0xc000 {
		length = uint(head&0x3fff) >> ((14 - width) & 15)
		return length, 2 + width + length
	}
	return uint(head&0x1fff) >> ((13 - width) & 15), 3 + width
}

// Inline HashmapAug labels may start at any bit in the containing cell.
func skipDictLabel(remaining uint, loader *Slice) (uint, error) {
	left := loader.BitsLeft()
	start := uint(loader.bitStart)
	if left >= 2 {
		data := loader.cell.data[start/8:]
		shift := start % 8
		head := dictLabelHead(data, shift)
		if head < 0x4000 {
			loader.bitStart += 2
			return 0, nil
		}
		if remaining <= maxDictKeyBits && head != 0x7fff {
			length, end := dictLabelFields(head, remaining)
			if length <= remaining && end <= left {
				loader.bitStart += uint16(end)
				return length, nil
			}
		}
	}
	return skipDictLabelSlow(remaining, loader)
}

func skipDictLabelSlow(remaining uint, loader *Slice) (uint, error) {
	n, _, err := readLabelViewSlow(remaining, loader)
	return n, err
}

// readLabelView has validated the label length against the remaining key.
func dictLabelMatchesKey(label, key *Slice, size uint) bool {
	if size > maxDictKeyBits {
		// Raw byte lookups can supply oversized keys. Only hml_same can encode
		// a label longer than a cell, so compare its repeated bit directly.
		prefix := *key
		prefix.bitEnd = prefix.bitStart + uint16(size)
		return prefix.CountLeading(label.cell == dictSameOnesCell) == int(size)
	}
	return label.bitsEqualAt(key, 0, 0, size)
}

func loadLabel(sz uint, loader *Slice, key *Builder) (uint, *Builder, error) {
	first, err := loader.LoadUInt(1)
	if err != nil {
		return 0, nil, err
	}

	// hml_short$0
	if first == 0 {
		ln, err := loadUnaryLength(loader)
		if err != nil {
			return 0, nil, err
		}
		if ln > sz {
			return 0, nil, ErrLabelExceedsKeyBits
		}

		if err = key.storeSliceFromSlice(loader, ln); err != nil {
			return 0, nil, err
		}
		return ln, key, nil
	}

	second, err := loader.LoadUInt(1)
	if err != nil {
		return 0, nil, err
	}

	bitsLen := dictLabelSizeBits(sz)

	// hml_long$10
	if second == 0 {
		ln, err := loader.LoadUInt(bitsLen)
		if err != nil {
			return 0, nil, err
		}
		if ln > uint64(sz) {
			return 0, nil, ErrLabelExceedsKeyBits
		}

		if err = key.storeSliceFromSlice(loader, uint(ln)); err != nil {
			return 0, nil, err
		}
		return uint(ln), key, nil
	}

	// hml_same$11
	bitType, err := loader.LoadUInt(1)
	if err != nil {
		return 0, nil, err
	}

	ln, err := loader.LoadUInt(bitsLen)
	if err != nil {
		return 0, nil, err
	}
	if ln > uint64(sz) {
		return 0, nil, ErrLabelExceedsKeyBits
	}

	if err = key.StoreSameBit(bitType == 1, uint(ln)); err != nil {
		return 0, nil, err
	}
	return uint(ln), key, nil
}

func consumeCommonPrefix(label, key *Slice, limit uint) (uint, error) {
	limit = min(limit, key.BitsLeft())
	if limit == 0 {
		return 0, nil
	}

	matched, err := commonSlicePrefix(label, key, limit)
	if err != nil {
		return 0, err
	}

	consumed := matched
	if matched < limit {
		consumed++
	}
	if err = label.SkipBits(consumed); err != nil {
		return 0, err
	}
	if err = key.SkipBits(consumed); err != nil {
		return 0, err
	}

	return matched, nil
}

func consumeSameBitPrefix(key *Slice, bit uint64, limit uint) (uint, error) {
	limit = min(limit, key.BitsLeft())
	if limit == 0 {
		return 0, nil
	}

	matched := uint(0)
	for matched < limit {
		chunk := min(uint(64), limit-matched)
		value, err := preloadSliceUIntAt(key, matched, chunk)
		if err != nil {
			return 0, err
		}

		want := sameBitsValue(bit != 0, chunk)
		if value == want {
			matched += chunk
			continue
		}

		matched += chunk - uint(bits.Len64(value^want))
		if err = key.SkipBits(matched + 1); err != nil {
			return 0, err
		}
		return matched, nil
	}

	if err := key.SkipBits(matched); err != nil {
		return 0, err
	}
	return matched, nil
}

func commonSlicePrefix(a, b *Slice, limit uint) (uint, error) {
	if a.BitsLeft() < limit {
		return 0, ErrNotEnoughData(int(a.BitsLeft()), int(limit))
	}

	if limit >= 64 && b.BitsLeft() >= limit {
		if limit == 64 {
			return uint(bits.LeadingZeros64(dictDataWord(a.cell.data, uint(a.bitStart)) ^ dictDataWord(b.cell.data, uint(b.bitStart)))), nil
		}
		return commonWideBits(a.cell.data, b.cell.data, uint(a.bitStart), uint(b.bitStart), limit), nil
	}
	// A short or truncated key still fails exactly at its first incomplete chunk.
	matched := uint(0)
	for matched < limit {
		chunk := min(uint(64), limit-matched)
		aVal, err := preloadSliceUIntAt(a, matched, chunk)
		if err != nil {
			return 0, err
		}
		bVal, err := preloadSliceUIntAt(b, matched, chunk)
		if err != nil {
			return 0, err
		}

		if aVal == bVal {
			matched += chunk
			continue
		}

		matched += chunk - uint(bits.Len64(aVal^bVal))
		return matched, nil
	}
	return matched, nil
}

func preloadSliceUIntAt(src *Slice, offset, sz uint) (uint64, error) {
	if sz == 0 {
		return 0, nil
	}
	if offset > src.BitsLeft() || src.BitsLeft()-offset < sz {
		return 0, ErrNotEnoughData(int(src.BitsLeft()-min(offset, src.BitsLeft())), int(sz))
	}

	cp := *src
	cp.bitStart += uint16(offset)
	return cp.loadUintFast(sz, true)
}

func sameBitsValue(bit bool, sz uint) uint64 {
	if !bit {
		return 0
	}
	if sz == 64 {
		return ^uint64(0)
	}
	return (uint64(1) << sz) - 1
}

func matchLabelPrefix(sz uint, loader, key *Slice) (uint, uint, error) {
	first, err := loader.LoadUInt(1)
	if err != nil {
		return 0, 0, err
	}

	if first == 0 {
		ln, err := loadUnaryLength(loader)
		if err != nil {
			return 0, 0, err
		}
		if ln > sz {
			return 0, 0, ErrLabelExceedsKeyBits
		}
		if loader.BitsLeft() < ln {
			return 0, 0, ErrNotEnoughData(int(loader.BitsLeft()), int(ln))
		}
		matched, err := consumeCommonPrefix(loader, key, ln)
		return ln, matched, err
	}

	second, err := loader.LoadUInt(1)
	if err != nil {
		return 0, 0, err
	}

	bitsLen := dictLabelSizeBits(sz)
	if second == 0 {
		ln, err := loader.LoadUInt(bitsLen)
		if err != nil {
			return 0, 0, err
		}
		if ln > uint64(sz) {
			return 0, 0, ErrLabelExceedsKeyBits
		}
		if uint64(loader.BitsLeft()) < ln {
			return 0, 0, ErrNotEnoughData(int(loader.BitsLeft()), int(ln))
		}
		matched, err := consumeCommonPrefix(loader, key, uint(ln))
		return uint(ln), matched, err
	}

	bitType, err := loader.LoadUInt(1)
	if err != nil {
		return 0, 0, err
	}

	ln, err := loader.LoadUInt(bitsLen)
	if err != nil {
		return 0, 0, err
	}
	if ln > uint64(sz) {
		return 0, 0, ErrLabelExceedsKeyBits
	}

	matched, err := consumeSameBitPrefix(key, bitType, uint(ln))
	if err != nil {
		return 0, 0, err
	}
	return uint(ln), matched, nil
}

func dictLabelSliceSameBit(data *Slice, bitLen uint) (uint64, bool, error) {
	if bitLen == 0 {
		return 0, true, nil
	}

	if bitLen >= 64 && data.BitsLeft() >= 64 {
		word := dictDataWord(data.cell.data, uint(data.bitStart))
		if word != 0 && word != ^uint64(0) {
			return 0, false, nil
		}
	}
	first, err := data.BitAt(0)
	if err != nil {
		return 0, false, err
	}
	wantBit := first != 0
	for offset := uint(0); offset < bitLen; {
		chunk := min(uint(64), bitLen-offset)
		value, err := preloadSliceUIntAt(data, offset, chunk)
		if err != nil {
			return 0, false, err
		}
		if value != sameBitsValue(wantBit, chunk) {
			return 0, false, nil
		}
		offset += chunk
	}
	return uint64(first), true, nil
}

func storeDictLabel(b *Builder, data *Slice, keyLen uint) error {
	ln := data.BitsLeft()
	if ln == 0 {
		return b.StoreUInt(0, 2)
	}

	bitsLen := dictLabelSizeBits(keyLen)

	longLen := uint(2) + bitsLen + ln
	shortLength := uint(2) + 2*ln
	sameLength := uint(3) + bitsLen

	if sameLength < longLen && sameLength < shortLength {
		bit, same, err := dictLabelSliceSameBit(data, ln)
		if err != nil {
			return err
		}
		if same {
			if err = storeDictSame(b, uint64(ln), uint64(bitsLen), bit); err != nil {
				return err
			}
			return data.SkipBits(ln)
		}
	}

	if shortLength <= longLen {
		// hml_short: zero, ln one bits, zero. ln <= bitsLen <= 10.
		// Header and label fit in 22 bits together.
		value, err := data.PreloadUInt(ln)
		if err != nil {
			return err
		}
		header := (uint64(1)<<ln - 1) << (ln + 1)
		if err := b.StoreUInt(header|value, 2*ln+2); err != nil {
			return err
		}
		return data.SkipBits(ln)
	}

	if ln>>bitsLen != 0 {
		return ErrTooBigValue
	}
	if err := b.StoreUInt(0b10<<bitsLen|uint64(ln), bitsLen+2); err != nil {
		return err
	}
	return b.storeSliceFromSlice(data, ln)
}

func storeDictNodeTraced(label *Slice, payload *Builder, keyLen uint, trace *Trace) (*Cell, error) {
	b := BeginCell().SetTrace(trace)
	if err := storeDictLabel(b, label, keyLen); err != nil {
		return nil, err
	}
	if err := b.StoreBuilderUncheckedDepth(payload); err != nil {
		return nil, err
	}
	return b.EndCellSpecial(false)
}

func storeDictSame(b *Builder, partSz, bitsLen uint64, bit uint64) error {
	if err := b.StoreUInt(0b11, 2); err != nil {
		return err
	}
	if err := b.StoreUInt(bit, 1); err != nil {
		return err
	}
	return b.StoreUInt(partSz, uint(bitsLen))
}

// longDictEdge decodes a two-byte hml_long header. Callers verify
// the tag, width and byte count before reading it and bound the result.
func longDictEdge(data []byte, remaining uint) (length, end uint) {
	width := dictLabelSizeBits(remaining)
	n := uint(binary.BigEndian.Uint16(data)&0x3fff) >> ((14 - width) & 15)
	return n, 2 + width + n
}

func validDictFork(c *Cell, end uint, lenient bool) bool {
	return end == uint(c.bitsSz) && c.refsCount() == 2 || lenient && c.refsCount() >= 2
}

// plainDictEdge handles only ordinary resident nodes. Unusual nodes or
// malformed input need the full walk for resolution, metering and errors.
func plainDictEdge(c *Cell, remaining uint, lenient bool) (length, end uint, ok bool) {
	if c.flags&(cellFlagLazy|cellFlagSpecial) != 0 {
		return 0, 0, false
	}
	if m := c.meta; m != nil && (m.viewLevel != 0 || m.trace != nil) {
		return 0, 0, false
	}
	// Empty forks dominate dense tries. Also accept the common long
	// label covering the rest of the key without building a view.
	if c.bitsSz < 2 {
		return 0, 0, false
	}
	first := c.data[0]
	if first < 0x40 {
		return 0, 2, remaining == 0 || validDictFork(c, 2, lenient)
	}
	// The entire unary length of this short label is in the first byte.
	if first < 0x7f && remaining <= maxDictKeyBits {
		n := uint(bits.LeadingZeros8(^(first << 1)))
		stop := 2 + 2*n
		if n > remaining || stop > uint(c.bitsSz) {
			return 0, 0, false
		}
		return n, stop, n == remaining || validDictFork(c, stop, lenient)
	}
	if first>>6 == 2 && remaining <= maxDictKeyBits && len(c.data) > 1 {
		n, stop := longDictEdge(c.data, remaining)
		if n > remaining || stop > uint(c.bitsSz) {
			return 0, 0, false
		}
		return n, stop, n == remaining || validDictFork(c, stop, lenient)
	}
	n, stop, ok := dictLabelBounds(c.data, uint(c.bitsSz), remaining)
	if !ok {
		return 0, 0, false
	}
	return n, stop, n == remaining || validDictFork(c, stop, lenient)
}

func (b *Builder) appendDictLabel(c *Cell, n, end uint) error {
	if c.data[0]>>6 == 3 {
		return b.StoreSameBit(c.data[0]&0x20 != 0, n)
	}
	return b.storeBitRange(c.data, end-n, n)
}

// Pad the short fragment (1..7 bytes) with zeros on the right. Two
// overlapping loads are enough and never touch data beyond the slice.
func loadShortWord(p []byte) uint64 {
	switch {
	case len(p) >= 4:
		return uint64(binary.BigEndian.Uint32(p))<<32 | uint64(binary.BigEndian.Uint32(p[len(p)-4:]))<<uint(64-len(p)*8)
	case len(p) >= 2:
		return uint64(binary.BigEndian.Uint16(p))<<48 | uint64(p[len(p)-1])<<uint(64-len(p)*8)
	default:
		return uint64(p[0]) << 56
	}
}
