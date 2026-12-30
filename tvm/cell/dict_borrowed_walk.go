package cell

import (
	"encoding/binary"
	"math/bits"
)

// A complete callback walk doesn't need to suspend and resume an iterator.
// Every callback borrows the same key buffer.
type borrowedDictWalk struct {
	width                     uint
	rev, invertFirst, lenient bool
	emit                      func(key []byte, value Slice) error
	yield                     func(*Cell, uint) error
	// Budgeted collection has separate rules for pruned and special cells.
	budget *DictWalkBudget
	slow   func(*Cell, uint, *Builder) error
}

func walkBorrowedDict(root *Cell, width uint, rev, invertFirst bool, walk dictWalk, fn DictBorrowedForeachFunc) error {
	return walkBorrowedViews(root, width, rev, invertFirst, walk, fn, nil, nil)
}

func walkBorrowedViews(root *Cell, width uint, rev, invertFirst bool, walk dictWalk, fn DictBorrowedForeachFunc, d *AugmentedDictionary, augFn AugDictBorrowedForeachFunc) error {
	var value *Slice
	if d != nil {
		value = new(Slice)
		fn = func(item DictItemView) error {
			*value = item.Value
			if err := d.skipExtra(value); err != nil {
				return err
			}
			item.Value.bitEnd, item.Value.refEnd = value.bitStart, value.refStart
			return augFn(AugDictItemView{Key: item.Key, Value: *value, Extra: item.Value})
		}
	}
	w := borrowedDictWalk{width: width, rev: rev, invertFirst: invertFirst, lenient: walk.lenient}
	if walk.trace != nil || width > maxDictKeyBits {
		return w.subtree(root, width, CombineTraces(root.Trace(), walk.trace), BeginCell(), fn)
	}

	key := newCellWithData(int(max(8, (width+7)/8)))
	raw := key.data
	sz := (width + 7) / 8
	key.data = key.data[:sz:sz]
	key.bitsSz = uint16(width)
	k := Slice{cell: key, bitEnd: key.bitsSz, forceCopyOnToCell: true}
	if d != nil {
		w.yield = func(c *Cell, end uint) error {
			extra := Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}
			*value = extra
			if d.aug == nil {
				return d.skipExtra(value)
			}
			if err := d.aug.SkipExtra(value); err != nil {
				return err
			}
			extra.bitEnd, extra.refEnd = value.bitStart, value.refStart
			return augFn(AugDictItemView{Key: k, Value: *value, Extra: extra})
		}
	} else {
		w.yield = func(c *Cell, end uint) error {
			return fn(DictItemView{Key: k, Value: Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}})
		}
	}
	w.slow = func(c *Cell, remaining uint, prefix *Builder) error {
		return w.subtree(c, remaining, c.Trace(), prefix, fn)
	}
	if width <= 64 {
		return w.word(root, width, 0, (*[8]byte)(raw))
	}
	if w.width == 256 || w.width == 352 || w.width > 352 && root.refsCount() >= 2 {
		return w.visitPrefix(root, raw)
	}
	return w.visit(root, width, raw)
}

func (w *borrowedDictWalk) word(c *Cell, remaining uint, prefix uint64, buf *[8]byte) error {
	// Keep only the pending alternatives. A key, width and cell fit in
	// separate tightly packed arrays. A deeper subtree gets another frame.
	var cells [16]*Cell
	var widths [16]uint8
	var keys [16]uint64
	var depth uint
	size := (w.width + 7) / 8
	for {
		var n, end uint
		var ok bool
		if c.meta == nil && c.flags&(cellFlagLazy|cellFlagSpecial) == 0 && c.bitsSz >= 2 {
			first := c.data[0]
			if first < 0x40 {
				end = 2
				ok = remaining == 0 || validDictFork(c, end, w.lenient)
			} else if first>>6 == 2 && len(c.data) > 1 {
				n, end = longDictEdge(c.data, remaining)
				ok = n == remaining && end <= uint(c.bitsSz)
			}
		}
		if !ok {
			n, end, ok = plainDictEdge(c, remaining, w.lenient)
		}
		if !ok {
			binary.BigEndian.PutUint64(buf[:], prefix<<(64-w.width+remaining))
			if err := w.fallback(c, remaining, buf[:]); err != nil {
				return err
			}
		} else {
			if w.budget != nil {
				if err := w.budget.Visit(); err != nil {
					return err
				}
			}
			if n != 0 {
				var label uint64
				data := c.data
				switch {
				case data[0] >= 0xc0:
					label = -uint64((data[0] >> 5) & 1)
				case end <= 32 && len(data) >= 4:
					label = uint64(binary.BigEndian.Uint32(data)) << ((32 + end - n) & 63)
				case end <= 64 && len(data) >= 8:
					label = binary.BigEndian.Uint64(data) << ((end - n) & 63)
				case end > 64 && end <= 72 && end-n >= 8 && len(data) >= 9:
					label = binary.BigEndian.Uint64(data[1:]) << ((end - n - 8) & 63)
				case end <= 8:
					label = uint64(data[0]) << ((56 + end - n) & 63)
				default:
					label = dictDataWord(data, end-n)
				}
				// At the root n can be 64. Keep the full shift count so the label replaces the prefix.
				prefix = prefix<<n | label>>(64-n)
			}
			if n < remaining {
				first := fixedDictBoundaryChild(w.width-remaining+n, w.rev, w.invertFirst)
				remaining -= n + 1
				prefix <<= 1
				if depth == uint(len(cells)) {
					if err := w.word(c.refs[first], remaining, prefix|uint64(first), buf); err != nil {
						return err
					}
					first ^= 1
				} else {
					cells[depth], widths[depth], keys[depth] = c.refs[first^1], uint8(remaining), prefix|uint64(first^1)
					depth++
				}
				c, prefix = c.refs[first], prefix|uint64(first)
				continue
			}
			binary.BigEndian.PutUint64(buf[:], prefix<<((-w.width)&63))
			var err error
			if w.yield != nil {
				err = w.yield(c, end)
			} else {
				err = w.emit(buf[:size:size], Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())})
			}
			if err != nil {
				return err
			}
		}
		if depth == 0 {
			return nil
		}
		depth--
		c, prefix, remaining = cells[depth], keys[depth], uint(widths[depth])
	}
}

