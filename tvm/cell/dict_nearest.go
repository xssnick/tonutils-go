package cell

import (
	"math/bits"
)

// A successful probe identifies either the exact leaf (end != 0),
// or a subtree whose first or last item is the answer. Its prefix
// agrees with the query except for a possible final branch bit.
type nearestBranch struct {
	root     *Cell
	pos, end uint16
	flip     bool
}

func probeNearest(root *Cell, width uint, key *Slice, next, eq, invert, lenient bool, pending *DictIterator) (nearestBranch, bool) {
	var alternative *Cell
	var when uint16
	// An alternative is useful when this edge is the first in traversal
	// order. Signed order swaps only the two branches at bit zero.
	var boundary int
	if !next {
		boundary = 1
	}

	data, start := key.cell.data, uint(key.bitStart)
	// Reuse the first word for short labels and the following edge.
	// Once a label crosses it, read that label at its actual position.
	query := dictDataWord(data, start)
	for pos := uint(0); ; {
		left := width - pos
		// Runs of empty and one-to-three-bit labels fit in one header byte.
		// Fetch the likely child early. On a mismatch let the common label
		// path below decide between the current subtree and the saved fork.
		for left != 0 && pos < 64 && root.bitsSz == 2 &&
			root.flags == 2<<cellFlagRefsNumShift && root.meta == nil && root.data[0] < 0x40 {
			edge := int(query << (pos & 63) >> 63)
			child := root.refs[edge]
			if (edge == boundary) != (invert && pos == 0) {
				alternative, when = root.refs[edge^1], uint16(pos+1)
				if pending != nil {
					pending.deferFrame(dictIteratorFrame{parent: root, pos: uint16(pos), refEnd: 2})
				}
			}
			left--
			pos++
			root = child
		}
		for left != 0 && pos <= 60 {
			edge := byte(query << pos >> 63)
			child := root.refs[edge]
			if root.meta != nil || root.bitsSz < 2 || root.flags != 2<<cellFlagRefsNumShift {
				break
			}
			first := root.data[0]
			if first < 0x40 {
				if !lenient && root.bitsSz != 2 {
					break
				}
			} else if first < 0x78 && left >= 4 {
				n := uint(1)
				if first >= 0x60 {
					n = 2
					if first >= 0x70 {
						n = 3
					}
				}

				end := uint16(2 + 2*n)
				word := uint16(query << pos >> 48)
				if root.bitsSz < end || !lenient && root.bitsSz != end || (uint16(first)<<(10+n)^word)>>(16-n) != 0 {
					break
				}
				pos += n
				left -= n
				edge = byte(word << n >> 15)
				child = root.refs[edge]
			} else {
				break
			}
			if (int(edge) == boundary) != (invert && pos == 0) {
				alternative, when = root.refs[edge^1], uint16(pos+1)
				if pending != nil {
					pending.deferFrame(dictIteratorFrame{parent: root, pos: uint16(pos), refEnd: 2})
				}
			}
			root = child
			pos++
			left--
		}
		n, end, ok := plainDictEdge(root, left, lenient)
		if !ok {
			return nearestBranch{}, false
		}
		if n != 0 {
			src, lo, _ := dictLabelSource(root, n, end)
			var common uint
			if pos+n <= 64 {
				common = uint(bits.LeadingZeros64(dictDataWord(src.data, uint(lo)) ^ query<<pos))
			} else if n <= 64 {
				common = uint(bits.LeadingZeros64(dictDataWord(src.data, uint(lo)) ^ dictDataWord(data, start+pos)))
			} else {
				common = commonWideBits(src.data, data, uint(lo), start+pos, n)
			}
			if common < n {
				bit := start + pos + common
				b := int((data[bit/8] >> (7 - bit%8)) & 1)
				if (b == boundary) != (invert && pos+common == 0) {
					return nearestBranch{root: root, pos: uint16(pos)}, true
				}
				break
			}
			pos += n
		}
		if pos == width {
			if eq {
				return nearestBranch{root: root, pos: uint16(pos), end: uint16(end)}, true
			}
			break
		}
		bit := start + pos
		edge := int((data[bit/8] >> (7 - bit%8)) & 1)
		if (edge == boundary) != (invert && pos == 0) {
			alternative, when = root.refs[edge^1], uint16(pos+1)
			if pending != nil {
				pending.deferFrame(dictIteratorFrame{parent: root, pos: uint16(pos), refEnd: uint8(root.refsCount())})
			}
		}
		root = root.refs[edge]
		pos++
	}
	return nearestBranch{root: alternative, pos: when, flip: alternative != nil}, true
}

// materialize emits an ordinary owned key and the view of its value.
// Only resident, untraced paths are probed, so a failed probe can retry
// the generic path without repeating a load event or budget operation.
func (hit nearestBranch) materialize(width uint, target *Slice, max, invert, lenient bool) (*Cell, *Slice, bool) {
	c := hit.root
	pos, end := uint(hit.pos), uint(hit.end)
	key := newCellWithData(int((width + 7) / 8))
	key.bitsSz = uint16(width)
	if pos != 0 {
		appendBitRange(key.data, 0, target.cell.data, uint(target.bitStart), pos)
		if hit.flip {
			key.data[(pos-1)/8] ^= 0x80 >> ((pos - 1) & 7)
		}
	}
	if end == 0 {
		for {
			left := width - pos
			n, stop, ok := plainDictEdge(c, left, lenient)
			if !ok {
				return nil, nil, false
			}
			if n != 0 {
				src, lo, _ := dictLabelSource(c, n, stop)
				if n == left && n >= 72 {
					writeDictKeyTail(key.data, width, pos, src.data, uint(lo))
				} else {
					appendBitRange(key.data, pos, src.data, uint(lo), n)
				}
				pos += n
			}
			if pos == width {
				end = stop
				break
			}
			which := fixedDictBoundaryChild(pos, max, invert)
			key.data[pos/8] |= byte(which) << (7 - pos%8)
			c = c.refs[which]
			pos++
		}
	}
	finishOrdinaryLeaf(key)
	return key, &Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}, true
}
