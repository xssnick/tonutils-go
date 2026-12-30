package cell

import "encoding/binary"

func (idx bocCellIndex) canScanDirect(n, refSize int, options BOCParseOptions) bool {
	return n >= 128 && refSize == 2 && options.refGraphSink == nil && (!idx.enabled() || idx.offsetBytes == 2 || idx.offsetBytes == 3)
}

// readDirectBOCCells handles resident BOCs with two-byte references.
// A present index gives exact record ends, optionally with a cache bit.
// For any structural or cache error the original parser still supplies its
// exact diagnostics and reader position.
func readDirectBOCCells(cells []Cell, data []byte, roots []uint32, idx bocCellIndex, borrow bool) ([]storedHashesDepths, bool) {
	n := len(cells)
	var seen []byte
	if idx.hasCacheBits {
		seen = make([]byte, n)
		for _, root := range roots {
			incBOCCacheRef(seen, int(root))
		}
	}
	arena := newBOCPayloadArena(len(data))
	// In a connected graph each non-root has at least one incoming
	// edge. Subtract the descriptors and that many two-byte indexes.
	// This is a hint only. The arena can still grow for disconnected
	// cells. Never use an unused indexed tail in the estimate.
	if !borrow {
		end := len(data)
		if idx.enabled() {
			end = idx.cellEnd(n - 1)
		}
		hint := end - 2*n - 2*max(n-len(roots), 0)
		if end <= len(data) && hint > arena.nextChunkSize {
			arena.nextChunkSize = min(hint, n*maxCellDataBytes, bocPayloadArenaMaxChunkSize)
		}
	}
	var stored []storedHashesDepths
	off := 0
	index := idx.data
	for i := range cells {
		end := len(data)
		if idx.enabled() {
			v := int(binary.BigEndian.Uint16(index))
			if idx.offsetBytes == 3 {
				v = v<<8 | int(index[2])
				index = index[3:]
			} else {
				index = index[2:]
			}
			if seen != nil {
				// Every inbound edge is known before this cell, including roots.
				if v&1 != int(seen[i]>>1) {
					return nil, false
				}
				v >>= 1
			}
			end = v
		}
		if end > len(data) || end-off < 2 {
			return nil, false
		}
		d1, d2 := data[off], data[off+1]
		refs := int(d1 & 7)
		if refs > 4 {
			return nil, false
		}
		off += 2
		if d1&16 != 0 {
			count := LevelMask{Mask: d1 >> 5}.getHashesCount()
			limit := off + count*(hashSize+depthSize)
			if limit > end {
				return nil, false
			}
			// Some writers keep metadata on the root alone. Allocate
			// for a sparse set of internal records only when one occurs.
			if i > 0 && cap(stored) <= 1 {
				more := make([]storedHashesDepths, len(stored), max(2, min(n/12, 2048)))
				copy(more, stored)
				stored = more
			}
			// Hashes are verified or copied during finalization. They
			// never remain attached to the returned graph as slices.
			stored = append(stored, storedHashesDepths{cellIndex: i, data: data[off:limit:limit]})
			off = limit
		}
		sz := (int(d2) + 1) >> 1
		if limit := off + sz + 2*refs; limit > end || idx.enabled() && limit != end {
			return nil, false
		}
		p := data[off : off+sz : off+sz]
		c := &cells[i]
		c.flags = uint8(refs)<<cellFlagRefsNumShift | (d1>>5)<<cellFlagLevelMaskShift | (d1>>3)&cellFlagSpecial
		size := uint16(sz) * 8
		if d2&1 != 0 {
			bits, ok := cellBodyBitsSizeFromLast(sz, p[sz-1])
			if !ok {
				return nil, false
			}
			size = bits
		}
		c.bitsSz = size
		if !borrow {
			owned := arena.alloc(sz)
			copy(owned, p)
			p = owned
		}
		c.data = p
		off += sz
		// Two children are by far the most common fork shape. Cache
		// counters saturate at two. The two references may be equal.
		if refs == 2 {
			p := data[off : off+4]
			a, b := int(binary.BigEndian.Uint16(p)), int(binary.BigEndian.Uint16(p[2:]))
			if a <= i || b <= i || a >= n || b >= n {
				return nil, false
			}
			c.refs[0], c.refs[1] = &cells[a], &cells[b]
			if seen != nil {
				seen[a] = min(seen[a]+1, 2)
				seen[b] = min(seen[b]+1, 2)
			}
			off += 4
		} else {
			for j := 0; j < refs; j++ {
				id := int(binary.BigEndian.Uint16(data[off:]))
				if id <= i || id >= n {
					return nil, false
				}
				c.refs[j] = &cells[id]
				if seen != nil {
					seen[id] = min(seen[id]+1, 2)
				}
				off += 2
			}
		}
	}
	if !idx.enabled() && off != len(data) {
		return nil, false
	}
	return stored, true
}