func (w *borrowedDictWalk) fallback(c *Cell, remaining uint, key []byte) error {
	var prefix Builder
	if err := prefix.StoreSlice(key, w.width-remaining); err != nil {
		return err
	}
	return w.slow(c, remaining, &prefix)
}

func (w *borrowedDictWalk) visit(c *Cell, remaining uint, buf []byte) error {
	n, end, ok := plainDictEdge(c, remaining, w.lenient)
	if !ok {
		return w.fallback(c, remaining, buf[:])
	}
	if w.budget != nil {
		if err := w.budget.Visit(); err != nil {
			return err
		}
	}
	pos := w.width - remaining
	key := buf
	if n != 0 {
		src, start, _ := dictLabelSource(c, n, end)
		if n == remaining && n >= 72 {
			writeDictKeyTail(key, w.width, pos, src.data, uint(start))
		} else {
			appendBitRange(key, pos, src.data, uint(start), n)
		}
	}
	if n == remaining {
		if w.yield != nil {
			return w.yield(c, end)
		}
		return w.emit(key, Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())})
	}
	pos += n
	first := fixedDictBoundaryChild(pos, w.rev, w.invertFirst)
	// Restore only the high bits of the shared prefix byte. The next
	// descent overwrites all bytes below it, including any unused tail.
	i := pos / 8
	high := key[i] & (0xff << (8 - pos%8))
	shift := 7 - pos%8
	key[i] = high | byte(first)<<shift
	next := remaining - n - 1
	if err := w.visit(c.refs[first], next, key); err != nil {
		return err
	}
	key[i] = high | byte(first^1)<<shift
	return w.visit(c.refs[first^1], next, key)
}

