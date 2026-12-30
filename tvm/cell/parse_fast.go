package cell

import (
	"encoding/binary"
	"fmt"
)

// prepareParsedHash handles fresh level-zero ordinary cells and validated
// pruned branches in an eager BOC. The reader kept each top-up bit. No ref
// can be virtual. Checking every child mask also checks the ordinary level
// invariant that validateLoadedCell would check. If validation needs the general path,
// leave c untouched.
func prepareParsedHash(c *Cell, buf *cellHashBuf) int {
	if c.flags&(cellFlagLevelMaskMask|cellFlagSpecial) != 0 {
		// A validated pruned branch has no refs and only one computed
		// hash. All earlier significant levels live in its body.
		if c.typ == cellTypeCachePruned && c.refsCount() == 0 {
			// The one-level case has a single stored pair. Preserve the
			// general validator for every other layout and all errors.
			if c.bitsSz == (2+hashSize+depthSize)*8 && c.getLevelMask().Mask == 1 &&
				c.data[1] == 1 && binary.BigEndian.Uint16(c.data[2+hashSize:]) <= maxDepth {
				const bodySize = 2 + hashSize + depthSize
				buf[0], buf[1] = 0x28, 2*bodySize
				*(*[bodySize]byte)(buf[2:]) = *(*[bodySize]byte)(c.data)
				c.depth0 = 0
				return 2 + bodySize
			}
			if validateLoadedCell(c) != nil {
				return 0
			}
			buf[0], buf[1] = c.descriptors(c.getLevelMask())
			n := 2 + copy(buf[2:], c.data)
			c.depth0 = 0
			return n
		}
		return 0
	}
	n := c.refsCount()
	pos := len(c.data) + 2
	end := pos + n*depthSize
	var depth uint16
	for j := 0; j < n; j++ {
		r := c.refs[j]
		if r.flags&cellFlagLevelMaskMask != 0 {
			return 0
		}
		depth = max(depth, r.depth0)
		binary.BigEndian.PutUint16(buf[pos:], r.depth0)
		pos += depthSize
		putChildHash((*Hash)(buf[end:]), &r.hash0)
		end += hashSize
	}
	if n > 0 {
		depth++
		if depth > maxDepth {
			return 0
		}
	}

	// D2 is the sum of the floor and ceiling byte counts.
	buf[0], buf[1] = byte(n), byte(len(c.data)+int(c.bitsSz>>3))
	copy(buf[2:], c.data)
	c.typ = encodeCellTypeCache(OrdinaryCellType)
	c.depth0 = depth
	return end
}

func finalizeSequentialBOC(cells []Cell, stored []storedHashesDepths, options BOCParseOptions) error {
	if len(cells) < 128 {
		return finalizeCellsSequential(cells, stored, options)
	}
	var a, b cellHashBuf
	for i := len(cells) - 1; i >= 0; i-- {
		x := &cells[i]
		var meta *storedHashesDepths
		if len(stored) != 0 && i == stored[len(stored)-1].cellIndex {
			meta = &stored[len(stored)-1]
			stored = stored[:len(stored)-1]
		}
		if err := finalizeEagerCell(x, meta, options, &a, &b); err != nil {
			return fmt.Errorf("invalid cell #%d: %w", i, err)
		}
	}
	return nil
}

// The sequential reader and the workers in a height wave have the
// same child-before-parent guarantee. Use the same validation for both.
// Cells with explicitly trusted metadata keep their original path.
func finalizeEagerCell(c *Cell, meta *storedHashesDepths, opts BOCParseOptions, low, high *cellHashBuf) error {
	if meta != nil && opts.TrustedHashes {
		return finalizeParsedCell(c, meta, opts, low)
	}
	if n := prepareParsedHash(c, low); n != 0 {
		sumSHA256Padded(&c.hash0, low[:], n)
	} else if !finalizeLevelOne(c, low, high) {
		return finalizeParsedCell(c, meta, opts, low)
	}
	if meta != nil {
		return validateStoredHashesDepths(c, *meta)
	}
	return nil
}

