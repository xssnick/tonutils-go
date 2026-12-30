package cell

import (
	"encoding/binary"
	"hash/crc32"
)

// Up to 255 records, a two-byte offset and an optional CRC.
const maxCompactBOCSize = 12 + 255*(2+maxCellDataBytes+4) + 4

// Decode a single-root level-zero BoC with one-byte references and no
// index table. Unsupported encodings and malformed inputs continue to the
// general reader to retain all validation and error details.
func compactBOC(data []byte, opts BOCParseOptions) *Cell {
	if len(data) < 13 || opts.Lazy || opts.refGraphSink != nil || !matchBOCMagic(data[:4], bocMagic) {
		return nil
	}
	if data[4]&^0x40 != 1 || data[7] != 1 || data[8] != 0 || data[5] < 1 || data[5] > 2 {
		return nil
	}
	count := int(data[6])
	maxCells := opts.MaxCells
	if maxCells <= 0 {
		maxCells = MaxBOCCells
	}
	if count == 0 || (maxCells > 0 && count > maxCells) || (ParallelBOCMinCells > 0 && count >= ParallelBOCMinCells) {
		return nil
	}
	// The payload must fit the declared cell count, including at least
	// count-1 reference bytes as in parseBOCMultiRoot.
	size := int(data[9])
	if data[5] == 2 {
		size = int(binary.BigEndian.Uint16(data[9:]))
	}
	header := 10 + int(data[5])
	end := header + size
	crc := data[4]&0x40 != 0
	if size < 3*count-1 || size > (2+maxCellDataBytes+4)*count || data[header-1] != 0 {
		return nil
	}
	if crc {
		if len(data) != end+4 || crc32.Checksum(data[:end], castTable) != binary.LittleEndian.Uint32(data[end:]) {
			return nil
		}
	} else if end != len(data) {
		return nil
	}
	body := data[header:end]
	if count == 1 && body[0] == 0 {
		return compactLeaf(body, opts.NoCopyPayload)
	}
	return compactLevelZero(body, count, opts)
}

func compactLeaf(body []byte, borrow bool) *Cell {
	if len(body) != 2+cellBodyBytesSize(body[1]) {
		return nil
	}
	size := len(body) - 2
	bits, err := cellBodyBitsSize(body[1], body[2:])
	if err != nil {
		return nil
	}
	var c *Cell
	if borrow {
		c = &Cell{data: body[2:len(body):len(body)]}
	} else {
		c = newCellWithData(size)
		copy(c.data, body[2:])
	}
	c.bitsSz = bits
	if c.calculateHashes() != nil {
		return nil
	}
	return c
}

func compactLevelZero(body []byte, count int, opts BOCParseOptions) *Cell {
	// Only the special flag and zero to four one-byte refs are allowed.
	if body[0]&^8 > 4 {
		return nil
	}
	cells := make([]Cell, count)
	if !opts.NoCopyPayload {
		// Own one private payload. The descriptors and reference bytes
		// retained with it cost at most six bytes per cell.
		tmp := make([]byte, len(body))
		copy(tmp, body)
		body = tmp
	}
	for i := range cells {
		if len(body) < 2 || body[0]&^8 > 4 {
			return nil
		}
		r := int(body[0] & 7)
		n := cellBodyBytesSize(body[1])
		if n+r+2 > len(body) {
			return nil
		}
		c := &cells[i]
		bits, err := cellBodyBitsSize(body[1], body[2:])
		if err != nil {
			return nil
		}
		c.bitsSz = bits
		c.flags = uint8(r) << cellFlagRefsNumShift
		if body[0]&8 != 0 {
			c.flags |= cellFlagSpecial
		}
		if n != 0 || opts.NoCopyPayload {
			c.data = body[2 : n+2 : n+2]
		}
		body = body[n+2:]
		for j := 0; j < r; j++ {
			k := int(body[j])
			if k <= i || k >= count {
				return nil
			}
			c.refs[j] = &cells[k]
		}
		body = body[r:]
	}
	if len(body) != 0 {
		return nil
	}
	if finalizeCellsSequential(cells, nil, opts) != nil {
		return nil
	}
	return &cells[0]
}