// While the prefix fits in one word there is no need to change the key
// buffer at every edge. A longer label, lazy cell or trace resumes the
// regular walk at that exact node with its original budget.
func (w *borrowedDictWalk) visitPrefix(c *Cell, key []byte) error {
	var children [24]*Cell
	var path [24]uint32
	var depth, pos uint
	var prefix uint32

	direction := fixedDictBoundaryChild(1, w.rev, false)
	for {
		remaining := w.width - pos
		if c.meta == nil && c.flags&(cellFlagLazy|cellFlagSpecial) == 0 && c.bitsSz >= 2 {
			raw := c.data[0]
			if raw < 120 {
				n, end := uint(0), uint(2)
				if raw >= 64 {
					n = uint(bits.LeadingZeros8(^(raw << 1)))
					end += 2 * n
				}
				if pos+n < 23 && end <= uint(c.bitsSz) && validDictFork(c, end, w.lenient) {
					if w.budget != nil {
						if err := w.budget.Visit(); err != nil {
							return err
						}
					}
					if n > 0 {
						prefix = prefix<<(n&31) | uint32(raw>>((8-end)&7)&byte((1<<n)-1))
					}
					pos += n
					first := direction
					if pos == 0 && w.invertFirst {
						first ^= 1
					}
					pos++
					prefix = prefix<<1 | uint32(first)

					children[depth] = c.refs[first^1]
					path[depth] = (prefix^1)<<8 | uint32(pos)
					depth++
					c = c.refs[first]
					continue
				}
			} else if raw>>6 == 2 && len(c.data) > 1 {
				n, end := longDictEdge(c.data, remaining)
				if n == remaining && end <= uint(c.bitsSz) {
					if w.budget != nil {
						if err := w.budget.Visit(); err != nil {
							return err
						}
					}
					data := c.data
					start := end - n
					shift := ((end - 1) & 7) + 1
					out := key
					var q []byte
					if w.width == 256 {
						lead := binary.BigEndian.Uint64(data[start/8:]) << (start & 7)
						binary.BigEndian.PutUint32(out, prefix<<((-pos)&31)|uint32(lead>>((32+pos)&63)))
						out = out[3:]
						q = data[(end-233)/8:]
						putDictTail29(out, q, shift)
					} else if w.width == 352 {
						lead := shiftedFull(data[start/8:], start&7)
						binary.BigEndian.PutUint64(out, uint64(prefix)<<((-pos)&63)|lead>>(pos&63))
						q = data[(end-289)/8:]
						binary.BigEndian.PutUint64(out[8:], binary.BigEndian.Uint64(q)<<shift)

						out = out[15:]

						q = q[7:]
						putDictTail29(out, q, shift)
					} else {

						// A prefix of at most 23 bits and the start of this label
						// supply seven whole bytes. The next store replaces byte 7.
						lead := binary.BigEndian.Uint64(data[start>>3:]) << (start & 7)
						binary.BigEndian.PutUint64(key, uint64(prefix)<<((-pos)&63)|lead>>(pos&63))

						writeDictKeyTail(key, w.width, 56, data[:(end+7)>>3], start+56-pos)

					}
					var err error
					if w.yield != nil {
						err = w.yield(c, end)
					} else {
						err = w.emit(key, Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())})
					}
					if err != nil {
						return err
					}
					goto next
				}
			}
		}
		binary.BigEndian.PutUint32(key, prefix<<((-pos)&31))
		if err := w.visit(c, remaining, key); err != nil {
			return err
		}
	next:
		if depth == 0 {
			return nil
		}
		depth--
		c = children[depth]
		v := path[depth]
		pos = uint(v & 255)
		prefix = v >> 8
	}
}

// With 29 bytes remaining, three overlapping 56-bit windows and
// one full final word cover the suffix. The preceding byte is in q[0].
func putDictTail29(key, q []byte, shift uint) {
	_ = key[28]
	_ = q[29]
	binary.BigEndian.PutUint64(key, binary.BigEndian.Uint64(q)<<shift)
	binary.BigEndian.PutUint64(key[7:], binary.BigEndian.Uint64(q[7:])<<shift)
	binary.BigEndian.PutUint64(key[14:], binary.BigEndian.Uint64(q[14:])<<shift)
	last := binary.BigEndian.Uint64(q[21:])<<shift | uint64(q[29])>>((8-shift)&7)
	binary.BigEndian.PutUint64(key[21:], last)
}

// Hand an unusual branch to the iterator before any load or callback there.
// The prefix and signed ordering still refer to the original root.
func (w *borrowedDictWalk) subtree(c *Cell, remaining uint, trace *Trace, prefix *Builder, fn DictBorrowedForeachFunc) error {
	it := DictIterator{keySz: w.width, rev: w.rev, invertFirst: w.invertFirst, lenientForkShape: w.lenient}
	it.pos = prefix.bitsSz
	copy(it.key[:], prefix.dataSlice())
	if err := it.push(c, remaining, trace); err != nil {
		return err
	}
	for it.Next() {
		if err := fn(it.View()); err != nil {
			return err
		}
	}
	return it.Err()
}

// A budgeted walk charges resident nodes here. A slow subtree is handed
// to the existing parser before it observes any event, including a visit.
func (w *borrowedDictWalk) collect(root *Cell) error {
	if w.width > maxDictKeyBits || w.width == 0 || w.budget == nil {
		return w.slow(root, w.width, BeginCell())
	}
	if w.width <= 64 {
		return w.word(root, w.width, 0, new([8]byte))
	}
	key := make([]byte, (w.width+7)/8)
	if w.width == 256 || w.width == 352 || w.width > 352 && root.refsCount() >= 2 {
		return w.visitPrefix(root, key)
	}
	return w.visit(root, w.width, key)
}

// Own just the packed key. The callback's scratch key is overwritten by
// the very next entry and must not escape through a materialized result.
func ownedDictKey(key []byte, width uint) *Cell {
	c := newCellWithData(len(key))
	c.bitsSz = uint16(width)
	copy(c.data, key)
	finishOrdinaryLeaf(c)
	return c
}

// A leaf fills every remaining bit of the key. If the last byte also
// contains part of the value, discard it before exposing the key.
func writeDictKeyTail(key []byte, width, pos uint, data []byte, start uint) {
	fillDictKeyTail(key, pos, data, start)
	if used := width % 8; used != 0 {
		key[len(key)-1] &= 0xff << (8 - used)
	}
}