// prepareLazyHash handles only level-zero cells with computed metadata.
// init already validated their descriptors, end bits and forward references.
// Every referenced cell has already been finalized.
func (l *lazyBOCLoader) prepareLazyHash(meta *lazyBOCComputedMeta, i int, buf *cellHashBuf) int {
	info := &l.cells[i]
	if info.dsc1&^16 > 4 {
		return 0
	}

	n := int(info.dsc1 & 7)
	record := l.payload[info.bodyOffset:]
	body := record[:cellBodyBytesSize(info.dsc2)]
	buf[0], buf[1] = info.dsc1&^16, info.dsc2
	if len(body) > 0 {
		copy(buf[2:], body)
	}
	pos := len(body) + 2
	end := pos + n*depthSize
	var depth uint16
	refs := record[len(body):]
	// Two references are common in dictionary forks. Group both depths
	// before both hashes, as required by the cell representation.
	if n == 2 && l.refSzBytes == 2 {
		both := binary.BigEndian.Uint32(refs)
		a, b := int(both>>16), int(uint16(both))
		if (l.cells[a].dsc1|l.cells[b].dsc1)>>5 != 0 {
			return 0
		}
		x, y := int(l.cells[a].hashOffset), int(l.cells[b].hashOffset)
		d0, d1 := meta.depths[x], meta.depths[y]
		depth = max(d0, d1)
		dst := (*[2 * (depthSize + hashSize)]byte)(buf[pos:])
		binary.BigEndian.PutUint16(dst[:], d0)
		binary.BigEndian.PutUint16(dst[depthSize:], d1)
		putChildHash((*Hash)(dst[2*depthSize:]), (*Hash)(meta.hashes[x*hashSize:]))
		putChildHash((*Hash)(dst[2*depthSize+hashSize:]), (*Hash)(meta.hashes[y*hashSize:]))
		end += 2 * hashSize
	} else {
		for j := 0; j < n; j++ {
			var ref int
			if l.refSzBytes == 2 {
				ref = int(binary.BigEndian.Uint16(refs[2*j:]))
			} else {
				ref = info.refIndex(l.payload, j, l.refSzBytes)
			}
			if l.cells[ref].levelMask().Mask != 0 {
				return 0
			}
			off := int(l.cells[ref].hashOffset)
			d := meta.depths[off]
			depth = max(depth, d)
			binary.BigEndian.PutUint16(buf[pos:], d)
			pos += depthSize
			putChildHash((*Hash)(buf[end:]), (*Hash)(meta.hashes[off*hashSize:]))
			end += hashSize
		}
	}
	if n > 0 {
		depth++
		if depth > maxDepth {
			return 0
		}
	}

	meta.depths[info.hashOffset] = depth
	return end
}

// Trusted metadata can leave gaps in the computed offsets. Only use the
// direct child lookup when every cell has a computed entry.
func (l *lazyBOCLoader) computeLazySequential(meta *lazyBOCComputedMeta) error {
	if (l.trustedHashes && !l.allComputed) || len(l.cells) < 128 {
		return l.computeMetaInOrder(meta)
	}
	var buf, aux cellHashBuf
	for i := len(l.cells) - 1; i >= 0; i-- {
		if err := l.computeLazyCell(meta, i, &buf, &aux); err != nil {
			return fmt.Errorf("invalid cell #%d: %w", i, err)
		}
	}
	return nil
}

func (l *lazyBOCLoader) computeLazyCell(meta *lazyBOCComputedMeta, i int, buf, aux *cellHashBuf) error {
	if !l.trustedHashes || l.allComputed {
		if n := l.prepareLazyHash(meta, i, buf); n != 0 {
			sumSHA256Padded((*Hash)(l.computedBOCMetaHash(meta, i, 0)), buf[:], n)
		} else if !l.tryLazyLevelOne(meta, i, buf, aux) {
			return l.computeCellMeta(meta, i, buf)
		}
		if l.cells[i].withHashes() {
			return l.validateStoredCellMeta(meta, i)
		}
		return nil
	}
	return l.computeCellMeta(meta, i, buf)
}

