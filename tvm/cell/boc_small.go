package cell

import (
	"encoding/binary"
	"hash/crc32"
	"math"
)

const (
	smallBOCHeaderSize = 11 // one root, one-byte counts, offsets and reference indices
	smallBOCCRCFlag    = 1 << 6
	maxSmallBOCBytes   = smallBOCHeaderSize + math.MaxUint8 + 4
)

// Many payment payloads are ordinary leaves or an ordinary cell with a
// single leaf. Their wire order and one-byte references are fixed, so the
// general serializer's graph index and weight passes are unnecessary.
// A nil result leaves dst unchanged and selects the general serializer.
func appendSmallBOC(dst []byte, root *Cell, opts BOCSerializeOptions) []byte {
	if root == nil || root.meta != nil || opts.WithIndex || opts.WithCacheBits || opts.WithIntHashes || opts.WithTopHash {
		return nil
	}

	var child *Cell
	size := root.serializedBOCSize(false)
	count := byte(1)
	switch root.flags {
	case 0:
	case 1 << cellFlagRefsNumShift:
		child = root.refs[0]
		if child == nil || child.flags != 0 || child.meta != nil || child.hash0 == root.hash0 {
			return nil
		}
		size += 1 + child.serializedBOCSize(false)
		count = 2
	default:
		return nil
	}
	if size > math.MaxUint8 {
		return nil
	}

	n := smallBOCHeaderSize + size
	flags := byte(1)
	if opts.WithCRC32C {
		n += 4
		flags |= smallBOCCRCFlag
	}

	start := len(dst)
	if start > math.MaxInt-n {
		return nil
	}
	if cap(dst)-start < n {
		out := make([]byte, start+n)
		copy(out, dst)
		dst = out
	} else {
		dst = dst[:start+n]
	}

	b := dst[start:]
	copy(b, bocMagic)
	b[4], b[5] = flags, 1
	b[6], b[7], b[8] = count, 1, 0
	b[9], b[10] = byte(size), 0
	pos := smallBOCHeaderSize + root.serializeBOCTo(b[smallBOCHeaderSize:], false)
	if child != nil {
		b[pos] = 1
		child.serializeBOCTo(b[pos+1:], false)
	}
	if opts.WithCRC32C {
		binary.LittleEndian.PutUint32(b[n-4:], crc32.Checksum(b[:n-4], castTable))
	}
	return dst
}

// readSmallBOC recognizes only the exact one- and two-record layouts above.
// On an unsupported layout or malformed input, the general parser handles
// the original bytes, preserving its error precedence and diagnostics.
func readSmallBOC(b []byte) *Cell {
	if len(b) < smallBOCHeaderSize+2 || !matchBOCMagic(b, bocMagic) || b[4]&^smallBOCCRCFlag != 1 || b[5] != 1 ||
		(b[6] != 1 && b[6] != 2) || b[7] != 1 || b[8] != 0 || b[10] != 0 {
		return nil
	}
	count := int(b[6])
	if MaxBOCCells > 0 && count > MaxBOCCells {
		return nil
	}

	end := smallBOCHeaderSize + int(b[9])
	if b[4]&smallBOCCRCFlag != 0 {
		if len(b) != end+4 || binary.LittleEndian.Uint32(b[end:]) != crc32.Checksum(b[:end], castTable) {
			return nil
		}
	} else if len(b) != end {
		return nil
	}

	var records [2]bocPayloadCellInfo
	pos := smallBOCHeaderSize
	for i := 0; i < count; i++ {
		info, next, err := parseBOCPayloadCellInfo(b, pos, end, 1, false)
		if err != nil || info.dsc1 != byte(count-1-i) || (i+1 < count && b[next-1] != 1) {
			return nil
		}
		records[i] = info
		pos = next
	}
	if pos != end {
		return nil
	}

	var buf cellHashBuf
	var child *Cell
	for i := count - 1; i >= 0; i-- {
		info := records[i]
		body := info.body(b)
		c := newCellWithData(len(body))
		c.bitsSz = info.bitLen()
		copy(c.data, body)
		if child != nil {
			c.setRefsCount(1)
			c.refs[0] = child
		}
		if err := finalizeParsedCell(c, nil, BOCParseOptions{}, &buf); err != nil {
			return nil
		}
		child = c
	}
	return child
}