// Fill the bytes covering a wide suffix (at least 72 bits). The low
// bits in the last byte may include data past the end of the label.
func fillDictKeyTail(key []byte, pos uint, data []byte, start uint) {
	if (start|pos)&7 == 0 {
		copy(key[pos/8:], data[start/8:])
		return
	}
	if len(key) == 32 && pos < 56 && start+256-pos <= uint(len(data))*8 {
		end := start + 256 - pos
		q := data[(end-201)>>3:]
		_ = q[25]
		sh := ((end - 1) & 7) + 1
		v := binary.BigEndian.Uint64(data[start/8:]) << (start & 7)
		head := binary.BigEndian.Uint64(key) &^ (^uint64(0) >> (pos & 63))
		binary.BigEndian.PutUint64(key, head|v>>(pos&63))
		binary.BigEndian.PutUint64(key[7:], binary.BigEndian.Uint64(q[0:])<<sh)
		binary.BigEndian.PutUint64(key[14:], binary.BigEndian.Uint64(q[7:])<<sh)
		binary.BigEndian.PutUint64(key[21:], binary.BigEndian.Uint64(q[14:])<<sh)
		last := binary.BigEndian.Uint64(q[17:])<<sh | uint64(q[25])>>((-end)&7)
		binary.BigEndian.PutUint64(key[24:], last)
		return
	}
	if len(key) == 44 && pos < 64 && start+352-pos <= uint(len(data))*8 {
		end := start + 352 - pos
		q := data[(end-289)>>3:]
		_ = q[36]
		sh := ((end - 1) & 7) + 1
		v := shiftedFull(data[start/8:], start&7)
		head := binary.BigEndian.Uint64(key) &^ (^uint64(0) >> (pos & 63))
		binary.BigEndian.PutUint64(key, head|v>>(pos&63))
		binary.BigEndian.PutUint64(key[8:], binary.BigEndian.Uint64(q[0:])<<sh)
		putDictTail29(key[15:], q[7:], sh)
		return
	}
	dst := key[pos/8:]
	if used := pos % 8; used != 0 {
		first := binary.BigEndian.Uint16(data[start/8:]) << (start & 7)
		dst[0] |= byte(first >> (8 + used))
		dst = dst[1:]
		start += 8 - used
	}
	src := data[start/8:]
	s := start % 8
	if s == 0 {
		copy(dst, src[:len(dst)])
		return
	}
	// Save the last word first. Its ninth source byte is optional
	// when the last output byte contains only a few useful bits.
	n := len(dst)
	end := n - 8
	last := binary.BigEndian.Uint64(src[end:]) << s
	if len(src) > n {
		last |= uint64(src[n]) >> ((8 - s) & 7)
	}
	out := dst[end:]
	// Four consecutive stores produce 28 complete bytes.
	for len(dst) >= 29 {
		_ = src[28]
		binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(src)<<s)
		binary.BigEndian.PutUint64(dst[7:], binary.BigEndian.Uint64(src[7:])<<s)
		binary.BigEndian.PutUint64(dst[14:], binary.BigEndian.Uint64(src[14:])<<s)
		binary.BigEndian.PutUint64(dst[21:], binary.BigEndian.Uint64(src[21:])<<s)
		dst, src = dst[28:], src[28:]
	}
	for len(dst) > 8 {
		binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(src)<<s)
		dst, src = dst[7:], src[7:]
	}
	binary.BigEndian.PutUint64(out, last)
}

// LoadAll returns a separate cursor for each owned key. A cursor can
// share an allocation with its own cell without retaining a value or a
// neighboring dictionary entry.
func ownedDictKeySlice(key []byte, width uint) *Slice {
	type keyAndView struct {
		cell Cell
		view Slice
	}
	n := len(key)
	var item *keyAndView
	switch {
	case n <= 16:
		x := new(struct {
			keyAndView
			buf [16]byte
		})
		item = &x.keyAndView
		item.cell.data = x.buf[:n:n]
	case n <= 32:
		x := new(struct {
			keyAndView
			buf [32]byte
		})
		item = &x.keyAndView
		item.cell.data = x.buf[:n:n]
	case n <= 48:
		x := new(struct {
			keyAndView
			buf [48]byte
		})
		item = &x.keyAndView
		item.cell.data = x.buf[:n:n]
	default:
		return newSliceFromCell(ownedDictKey(key, width), nil)
	}
	item.cell.bitsSz = uint16(width)
	copy(item.cell.data, key)
	finishOrdinaryLeaf(&item.cell)
	item.view.cell = &item.cell
	item.view.bitEnd = uint16(width)
	return &item.view
}