// finalizeLevelOne is limited to already wired, eager, ordinary cells of
// level mask 1. Both hash slots are live. Each child has either a single
// digest shared by both levels, two digests, or a stored pruned value plus
// its representation hash. Fill both layouts in one pass over the refs.
func finalizeLevelOne(c *Cell, low, high *cellHashBuf) bool {
	if c.flags&(cellFlagLevelMaskMask|cellFlagSpecial) != 1<<cellFlagLevelMaskShift || c.meta == nil || c.meta.extraHashes == nil {
		return false
	}
	refs := c.refsCount()
	loPos, hiPos := 2+len(c.data), 2+hashSize
	var d0, d1 uint16
	var mask uint8
	for j := 0; j < refs; j++ {
		r := c.refs[j]
		lo, hi := &r.hash0, &r.hash0
		lowDepth, highDepth := r.depth0, r.depth0
		if m := r.flags & cellFlagLevelMaskMask; m != 0 {
			if m != 1<<cellFlagLevelMaskShift {
				return false
			}
			mask |= m
			if r.typ == cellTypeCachePruned {
				// The pruned child is finalized and validated, including
				// its exact 288-bit length for mask 1.
				lo = (*Hash)(r.data[2:])
				lowDepth = binary.BigEndian.Uint16(r.data[2+hashSize:])
			} else {
				hi = &r.meta.extraHashes[0]
				highDepth = r.meta.extraDepths[0]
			}
		}
		d0, d1 = max(d0, lowDepth), max(d1, highDepth)
		binary.BigEndian.PutUint16(low[loPos+2*j:], lowDepth)
		binary.BigEndian.PutUint16(high[hiPos+2*j:], highDepth)
		delta := refs*depthSize + j*hashSize
		putChildHash((*Hash)(low[loPos+delta:]), lo)
		putChildHash((*Hash)(high[hiPos+delta:]), hi)
	}
	// A nonzero child mask also implies a nonempty ref list. Preserve
	// normal diagnostics for a level mismatch or excessive depth.
	if mask == 0 || d0 >= maxDepth || d1 >= maxDepth {
		return false
	}
	d2 := byte(len(c.data) + int(c.bitsSz>>3))
	low[0], low[1] = byte(refs), d2
	high[0], high[1] = byte(refs)|32, d2
	copy(low[2:], c.data)
	loPos += refs * (hashSize + depthSize)
	hiPos += refs * (hashSize + depthSize)
	c.depth0, c.meta.extraDepths[0] = d0+1, d1+1
	sumSHA256Padded(&c.hash0, low[:], loPos)
	putChildHash((*Hash)(high[2:]), &c.hash0)
	sumSHA256Padded(&c.meta.extraHashes[0], high[:], hiPos)
	return true
}

// tryLazyLevelOne requires fully computed child metadata. For an
// ordinary level-one cell, both representations have the same ref
// order. Read the wire indexes once and build both depth/hash lists.
func (l *lazyBOCLoader) tryLazyLevelOne(meta *lazyBOCComputedMeta, i int, low, high *cellHashBuf) bool {
	info := l.cells[i]
	// Ignore ref count and optional serialized hashes. Require an
	// ordinary cell whose only higher level is level one.
	if info.dsc1&^0x17 != 0x20 {
		return false
	}
	record := l.payload[info.bodyOffset:]
	body := record[:cellBodyBytesSize(info.dsc2)]
	refs := record[len(body):]
	n := info.refsCount()

	loPos, hiPos := len(body)+2, 2+hashSize
	var d0, d1 uint16
	var mask byte
	for j := 0; j < n; j++ {
		var ref int
		if l.refSzBytes == 2 {
			ref = int(binary.BigEndian.Uint16(refs[2*j:]))
		} else {
			ref = info.refIndex(l.payload, j, l.refSzBytes)
		}
		m := l.cells[ref].levelMask().Mask
		if m > 1 {
			return false
		}
		mask |= m
		at := int(l.cells[ref].hashOffset)
		next := at + int(m)
		a, b := meta.depths[at], meta.depths[next]
		d0, d1 = max(d0, a), max(d1, b)
		binary.BigEndian.PutUint16(low[loPos+2*j:], a)
		binary.BigEndian.PutUint16(high[hiPos+2*j:], b)
		delta := n*depthSize + j*hashSize
		putChildHash((*Hash)(low[loPos+delta:]), (*Hash)(meta.hashes[at*hashSize:]))
		putChildHash((*Hash)(high[hiPos+delta:]), (*Hash)(meta.hashes[next*hashSize:]))
	}
	if mask == 0 || d0 >= maxDepth || d1 >= maxDepth {
		return false
	}
	low[0], low[1] = byte(n), info.dsc2
	high[0], high[1] = byte(n)|32, info.dsc2
	if len(body) > 0 {
		copy(low[2:], body)
	}
	at := int(info.hashOffset)
	meta.depths[at], meta.depths[at+1] = d0+1, d1+1
	h0, h1 := (*Hash)(meta.hashes[at*hashSize:]), (*Hash)(meta.hashes[(at+1)*hashSize:])
	sumSHA256Padded(h0, low[:], loPos+n*(hashSize+depthSize))
	putChildHash((*Hash)(high[2:]), h0)
	sumSHA256Padded(h1, high[:], hiPos+n*(hashSize+depthSize))
	return true
}

// putChildHash writes the 32-byte value as two fixed-width copies.
func putChildHash(dst, src *Hash) {
	*(*[16]byte)(dst[:]) = *(*[16]byte)(src[:])
	*(*[16]byte)(dst[16:]) = *(*[16]byte)(src[16:])
}
