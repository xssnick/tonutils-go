package cell

import (
	"encoding/binary"
	"fmt"
	"math/bits"
	"math/rand"
)

type DictSetMode uint8

const (
	DictSetModeReplace DictSetMode = 1
	DictSetModeAdd     DictSetMode = 2
	DictSetModeSet     DictSetMode = DictSetModeReplace | DictSetModeAdd
)

type DictItem struct {
	Key   *Cell
	Value *Slice
}

// DictItemView is a borrowed iterator item. Key and Value are valid only until
// the iterator's next Next or Reset call. They may be parsed during that window,
// and Key.ToCell or Key.BaseCell may be used to retain an owned key, but the
// views themselves must not be retained, nor read through RawCell: that hands
// out the iterator's scratch key cell, which the next advance overwrites.
type DictItemView struct {
	Key   Slice
	Value Slice
}

type DictIterator struct {
	root        *Cell
	keySz       uint
	rev         bool
	invertFirst bool
	// lenientForkShape relaxes fork-node validation to the augmented-tree
	// rules: extra bits after the label are legal. It is kept unpacked instead
	// of as a whole dictWalk: an iterator resolves special nodes through its
	// trace only, and a stored resolver would grow every iterator by a word.
	lenientForkShape bool
	hasView          bool
	bundled          bool
	trace            *Trace
	budget           *DictWalkBudget

	stack   []dictIteratorFrame
	pos     uint
	key     [maxCellDataBytes]byte
	current DictItem
	view    DictItemView
	keyCell Cell
	err     error
}

// Each saved fork has exactly one child left to visit. Keep the parent
// instead of its other child: the child trace must be requested on descent.
type dictIteratorFrame struct {
	parent           *Cell
	trace            *Trace
	pos              uint16
	refStart, refEnd uint8
}

// The first pending frames can share an allocation with the iterator.
// On growth those slots must stop holding the tree alive for IteratorInto.
func (it *DictIterator) deferFrame(frame dictIteratorFrame) {
	if i := len(it.stack); i < cap(it.stack) {
		it.stack = it.stack[:i+1]
		it.stack[i] = frame
		return
	}
	old := it.stack
	it.stack = append(old, frame)
	// The old backing array may be part of the iterator itself.
	clear(old)
}

func (it *DictIterator) remember(loader *Slice, pos uint) {
	it.deferFrame(dictIteratorFrame{parent: loader.cell, trace: loader.trace, pos: uint16(pos), refStart: loader.refStart, refEnd: loader.refEnd})
}

const dictIteratorInitialStackDepth = 8

type DictForeachFunc func(value *Slice, key *Cell) (bool, error)
type DictBorrowedForeachFunc func(item DictItemView) error

type DictFilterAction uint8

const (
	DictFilterKeep DictFilterAction = iota
	DictFilterRemove
	DictFilterKeepRest
	DictFilterRemoveRest
)

type DictFilterFunc func(value *Slice, key *Cell) (DictFilterAction, error)

func newDictCursor(root *Cell, keySz uint, rev, invertFirst bool, walk dictWalk) *DictIterator {
	var it *DictIterator
	if root == nil {
		it = new(DictIterator)
	} else {
		// Cursor and first pending frames have identical lifetimes.
		bundle := new(struct {
			it      DictIterator
			pending [dictIteratorInitialStackDepth]dictIteratorFrame
		})
		it = &bundle.it
		it.stack = bundle.pending[:0]
		it.bundled = true
	}
	it.root = root
	it.keySz = keySz
	it.rev = rev
	it.invertFirst = invertFirst
	it.lenientForkShape = walk.lenient
	it.trace = CombineTraces(root.Trace(), walk.trace)
	return it
}

func newDictIterator(root *Cell, keySz uint, rev, invertFirst bool, walk dictWalk, budget *DictWalkBudget) (*DictIterator, error) {
	it := newDictCursor(root, keySz, rev, invertFirst, walk)
	it.budget = budget
	if root != nil {
		if err := it.push(root, keySz, it.trace); err != nil {
			return nil, err
		}
	}
	return it, nil
}

func (it *DictIterator) init(root *Cell, keySz uint, rev, invertFirst bool, walk dictWalk, budget *DictWalkBudget) error {
	// Popped frames may still reference branches of the previous tree.
	clear(it.stack[:cap(it.stack)])
	// After a move the initial stack can still point into the old cursor.
	// Keeping it on reuse would retain that cursor's root and trace.
	if it.bundled && cap(it.stack) == dictIteratorInitialStackDepth {
		it.stack = nil
	}
	*it = DictIterator{
		stack:            it.stack[:0],
		root:             root,
		keySz:            keySz,
		rev:              rev,
		invertFirst:      invertFirst,
		lenientForkShape: walk.lenient,
		trace:            CombineTraces(root.Trace(), walk.trace),
		budget:           budget,
	}
	if root == nil {
		return nil
	}
	if cap(it.stack) == 0 {
		it.stack = make([]dictIteratorFrame, 0, min(int(keySz)+1, dictIteratorInitialStackDepth))
	}
	return it.push(root, keySz, it.trace)
}

// Next resumes the last deferred fork. When the path turns out to
// need a trace, loader or resolver, resume at that same fork with the
// regular walk. No event has taken place in the resident loop.
func (it *DictIterator) Next() bool {
	if it == nil || it.err != nil {
		return false
	}
	// If a caller moved this iterator, setView must bind the key to
	// the buffer at its new address before the next leaf is returned.
	if it.view.Key.cell != &it.keyCell || it.budget != nil || it.keySz > maxDictKeyBits {
		return it.nextRegular()
	}
	i := len(it.stack) - 1
	if i < 0 {
		return false
	}
	frame := &it.stack[i]
	last := *frame
	if last.trace != nil || last.parent.meta != nil {
		return it.nextRegular()
	}
	stack := it.stack[:cap(it.stack)]
	nframes := i
	pos := uint(last.pos)
	firstEdge := 0
	if it.rev {
		firstEdge = 1
	}
	edge := firstEdge ^ 1
	if pos == 0 && it.invertFirst {
		edge ^= 1
	}
	c := last.parent.refs[int(last.refStart)+edge]
resident:
	for {
		left := it.keySz - pos - 1
		if c.meta != nil || c.flags&(cellFlagLazy|cellFlagSpecial) != 0 || c.bitsSz < 2 {
			break
		}
		var n, end uint
		first := c.data[0]
		if first < 0x40 {
			if it.keySz <= 64 {
				// Until the first nonempty label, each following edge has
				// the same direction. Write that run once, including padding.
				mask := ^uint64(0) >> (pos & 63)
				word := binary.BigEndian.Uint64(it.key[:]) &^ mask
				word |= uint64(edge) << ((^pos) & 63)

				if firstEdge != 0 {
					word |= (mask >> 1) & (^uint64(0) << ((-it.keySz) & 63))
				}
				binary.BigEndian.PutUint64(it.key[:], word)
				edge = firstEdge
				for pos+1 < it.keySz {
					if !validDictFork(c, 2, it.lenientForkShape) || nframes == len(stack) {
						break resident
					}
					pos++
					stack[nframes] = dictIteratorFrame{parent: c, pos: uint16(pos), refEnd: uint8(c.refsCount())}
					nframes++
					c = c.refs[edge]
					if c.meta != nil || c.flags&(cellFlagLazy|cellFlagSpecial) != 0 || c.bitsSz < 2 {
						break resident
					}
					if c.data[0] >= 0x40 {
						continue resident
					}
				}

				it.current = DictItem{}
				it.stack = it.stack[:nframes]
				it.view.Value = Slice{cell: c, bitStart: 2, bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}
				return true
			}

			if left != 0 && (c.refsCount() < 2 || !it.lenientForkShape && (c.bitsSz != 2 || c.refsCount() != 2)) {
				break
			}
			end = 2
		} else if first < 0x7f {
			n = uint(bits.LeadingZeros8(^(first << 1)))
			end = 2 + 2*n
			if n > left || end > uint(c.bitsSz) || (n != left && !validDictFork(c, end, it.lenientForkShape)) {
				break
			}
		} else if first>>6 == 2 && len(c.data) > 1 {
			if it.keySz == 256 && pos < 23 || it.keySz == 352 && pos < 63 {
				head := uint(10)
				if it.keySz == 352 {
					head = 11
				}
				shift := (16 - head) & 15
				tag := uint(binary.BigEndian.Uint16(c.data)) >> shift
				if tag != (0x8000>>shift)|left || left+head > uint(c.bitsSz) {
					break
				}
				end = left + head
				n = left
				key := it.key[:]
				data := c.data
				lo := end - n
				k := ((end - 1) & 7) + 1
				var q []byte
				if it.keySz == 256 {
					head := binary.BigEndian.Uint32(key) &^ (^uint32(0) >> (pos & 31))
					lead := binary.BigEndian.Uint64(data[lo/8:]) << (lo & 7)
					head |= uint32(edge) << ((31 - pos) & 31)
					binary.BigEndian.PutUint32(key, head|uint32(lead>>((33+pos)&63)))
					key = key[3:]
					q = data[(end-233)/8:]
				} else {
					head := binary.BigEndian.Uint64(key) &^ (^uint64(0) >> (pos & 63))
					lead := shiftedFull(data[lo/8:], lo&7)
					head |= uint64(edge) << ((63 - pos) & 63)
					binary.BigEndian.PutUint64(key, head|lead>>((pos+1)&63))
					q = data[(end-289)/8:]
					binary.BigEndian.PutUint64(key[8:], binary.BigEndian.Uint64(q)<<k)
					key = key[15:]
					q = q[7:]
				}
				putDictTail29(key, q, k)
				it.current = DictItem{}
				it.stack = it.stack[:nframes]
				it.view.Value = Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}
				return true
			}
			n, end = longDictEdge(c.data, left)
			if n != left || end > uint(c.bitsSz) {
				break
			}
			if end <= 64 && it.keySz <= 64 && n != 0 {
				// Carry the edge and all label bits into the same key word.
				var tail uint64
				if len(c.data) >= 8 {
					tail = binary.BigEndian.Uint64(c.data)
				} else {
					tail = loadShortWord(c.data)
				}
				tail = tail << ((end - n) & 63) >> ((-n) & 63)
				prefix := binary.BigEndian.Uint64(it.key[:]) &^ (^uint64(0) >> (pos & 63))
				prefix |= uint64(edge) << ((^pos) & 63)
				binary.BigEndian.PutUint64(it.key[:], prefix|tail<<((-it.keySz)&63))

				it.current = DictItem{}
				it.stack = it.stack[:nframes]
				it.view.Value = Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}
				return true
			}
		} else {
			var ok bool
			n, end, ok = plainDictEdge(c, left, it.lenientForkShape)
			if !ok {
				break
			}
		}
		p := &it.key[pos/8]
		shift := 7 - (pos & 7)
		*p = (*p & (0xfe << shift)) | byte(edge)<<shift
		pos++
		if n != 0 && n <= 56 && pos <= (maxCellDataBytes-8)*8 && first < 0xc0 {
			// The fork bit has cleared the remaining bits in its byte.
			start := end - n
			d := it.key[pos>>3:]
			src := c.data[start>>3:]
			var v uint64
			if len(src) >= 8 {
				v = binary.BigEndian.Uint64(src)
			} else {
				v = loadShortWord(src)
			}
			// The label and the part of its first byte already used
			// by the key fit in at most 63 bits.
			used := pos & 7
			v = v << (start & 7) >> ((64 - n) & 63) << ((64 - n - used) & 63)
			if used != 0 {
				v |= uint64(d[0]) << 56
			}
			binary.BigEndian.PutUint64(d, v)
			pos += n
		} else if n != 0 {
			src, lo, _ := dictLabelSource(c, n, end)
			if n == left && n >= 72 {
				writeDictKeyTail(it.key[:(it.keySz+7)/8], it.keySz, pos, src.data, uint(lo))
			} else {
				writeIteratorLabel(&it.key, pos, src.data, uint(lo), n)
			}
			pos += n
		}
		if n == left {
			it.current = DictItem{}
			it.stack = it.stack[:nframes]
			it.view.Value = Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}
			return true
		}
		// The regular walk grows the stack only when needed. No
		// observable operations have happened on the speculative path.
		if nframes == len(stack) {
			break
		}
		stack[nframes] = dictIteratorFrame{parent: c, pos: uint16(pos), refEnd: uint8(c.refsCount())}
		nframes++
		edge = firstEdge
		c = c.refs[edge]
	}
	// A descent may have reused the slot that held last. Earlier
	// pending forks and bits preceding last.pos were never modified.
	*frame = last
	return it.nextRegular()
}

// Write into the iterator's fixed key buffer. Every descent sets a fresh
// branch bit and clears the low bits of its byte first.
func writeIteratorLabel(key *[maxCellDataBytes]byte, pos uint, src []byte, start, n uint) {
	// Leave room for an eight-byte final store in the private buffer.
	if pos+n > (maxCellDataBytes-8)*8 {
		appendBitRange(key[:], pos, src, start, n)
		return
	}
	dst := key[pos/8:]
	used := pos % 8
	if n > 56 && used != 0 {
		first := binary.BigEndian.Uint16(src[start/8:]) << (start & 7)
		dst[0] |= byte(first >> (8 + used))
		dst = dst[1:]
		start += 8 - used
		n -= 8 - used
		used = 0
	}
	in := src[start/8:]
	shift := start % 8
	for n > 56 {
		binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(in)<<shift)
		in = in[7:]
		dst = dst[7:]
		n -= 56
	}
	var word uint64
	if len(in) >= 8 {
		word = binary.BigEndian.Uint64(in)
	} else {
		word = loadShortWord(in)
	}
	word = word << shift >> ((-n) & 63) << ((-n - used) & 63)
	if used != 0 {
		word |= uint64(dst[0]) << 56
	}
	binary.BigEndian.PutUint64(dst, word)
}

func (it *DictIterator) nextRegular() bool {
	// The value cursor holds the first pending node until Next yields
	// a leaf. Later calls resume at the last saved fork.
	if it.hasView || it.view.Value.cell == nil {
		i := len(it.stack) - 1
		if i < 0 {
			return false
		}
		last := &it.stack[i]
		it.stack = it.stack[:i]
		pos := uint(last.pos)
		parent := Slice{cell: last.parent, trace: last.trace, refStart: last.refStart, refEnd: last.refEnd}
		edge := fixedDictBoundaryChild(pos, it.rev, it.invertFirst) ^ 1
		if err := it.descend(&parent, pos, edge); err != nil {
			it.fail(err)
			return false
		}
	}
	for it.pos < it.keySz {
		pos := it.pos
		it.remember(&it.view.Value, pos)
		edge := fixedDictBoundaryChild(pos, it.rev, it.invertFirst)
		if err := it.descend(&it.view.Value, pos, edge); err != nil {
			it.fail(err)
			return false
		}
	}
	it.setView()
	return true
}

// All keys have the same size and borrow the same buffer until Reset.
func (it *DictIterator) setView() {
	it.current = DictItem{}
	if it.view.Key.cell != &it.keyCell {
		it.keyCell = Cell{data: it.key[:(it.pos+7)/8], bitsSz: uint16(it.keySz)}
		it.view.Key = Slice{cell: &it.keyCell, bitEnd: uint16(it.keySz), forceCopyOnToCell: true}
		it.hasView = true
	}
}

// Each descent overwrites the next bit and clears the suffix of this
// byte. Deeper bytes are replaced by the following labels or edges.
func (it *DictIterator) descend(parent *Slice, pos uint, edge int) error {
	var child *Cell
	var trace *Trace
	if parent.trace == nil && parent.cell.meta == nil {
		child = parent.cell.refs[int(parent.refStart)+edge]
		trace = child.Trace()
	} else {
		var err error
		child, trace, err = parent.refAndTraceAt(edge)
		if err != nil {
			return err
		}
	}
	if pos >= maxDictKeyBits {
		return ErrNotFit1023
	}
	p := &it.key[pos/8]
	*p = (*p & (0xff << (8 - pos%8))) | byte(edge)<<(7-pos%8)
	it.pos = pos + 1
	return it.push(child, it.keySz-pos-1, trace)
}

func (it *DictIterator) Item() DictItem {
	if it == nil || !it.hasView {
		return DictItem{}
	}
	it.materializeKey()
	it.materializeValue()
	return it.current
}

// View returns the current item without materializing a key Cell or an owned
// value Slice. The returned views are invalidated by the next Next or Reset
// call and must not be retained, nor read through RawCell: that hands out the
// iterator's scratch key cell. Key.ToCell and Key.BaseCell materialize a
// finalized owned key that remains valid after iterator advance.
func (it *DictIterator) View() DictItemView {
	if it == nil || !it.hasView {
		return DictItemView{}
	}
	return it.view
}

func (it *DictIterator) Key() *Cell {
	if it == nil || !it.hasView {
		return nil
	}
	it.materializeKey()
	return it.current.Key
}

func (it *DictIterator) Value() *Slice {
	if it == nil || !it.hasView {
		return nil
	}
	it.materializeValue()
	return it.current.Value
}

func (it *DictIterator) materializeKey() {
	if it.current.Key != nil {
		return
	}
	it.current.Key = ownedDictKey(it.view.Key.cell.data, it.keySz)
}

func (it *DictIterator) materializeValue() {
	if it.current.Value != nil {
		return
	}
	value := it.view.Value
	it.current.Value = &value
}

func (it *DictIterator) Reset() {
	if it == nil {
		return
	}
	it.stack = it.stack[:0]
	it.pos = 0
	it.key = [maxCellDataBytes]byte{}
	it.current = DictItem{}
	it.view = DictItemView{}
	it.keyCell = Cell{}
	it.hasView = false
	it.err = nil
	if it.root != nil {
		if err := it.push(it.root, it.keySz, it.trace); err != nil {
			it.err = err
		}
	}
}

// Err reports traversal errors discovered after iterator construction,
// including exhaustion of a supplied budget.
func (it *DictIterator) Err() error {
	if it == nil {
		return nil
	}
	return it.err
}

func (it *DictIterator) push(root *Cell, remaining uint, trace *Trace) error {
	if it.budget != nil {
		if err := it.budget.Visit(); err != nil {
			return err
		}
	}

	if trace == nil {
		if n, end, ok := plainDictEdge(root, remaining, it.lenientForkShape); ok {
			if it.pos+n > maxDictKeyBits {
				return ErrNotFit1023
			}
			if n != 0 {
				src, start, _ := dictLabelSource(root, n, end)
				if n == remaining && n >= 72 {
					writeDictKeyTail(it.key[:(it.keySz+7)/8], it.keySz, it.pos, src.data, uint(start))
				} else {
					appendBitRange(it.key[:], it.pos, src.data, uint(start), n)
				}
				it.pos += n
			}
			it.view.Value = Slice{cell: root, bitStart: uint16(end), bitEnd: root.bitsSz, refEnd: uint8(root.refsCount())}
			return nil
		}
	}
	var node fixedDictNode
	err := node.load(root, remaining, trace)
	if err != nil {
		return err
	}
	if err = node.resolveIfSpecial(remaining, trace, nil); err != nil {
		return err
	}
	if err = node.rejectSpecial("dict"); err != nil {
		return err
	}
	if err = node.validateForkShape(remaining, it.lenientForkShape); err != nil {
		return err
	}
	return it.pushNode(node)
}

func (it *DictIterator) pushNode(node fixedDictNode) error {
	if it.pos+node.labelLen > maxDictKeyBits {
		return ErrNotFit1023
	}
	if node.labelLen != 0 {
		appendBitRange(it.key[:], it.pos, node.label.cell.data, uint(node.label.bitStart), node.labelLen)
		it.pos += node.labelLen
	}
	it.view.Value = node.loader
	return nil
}

// newDictIteratorAt builds an iterator positioned at the nearest key to target
// in iteration order: for rev=false the first yielded key is the smallest key
// >= target (> target when allowEq is false), for rev=true the largest key
// <= target (< target). Keys preceding the position are skipped without their
// subtrees being visited, so a positioned iterator loads the same cells a
// LookupNearestKey descent would.
func newDictIteratorAt(root *Cell, keySz uint, key *Cell, rev, invertFirst, allowEq bool, walk dictWalk) (*DictIterator, error) {
	it := newDictCursor(root, keySz, rev, invertFirst, walk)
	if root == nil {
		return it, nil
	}
	if key == nil || key.BitsSize() != keySz {
		return nil, fmt.Errorf("incorrect key size")
	}

	var target Slice
	if err := key.BeginParseInto(&target); err != nil {
		return nil, fmt.Errorf("failed to load key: %w", err)
	}
	if it.trace == nil && keySz != 0 && keySz <= maxDictKeyBits && target.BitsLeft() == keySz {
		hit, ok := probeNearest(root, keySz, &target, !rev, allowEq, invertFirst, it.lenientForkShape, it)
		if ok {
			if hit.root == nil {
				return it, nil
			}
			it.pos = uint(hit.pos)
			appendBitRange(it.key[:], 0, target.cell.data, uint(target.bitStart), it.pos)
			if hit.flip {
				// Next will resume at the last pending fork, flipping its edge.
				return it, nil
			}
			if hit.end != 0 {
				it.view.Value = Slice{cell: hit.root, bitStart: hit.end, bitEnd: hit.root.bitsSz, refEnd: uint8(hit.root.refsCount())}
				return it, nil
			}
			if err := it.push(hit.root, keySz-it.pos, nil); err != nil {
				return nil, err
			}
			return it, nil
		}
		it.stack = it.stack[:0]
	}
	if err := it.push(it.root, keySz, it.trace); err != nil {
		return nil, err
	}
	if err := it.seekFromTop(&target, allowEq); err != nil {
		return nil, err
	}
	return it, nil
}

// seekFromTop repositions a newly opened iterator at its root
// so Next yields the first key at-or-after target in iteration order (an exact
// match is skipped when allowEq is false). The frames left on the stack mirror
// what a plain walk would hold at that position, so Next continues seamlessly.
func (it *DictIterator) seekFromTop(target *Slice, allowEq bool) error {
	var before uint
	for {
		pos := it.pos
		if pos != before {
			// The label is already packed into the shared prefix. It need not
			// be stored separately in every frame of every non-seeking iterator.
			raw := Cell{data: it.key[:(it.pos+7)/8], bitsSz: uint16(pos)}
			label := Slice{cell: &raw, bitStart: uint16(before), bitEnd: uint16(pos)}
			rest := *target
			rest.bitStart += uint16(before)
			matched, err := commonSlicePrefix(&label, &rest, pos-before)
			if err != nil {
				return err
			}
			if matched < pos-before {
				bit, err := label.BitAt(matched)
				if err != nil {
					return err
				}
				if int(bit) == fixedDictBoundaryChild(before+matched, it.rev, it.invertFirst) {
					// The whole subtree comes before target.
					it.view.Value = Slice{}
				}
				return nil
			}
		}
		if pos == it.keySz {
			if !allowEq {
				it.view.Value = Slice{}
			}
			return nil
		}
		edge, err := target.BitAt(pos)
		if err != nil {
			return err
		}
		if int(edge) == fixedDictBoundaryChild(pos, it.rev, it.invertFirst) {
			it.remember(&it.view.Value, pos)
		}
		if err = it.descend(&it.view.Value, pos, int(edge)); err != nil {
			return err
		}
		before = pos + 1
	}
}

func (it *DictIterator) fail(err error) {
	it.err = err
	it.current = DictItem{}
	it.view = DictItemView{}
	it.keyCell = Cell{}
	it.hasView = false
	it.stack = it.stack[:0]
	it.pos = 0
}

func cloneSlice(s *Slice) *Slice {
	if s == nil {
		return nil
	}
	return s.Copy()
}

func compareKeyCells(a, b *Cell, invertFirst bool) int {
	if a == nil || b == nil {
		switch {
		case a == nil && b == nil:
			return 0
		case a == nil:
			return -1
		default:
			return 1
		}
	}

	var aSlice, bSlice Slice
	if err := a.BeginParseInto(&aSlice); err != nil {
		panic(err)
	}
	if err := b.BeginParseInto(&bSlice); err != nil {
		panic(err)
	}
	limit := min(aSlice.BitsLeft(), bSlice.BitsLeft())

	matched, err := commonSlicePrefix(&aSlice, &bSlice, limit)
	if err != nil {
		panic(err)
	}

	if matched < limit {
		av, err := aSlice.BitAt(matched)
		if err != nil {
			panic(err)
		}
		if invertFirst && matched == 0 {
			// inverting both first bits flips the comparison outcome
			av ^= 1
		}
		if av != 0 {
			return 1
		}
		return -1
	}

	switch {
	case aSlice.BitsLeft() == bSlice.BitsLeft():
		return 0
	case aSlice.BitsLeft() < bSlice.BitsLeft():
		return -1
	default:
		return 1
	}
}

func cellHasPrefix(key, prefix *Cell) (bool, error) {
	if prefix == nil {
		return true, nil
	}
	if key == nil || prefix.BitsSize() > key.BitsSize() {
		return false, nil
	}

	var keySlice, prefixSlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return false, err
	}
	if err := prefix.BeginParseInto(&prefixSlice); err != nil {
		return false, err
	}

	limit := prefixSlice.BitsLeft()
	matched, err := commonSlicePrefix(&keySlice, &prefixSlice, limit)
	if err != nil {
		return false, err
	}
	return matched == limit, nil
}

func cellPrefix(key *Cell, bits uint) (*Cell, error) {
	if key == nil {
		return nil, fmt.Errorf("key is nil")
	}
	if bits > key.BitsSize() {
		return nil, fmt.Errorf("prefix length is too large")
	}
	keySlice, err := key.BeginParse()
	if err != nil {
		return nil, fmt.Errorf("failed to load key: %w", err)
	}
	prefix := BeginCell()
	if err = keySlice.loadSliceInto(prefix.data[:], bits, false); err != nil {
		return nil, fmt.Errorf("failed to load key prefix: %w", err)
	}
	prefix.bitsSz = bits
	return prefix.EndCell(), nil
}

func fixedDictCommonPrefix(root *Cell, keySz uint, limit uint, walk dictWalk) (*Cell, error) {
	if root == nil || limit == 0 {
		return BeginCell().EndCell(), nil
	}
	var node fixedDictNode
	err := node.load(root, keySz, root.Trace())
	if err != nil {
		return nil, err
	}
	if err = node.resolveIfSpecial(keySz, root.Trace(), walk.resolver); err != nil {
		return nil, err
	}
	if err = node.rejectSpecial("dict"); err != nil {
		return nil, err
	}
	if err = node.validateForkShape(keySz, walk.lenient); err != nil {
		return nil, err
	}

	labelLen := node.labelLen
	if labelLen > limit {
		labelLen = limit
	}
	ls := node.labelSlice()
	pb := BeginCell()
	if err = pb.storeSliceFromSlice(&ls, labelLen); err != nil {
		return nil, err
	}
	return pb.EndCell(), nil
}

func fixedDictHasCommonPrefix(root *Cell, keySz uint, prefix *Cell, walk dictWalk) (bool, error) {
	if root == nil || prefix == nil || prefix.BitsSize() == 0 {
		return true, nil
	}
	if prefix.BitsSize() > keySz {
		return false, nil
	}

	common, err := fixedDictCommonPrefix(root, keySz, prefix.BitsSize(), walk)
	if err != nil {
		return false, err
	}
	return cellHasPrefix(common, prefix)
}

func emitFixedDictEntries(emit func(*Cell, Slice), root *Cell, remaining uint, prefix *Builder, rev bool, invertFirst bool, rootLevel bool, walk dictWalk, budget *DictWalkBudget) error {
	if root == nil {
		return nil
	}
	if err := budget.Visit(); err != nil {
		return err
	}

	var node fixedDictNode
	err := node.load(root, remaining, root.Trace())
	if err != nil {
		return err
	}
	if err = node.resolveIfSpecial(remaining, root.Trace(), walk.resolver); err != nil {
		return err
	}
	if err = node.rejectSpecial("dict"); err != nil {
		return err
	}
	if err = node.validateForkShape(remaining, walk.lenient); err != nil {
		return err
	}

	// the walk shares one key builder: append bits, descend, roll back
	saved := prefix.BitsUsed()
	defer prefix.truncateBits(saved)

	nodeLabel := node.labelSlice()
	if err = prefix.storeSliceFromSlice(&nodeLabel, node.labelLen); err != nil {
		return err
	}

	if node.isLeaf(remaining) {
		emit(prefix.EndCell(), node.loader)
		return nil
	}

	first, second := 0, 1
	if rootLevel && invertFirst && node.labelLen == 0 {
		first, second = 1, 0
		if rev {
			first, second = 0, 1
		}
	} else if rev {
		first, second = 1, 0
	}

	afterLabel := prefix.BitsUsed()
	nextRemaining := node.nextKeyBits(remaining)
	firstRef, err := node.ref(first)
	if err != nil {
		return err
	}
	if err = emitFixedDictEntries(emit, firstRef, nextRemaining, prefix.MustStoreUInt(uint64(first), 1), rev, invertFirst, false, walk, budget); err != nil {
		return err
	}
	prefix.truncateBits(afterLabel)

	secondRef, err := node.ref(second)
	if err != nil {
		return err
	}
	return emitFixedDictEntries(emit, secondRef, nextRemaining, prefix.MustStoreUInt(uint64(second), 1), rev, invertFirst, false, walk, budget)
}

// Both raw and decomposed ranges own their keys. Reaching an unusual
// subtree must not force a temporary raw range for the normal case.
func collectFixedDictRange(root *Cell, keySz uint, rev, invertFirst bool, walk dictWalk, budget *DictWalkBudget, space int, emit func(*Cell, Slice)) error {
	w := borrowedDictWalk{width: keySz, rev: rev, invertFirst: invertFirst, lenient: walk.lenient, budget: budget}
	w.slow = func(c *Cell, remaining uint, prefix *Builder) error {
		return emitFixedDictEntries(emit, c, remaining, prefix, rev, invertFirst, remaining == keySz, walk, budget)
	}
	// Keep newly materialized, reference-free keys separate from the
	// value cursors. Limit the number of neighboring keys retained by any
	// one output and skip the arena for short or nonresident results.
	const group = 32
	var keys dictBuildArena
	w.emit = func(key []byte, v Slice) error {
		if space >= group && len(keys.cells) == cap(keys.cells) {
			keys = *newDictBuildArena(group, group*len(key))
		}
		space--
		dst, data := keys.take(len(key))
		if dst == nil {
			dst = ownedDictKey(key, keySz)
		} else {
			dst.data = data
			dst.bitsSz = uint16(keySz)
			copy(dst.data, key)
			finishOrdinaryLeaf(dst)
		}
		emit(dst, v)
		return nil
	}
	return w.collect(root)
}

func fixedDictRange(root *Cell, keySz uint, rev bool, invertFirst bool, walk dictWalk, budget *DictWalkBudget) ([]DictItem, error) {
	if root == nil {
		return []DictItem{}, nil
	}
	items := make([]DictItem, 0, dictRangeCapacity(root, keySz, budget))
	err := collectFixedDictRange(root, keySz, rev, invertFirst, walk, budget, cap(items), func(key *Cell, v Slice) {
		items = append(items, DictItem{Key: key, Value: &v})
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func fixedDictLookupNearest(root *Cell, keySz uint, key *Cell, fetchNext bool, allowEq bool, invertFirst bool, walk dictWalk) (*Cell, *Slice, error) {
	if root == nil {
		return nil, nil, ErrNoSuchKeyInDict
	}
	if key == nil || key.BitsSize() != keySz {
		return nil, nil, fmt.Errorf("incorrect key size")
	}

	var target Slice
	if err := key.BeginParseInto(&target); err != nil {
		return nil, nil, fmt.Errorf("failed to load key: %w", err)
	}
	return fixedDictLookupNearestSlice(root, keySz, &target, key, fetchNext, allowEq, invertFirst, walk)
}

// On an exact match, copy the complete key and its precomputed hash.
// Flags exclude refs, special and lazy cells. Traces and views have
// metadata, and the synthetic cells used by iterators have no hash.
func canCopyDictKey(input *Cell, target *Slice) bool {
	return input != nil && target.cell == input && input.flags == 0 && input.depth0 == 0 && input.meta == nil && input.hash0 != (Hash{})
}

// copyDictKey copies a plain key accepted by canCopyDictKey. Keep the
// result independent of the query's backing allocation and the value DAG.
func copyDictKey(input *Cell) *Cell {
	key := newCellWithData(len(input.data))
	copy(key.data, input.data)
	key.bitsSz, key.typ, key.hash0 = input.bitsSz, input.typ, input.hash0
	return key
}

func fixedDictLookupNearestSlice(root *Cell, keySz uint, target *Slice, input *Cell, fetchNext bool, allowEq bool, invertFirst bool, walk dictWalk) (*Cell, *Slice, error) {
	if root == nil {
		return nil, nil, ErrNoSuchKeyInDict
	}
	if target == nil || target.BitsLeft() != keySz {
		return nil, nil, fmt.Errorf("incorrect key size")
	}

	walk.trace = CombineTraces(root.Trace(), walk.trace)
	if walk.trace == nil && walk.resolver == nil && keySz != 0 && keySz <= maxDictKeyBits {
		if hit, ok := probeNearest(root, keySz, target, fetchNext, allowEq, invertFirst, walk.lenient, nil); ok {
			if hit.root == nil {
				return nil, nil, ErrNoSuchKeyInDict
			}
			// Snapshot an exact match without recomputing its hash.
			if hit.end != 0 && canCopyDictKey(input, target) {
				return copyDictKey(input), &Slice{cell: hit.root, bitStart: hit.end, bitEnd: hit.root.bitsSz, refEnd: uint8(hit.root.refsCount())}, nil
			}
			if key, value, ok := hit.materialize(keySz, target, !fetchNext, invertFirst, walk.lenient); ok {
				return key, value, nil
			}
		}
	}
	// Before the first differing bit every chosen edge belongs to target.
	// The closest alternative is the last fork whose other edge lies in the
	// requested direction. Save the parent, not the child: asking for a child
	// trace may be observable, and is only needed if the search backtracks.
	var alternate Slice
	var alternatePos uint
	var alternateEdge int
	var prefix Builder
	remaining := keySz
	var data []byte
	if keySz != 0 {
		data = target.cell.data
	}
	start := uint(target.bitStart)
	for {
		pos := keySz - remaining
		if walk.trace == nil && remaining != 0 && root.flags&(cellFlagSpecial|cellFlagLazy) == 0 &&
			root.meta == nil && isEmptyLabelDictFork(root, walk.lenient) {
			bit := start + pos
			edge := int(data[bit/8] >> (7 - bit%8) & 1)
			if edge == fixedDictBoundaryChild(pos, !fetchNext, invertFirst) {
				alternate = Slice{cell: root, refEnd: uint8(root.refsCount())}
				alternatePos, alternateEdge = pos, edge^1
			}
			root = root.refs[edge]
			walk.trace = root.Trace()
			remaining--
			continue
		}

		var node fixedDictNode
		err := node.load(root, remaining, walk.trace)
		if err != nil {
			return nil, nil, err
		}
		// A boundary restart at this node repeats the load charge and library
		// resolution, but reuses an already loaded lazy cell.
		root = node.cell
		if err = node.resolveIfSpecial(remaining, walk.trace, walk.resolver); err != nil {
			return nil, nil, err
		}
		if err = node.rejectSpecial("dict"); err != nil {
			return nil, nil, err
		}
		if err = node.validateForkShape(remaining, walk.lenient); err != nil {
			return nil, nil, err
		}
		if node.labelLen != 0 {
			rest := *target
			rest.bitStart += uint16(pos)
			matched, err := commonSlicePrefix(&node.label, &rest, node.labelLen)
			if err != nil {
				return nil, nil, err
			}
			if matched < node.labelLen {
				bit, err := node.label.BitAt(matched)
				if err != nil {
					return nil, nil, err
				}
				if int(bit) == fixedDictBoundaryChild(pos+matched, fetchNext, invertFirst) {
					if err = prefix.storeBitRange(data, start, pos); err != nil {
						return nil, nil, err
					}
					return fixedDictBoundary(root, remaining, &prefix, !fetchNext, invertFirst, walk)
				}
				break
			}
			pos += node.labelLen
		}
		if node.isLeaf(remaining) {
			if !allowEq {
				break
			}
			if err = prefix.storeBitRange(data, start, keySz); err != nil {
				return nil, nil, err
			}
			return prefix.EndCell(), node.value(), nil
		}
		bit := start + pos
		edge := int(data[bit/8] >> (7 - bit%8) & 1)
		if edge == fixedDictBoundaryChild(pos, !fetchNext, invertFirst) {
			alternate = node.loader
			alternatePos, alternateEdge = pos, edge^1
		}
		root, walk.trace, err = node.refAndTrace(edge)
		if err != nil {
			return nil, nil, err
		}
		remaining = node.nextKeyBits(remaining)
	}
	if alternate.cell == nil {
		return nil, nil, ErrNoSuchKeyInDict
	}
	var err error
	root, walk.trace, err = alternate.refAndTraceAt(alternateEdge)
	if err != nil {
		return nil, nil, err
	}
	if err = prefix.storeBitRange(data, start, alternatePos); err != nil {
		return nil, nil, err
	}
	if err = prefix.StoreBoolBit(alternateEdge != 0); err != nil {
		return nil, nil, err
	}
	return fixedDictBoundary(root, keySz-alternatePos-1, &prefix, !fetchNext, invertFirst, walk)
}

func fixedDictBoundary(root *Cell, remaining uint, prefix *Builder, max bool, invertFirst bool, walk dictWalk) (*Cell, *Slice, error) {
	for {
		var node fixedDictNode
		err := node.load(root, remaining, walk.trace)
		if err != nil {
			return nil, nil, err
		}
		if err = node.resolveIfSpecial(remaining, walk.trace, walk.resolver); err != nil {
			return nil, nil, err
		}
		if err = node.rejectSpecial("dict"); err != nil {
			return nil, nil, err
		}
		if err = node.validateForkShape(remaining, walk.lenient); err != nil {
			return nil, nil, err
		}
		if err = prefix.storeSliceFromSlice(&node.label, node.labelLen); err != nil {
			return nil, nil, err
		}
		if node.isLeaf(remaining) {
			return prefix.EndCell(), node.value(), nil
		}
		edge := fixedDictBoundaryChild(prefix.BitsUsed(), max, invertFirst)
		root, walk.trace, err = node.refAndTrace(edge)
		if err != nil {
			return nil, nil, err
		}
		if err = prefix.StoreBoolBit(edge != 0); err != nil {
			return nil, nil, err
		}
		remaining = node.nextKeyBits(remaining)
	}
}

func fixedDictBoundaryChild(pos uint, max bool, invertFirst bool) int {
	orderBit := uint8(0)
	if max {
		orderBit = 1
	}
	if invertFirst && pos == 0 {
		orderBit ^= 1
	}
	return int(orderBit)
}

func fixedDictCheckForEach(items []DictItem, fn DictForeachFunc, shuffle bool) (bool, error) {
	if fn == nil {
		return true, nil
	}

	if shuffle {
		rand.Shuffle(len(items), func(i, j int) {
			items[i], items[j] = items[j], items[i]
		})
	}

	for _, item := range items {
		ok, err := fn(cloneSlice(item.Value), item.Key)
		if err != nil || !ok {
			return ok, err
		}
	}
	return true, nil
}

type fixedDictFilterState struct {
	fn         DictFilterFunc
	prefix     Builder
	changes    int
	keepRest   bool
	removeRest bool
	walk       dictWalk
}

func fixedDictFilter(root *Cell, keySz uint, fn DictFilterFunc, walk dictWalk) (*Cell, int, error) {
	if root == nil || fn == nil {
		return root, 0, nil
	}

	state := fixedDictFilterState{fn: fn, walk: walk}
	filtered, _, err := filterFixedDictNode(root.withTraceCombined(walk.trace), keySz, &state)
	if err != nil {
		return nil, 0, err
	}
	return filtered, state.changes, nil
}

func filterFixedDictNode(root *Cell, remaining uint, state *fixedDictFilterState) (*Cell, bool, error) {
	if state.keepRest {
		return root, false, nil
	}
	if state.removeRest {
		count, err := countFixedDictLeavesResolved(root, remaining, state.walk)
		if err != nil {
			return nil, false, err
		}
		state.changes += count
		return nil, count != 0, nil
	}

	var node fixedDictNode
	err := node.load(root, remaining, root.Trace())
	if err != nil {
		return nil, false, err
	}
	if err = node.resolveIfSpecial(remaining, root.Trace(), state.walk.resolver); err != nil {
		return nil, false, err
	}
	if err = node.rejectSpecial("dict"); err != nil {
		return nil, false, err
	}
	if err = node.validateForkShape(remaining, state.walk.lenient); err != nil {
		return nil, false, err
	}

	if err = node.appendPrefix(&state.prefix, remaining); err != nil {
		return nil, false, err
	}

	if node.isLeaf(remaining) {
		action, err := state.fn(node.value(), state.prefix.filterKey())
		if err != nil {
			return nil, false, err
		}
		switch action {
		case DictFilterKeep:
			return root, false, nil
		case DictFilterRemove:
			state.changes++
			return nil, true, nil
		case DictFilterKeepRest:
			state.keepRest = true
			return root, false, nil
		case DictFilterRemoveRest:
			state.removeRest = true
			state.changes++
			return nil, true, nil
		default:
			return nil, false, fmt.Errorf("unknown dict filter action")
		}
	}

	afterLabel := state.prefix.BitsUsed()
	childRemaining := node.nextKeyBits(remaining)
	left, err := node.ref(0)
	if err != nil {
		return nil, false, err
	}
	if err = state.prefix.setDictBranch(afterLabel, 0); err != nil {
		return nil, false, err
	}
	newLeft, leftChanged, err := filterFixedDictNode(left, childRemaining, state)
	if err != nil {
		return nil, false, err
	}

	right, err := node.ref(1)
	if err != nil {
		return nil, false, err
	}
	if err = state.prefix.setDictBranch(afterLabel, 1); err != nil {
		return nil, false, err
	}
	newRight, rightChanged, err := filterFixedDictNode(right, childRemaining, state)
	if err != nil {
		return nil, false, err
	}

	if !leftChanged && !rightChanged {
		return root, false, nil
	}
	if newLeft == nil && newRight == nil {
		return nil, true, nil
	}
	if newLeft == nil {
		merged, err := mergeFixedDictSurvivorResolved(node, 1, newRight, remaining, state.walk)
		return merged, true, err
	}
	if newRight == nil {
		merged, err := mergeFixedDictSurvivorResolved(node, 0, newLeft, remaining, state.walk)
		return merged, true, err
	}

	if leftChanged != rightChanged {
		idx := 0
		child := newLeft
		if rightChanged {
			idx = 1
			child = newRight
		}
		cloned, _, err := node.cloneWithRef(idx, child, state.walk.trace)
		return cloned, true, err
	}

	payload := BeginCell().SetTrace(state.walk.trace)
	if err = payload.StoreRefUncheckedDepth(newLeft); err != nil {
		return nil, false, err
	}
	if err = payload.StoreRefUncheckedDepth(newRight); err != nil {
		return nil, false, err
	}
	parentLabel := node.labelSlice()
	rebuilt, err := storeDictNodeTraced(&parentLabel, payload, remaining, state.walk.trace)
	return rebuilt, true, err
}

// CountInlineDictLeaves counts the leaves of a non-empty Hashmap/HashmapAug
// whose root node is serialized inline at the slice's current position, like
// the transactions dict of an AccountBlock. Neither keys nor values are
// materialized and the slice is not advanced. Fork children occupy the first
// two refs in both plain and augmented dictionaries, so no augmentation
// knowledge is needed.
func (c *Slice) CountInlineDictLeaves(keySz uint) (int, error) {
	if err := validateDictKeySize(keySz); err != nil {
		return 0, fmt.Errorf("failed to validate dict: %w", err)
	}
	if c.cell.IsSpecial() {
		return 0, &DictSpecialCellError{Kind: "dict", Cell: c.cell}
	}

	view := *c
	labelLen, err := skipDictLabel(keySz, &view)
	if err != nil {
		return 0, err
	}
	if labelLen == keySz {
		return 1, nil
	}

	childRemaining := keySz - labelLen - 1
	left, err := view.peekRefCellAt(0)
	if err != nil {
		return 0, err
	}
	leftCount, err := countFixedDictLeaves(left, childRemaining)
	if err != nil {
		return 0, err
	}
	right, err := view.peekRefCellAt(1)
	if err != nil {
		return 0, err
	}
	rightCount, err := countFixedDictLeaves(right, childRemaining)
	if err != nil {
		return 0, err
	}
	return leftCount + rightCount, nil
}

// forEachDictLeafValue walks the leaves in key order handing each raw leaf
// value (extra included for augmented dicts) to fn, without building key
// cells. fn returns false to stop the walk early.
func forEachDictLeafValue(branch *Cell, remaining uint, fn func(value Slice) (bool, error)) (bool, error) {
	// Only save pending right subtrees. Return immediately on a
	// stopped callback, even when there are more siblings on the stack.
	if remaining > maxDictKeyBits {
		return forEachDictLeafValueSlow(branch, remaining, fn)
	}
	var right [16]*Cell
	var widths [16]uint16
	depth := 0
	for {
		var n, end uint
		var ok bool
		if branch.flags&(cellFlagLazy|cellFlagSpecial) == 0 && branch.meta == nil && branch.bitsSz >= 2 {
			first := branch.data[0]
			if first < 0x40 {
				end = 2
				ok = true
			} else if first&0xc0 == 0x80 && len(branch.data) >= 2 {
				n, end = longDictEdge(branch.data, remaining)
				ok = n <= remaining && end <= uint(branch.bitsSz)
			} else if first < 0x7f {
				n = uint(bits.LeadingZeros8(^(first << 1)))
				end = 2 + 2*n
				ok = n <= remaining && end <= uint(branch.bitsSz)
			} else {
				n, end, ok = dictLabelBounds(branch.data, uint(branch.bitsSz), remaining)
			}
			ok = ok && (n == remaining || branch.refsCount() >= 2)
		}
		if ok && n < remaining && depth < len(right) {
			remaining -= n + 1
			right[depth], widths[depth] = branch.refs[1], uint16(remaining)
			depth++
			branch = branch.refs[0]
			continue
		}
		var cont bool
		var err error
		if ok && n == remaining {
			cont, err = fn(Slice{cell: branch, bitStart: uint16(end), bitEnd: branch.bitsSz, refEnd: uint8(branch.refsCount())})
		} else {
			cont, err = forEachDictLeafValueSlow(branch, remaining, fn)
		}
		if err != nil || !cont || depth == 0 {
			return cont, err
		}
		depth--
		branch, remaining = right[depth], uint(widths[depth])
	}
}

func forEachDictLeafValueSlow(branch *Cell, remaining uint, fn func(value Slice) (bool, error)) (bool, error) {
	var node fixedDictNode
	err := node.load(branch, remaining, branch.Trace())
	if err != nil {
		return false, err
	}
	if err = node.rejectSpecial("dict"); err != nil {
		return false, err
	}
	if node.isLeaf(remaining) {
		return fn(node.loader)
	}

	childRemaining := node.nextKeyBits(remaining)
	left, err := node.ref(0)
	if err != nil {
		return false, err
	}
	cont, err := forEachDictLeafValue(left, childRemaining, fn)
	if err != nil || !cont {
		return cont, err
	}
	right, err := node.ref(1)
	if err != nil {
		return false, err
	}
	return forEachDictLeafValue(right, childRemaining, fn)
}

func countFixedDictLeaves(root *Cell, remaining uint) (int, error) {
	return countDictLeaves(root, remaining, 0)
}

// A bounded capacity probe never invokes a loader or spends the budget.
// A full binary tree with n leaves requires 2*n-1 visits. Bound the probe
// even for a graph where many logical paths lead to one cell.
func dictRangeCapacity(root *Cell, width uint, budget *DictWalkBudget) int {
	if root == nil || width > maxDictKeyBits || budget == nil || *budget <= 0 {
		return 0
	}
	limit := min(16384, 1+(int(*budget)-1)/2)
	n, _ := countDictLeaves(root, width, limit)
	return n
}

// shortLabelRun counts the unary length of a nonempty short label
// whose terminator fits in the first byte (0x40 <= first < 0x7f).
// The common prefixes 010 and 0110 encode lengths one and two.
func shortLabelRun(first byte) uint {
	if first < 0x60 {
		return 1
	}
	if first < 0x70 {
		return 2
	}
	return uint(bits.LeadingZeros8(^(first << 1)))
}

// A zero limit enables the complete count, including the general parser.
func countDictLeaves(root *Cell, remaining uint, limit int) (int, error) {
	if remaining > maxDictKeyBits {
		return countFixedDictLeavesSlow(root, remaining)
	}
	// A binary trie with m forks has m+1 leaves. Only pending right
	// children need space. Defer unusual subtrees to the traced parser.
	var right [16]*Cell
	var width [16]uint16
	// Each additional fork consumes one leaf slot. In a bounded
	// probe zero means the next leaf would exceed the limit. The
	// unlimited count starts at zero and grows towards negative values.
	depth, free := uint(0), limit
	for {
		var n uint
		flags := root.flags
		if flags&(cellFlagLazy|cellFlagSpecial) != 0 || root.meta != nil || root.bitsSz < 2 {
			goto other
		}
		if first := root.data[0]; first >= 0x40 {
			if first&0xc0 == 0x80 && len(root.data) >= 2 {
				w := uint(bits.Len(remaining))
				n = uint(binary.BigEndian.Uint16(root.data)&0x3fff) >> ((14 - w) & 15)
				// A complete long suffix ends the branch here.
				if n == remaining && n+w+2 <= uint(root.bitsSz) {
					goto pop
				}
				if n > remaining || n+w+2 > uint(root.bitsSz) {
					goto other
				}
			} else if first < 0x7f {
				n = shortLabelRun(first)
				if n > remaining || 2+n*2 > uint(root.bitsSz) {
					goto other
				}
			} else {
				var ok bool
				n, _, ok = dictLabelBounds(root.data, uint(root.bitsSz), remaining)
				if !ok {
					goto other
				}
			}
		}
		if n == remaining {
			goto pop
		}
		// The lazy flag has already been excluded, so the high bits
		// count references. A fork needs both children.
		if flags < (2<<cellFlagRefsNumShift) || depth >= uint(len(right)) {
			goto other
		}
		remaining -= n + 1
		right[depth], width[depth] = root.refs[1], uint16(remaining)
		depth++
		free--
		if free == 0 {
			return 0, nil
		}
		root = root.refs[0]
		continue
	other:
		if limit != 0 {
			return 0, nil
		}
		{
			sub, err := countFixedDictLeavesSlow(root, remaining)
			if err != nil {
				return 0, err
			}
			free -= sub - 1
		}
	pop:
		if depth == 0 {
			return limit - free + 1, nil
		}
		depth--
		root, remaining = right[depth], uint(width[depth])
	}
}

func countFixedDictLeavesSlow(root *Cell, remaining uint) (int, error) {
	var node fixedDictNode
	err := node.load(root, remaining, root.Trace())
	if err != nil {
		return 0, err
	}
	if err = node.rejectSpecial("dict"); err != nil {
		return 0, err
	}
	if node.isLeaf(remaining) {
		return 1, nil
	}

	childRemaining := node.nextKeyBits(remaining)
	left, err := node.ref(0)
	if err != nil {
		return 0, err
	}
	leftCount, err := countFixedDictLeaves(left, childRemaining)
	if err != nil {
		return 0, err
	}
	right, err := node.ref(1)
	if err != nil {
		return 0, err
	}
	rightCount, err := countFixedDictLeaves(right, childRemaining)
	if err != nil {
		return 0, err
	}
	return leftCount + rightCount, nil
}

// countFixedDictLeavesResolved counts leaves like countFixedDictLeaves, but
// resolves special nodes through the walk and validates every fork shape.
func countFixedDictLeavesResolved(root *Cell, remaining uint, walk dictWalk) (int, error) {
	if n, _, ok := plainDictEdge(root, remaining, walk.lenient); ok {
		if n == remaining {
			return 1, nil
		}
		next := remaining - n - 1
		a, err := countFixedDictLeavesResolved(root.refs[0], next, walk)
		if err != nil {
			return 0, err
		}
		b, err := countFixedDictLeavesResolved(root.refs[1], next, walk)
		if err != nil {
			return 0, err
		}
		return a + b, nil
	}

	var node fixedDictNode
	err := node.load(root, remaining, root.Trace())
	if err != nil {
		return 0, err
	}
	if err = node.resolveIfSpecial(remaining, root.Trace(), walk.resolver); err != nil {
		return 0, err
	}
	if err = node.rejectSpecial("dict"); err != nil {
		return 0, err
	}
	if err = node.validateForkShape(remaining, walk.lenient); err != nil {
		return 0, err
	}
	if node.isLeaf(remaining) {
		return 1, nil
	}

	childRemaining := node.nextKeyBits(remaining)
	left, err := node.ref(0)
	if err != nil {
		return 0, err
	}
	leftCount, err := countFixedDictLeavesResolved(left, childRemaining, walk)
	if err != nil {
		return 0, err
	}
	right, err := node.ref(1)
	if err != nil {
		return 0, err
	}
	rightCount, err := countFixedDictLeavesResolved(right, childRemaining, walk)
	if err != nil {
		return 0, err
	}
	return leftCount + rightCount, nil
}

func forEachPlainDictRefValue(branch *Cell, remaining uint, fn func(*Cell) error, resolver DictSpecialResolver) (int, error) {
	if remaining > maxDictKeyBits {
		return forEachPlainDictRefValueSlow(branch, remaining, fn, resolver)
	}
	// A reference-only trie has no payload bits after any label.
	// Keep the deferred right edges on the stack. Hand deeper or
	// nonresident subtrees to the traced parser before any callback.
	var right [16]*Cell
	var widths [16]uint16
	depth, count := 0, 0
	for {
		var n, end uint
		if branch.meta != nil || branch.flags&(cellFlagLazy|cellFlagSpecial) != 0 || branch.bitsSz < 2 {
			goto other
		}
		if first := branch.data[0]; first < 0x40 {
			end = 2
		} else if first&0xc0 == 0x80 && len(branch.data) >= 2 {
			width := uint(bits.Len(remaining))
			n = uint(binary.BigEndian.Uint16(branch.data)&0x3fff) >> ((14 - width) & 15)
			end = n + 2 + width
		} else if first < 0x7f {
			n = shortLabelRun(first)
			end = 2 + 2*n
		} else {
			var ok bool
			n, end, ok = dictLabelBounds(branch.data, uint(branch.bitsSz), remaining)
			if !ok {
				goto other
			}
		}
		if end != uint(branch.bitsSz) {
			goto other
		}
		if n == remaining {
			if branch.refsCount() != 1 {
				goto other
			}
			if fn != nil {
				if err := fn(branch.refs[0]); err != nil {
					return 0, err
				}
			}
			count++
			goto pop
		}
		if n > remaining || branch.refsCount() != 2 || depth == len(right) {
			goto other
		}
		remaining -= n + 1
		right[depth], widths[depth] = branch.refs[1], uint16(remaining)
		depth++
		branch = branch.refs[0]
		continue
	other:
		{
			part, err := forEachPlainDictRefValueSlow(branch, remaining, fn, resolver)
			if err != nil {
				return 0, err
			}
			count += part
		}
	pop:
		if depth == 0 {
			return count, nil
		}
		depth--
		branch, remaining = right[depth], uint(widths[depth])
	}
}

func forEachPlainDictRefValueSlow(branch *Cell, remaining uint, fn func(value *Cell) error, resolver DictSpecialResolver) (int, error) {
	var node fixedDictNode
	err := node.load(branch, remaining, branch.Trace())
	if err != nil {
		return 0, err
	}
	if err = node.resolveIfSpecial(remaining, branch.Trace(), resolver); err != nil {
		return 0, err
	}
	if err = node.rejectSpecial("dict"); err != nil {
		return 0, err
	}
	if err = node.validateForkShape(remaining, false); err != nil {
		return 0, err
	}
	if node.isLeaf(remaining) {
		if node.loader.BitsLeft() != 0 || node.loader.RefsNum() != 1 {
			return 0, fmt.Errorf("invalid dict ref value: %d data bits, %d refs", node.loader.BitsLeft(), node.loader.RefsNum())
		}
		ref, err := node.ref(0)
		if err != nil {
			return 0, err
		}
		if fn != nil {
			if err = fn(ref); err != nil {
				return 0, err
			}
		}
		return 1, nil
	}

	if node.loader.BitsLeft() != 0 || node.loader.RefsNum() != 2 {
		return 0, fmt.Errorf("invalid dict fork node: %d data bits, %d refs", node.loader.BitsLeft(), node.loader.RefsNum())
	}

	childRemaining := node.nextKeyBits(remaining)
	left, err := node.ref(0)
	if err != nil {
		return 0, err
	}
	leftCount, err := forEachPlainDictRefValue(left, childRemaining, fn, resolver)
	if err != nil {
		return 0, err
	}
	right, err := node.ref(1)
	if err != nil {
		return 0, err
	}
	rightCount, err := forEachPlainDictRefValue(right, childRemaining, fn, resolver)
	if err != nil {
		return 0, err
	}
	return leftCount + rightCount, nil
}

func mergeFixedDictSurvivor(parent fixedDictNode, edge uint64, survivor *Cell, remaining uint, trace *Trace) (*Cell, error) {
	childRemaining := parent.nextKeyBits(remaining)
	var child fixedDictNode
	err := child.load(survivor, childRemaining, survivor.Trace())
	if err != nil {
		return nil, err
	}
	if err = child.rejectSpecial("dict"); err != nil {
		return nil, err
	}
	return mergeFixedDictSurvivorNode(parent, edge, child, remaining, trace)
}

// mergeFixedDictSurvivorResolved merges like mergeFixedDictSurvivor, but
// resolves a special survivor through the walk and validates its fork shape.
func mergeFixedDictSurvivorResolved(parent fixedDictNode, edge uint64, survivor *Cell, remaining uint, walk dictWalk) (*Cell, error) {
	childRemaining := parent.nextKeyBits(remaining)
	var child fixedDictNode
	err := child.load(survivor, childRemaining, survivor.Trace())
	if err != nil {
		return nil, err
	}
	if err = child.resolveIfSpecial(childRemaining, survivor.Trace(), walk.resolver); err != nil {
		return nil, err
	}
	if err = child.rejectSpecial("dict"); err != nil {
		return nil, err
	}
	if err = child.validateForkShape(childRemaining, walk.lenient); err != nil {
		return nil, err
	}
	return mergeFixedDictSurvivorNode(parent, edge, child, remaining, walk.trace)
}

func mergeFixedDictSurvivorNode(parent fixedDictNode, edge uint64, child fixedDictNode, remaining uint, trace *Trace) (*Cell, error) {
	label := BeginCell()
	parentLabel := parent.labelSlice()
	var err error
	if err = label.storeSliceFromSlice(&parentLabel, parent.labelLen); err != nil {
		return nil, err
	}
	if err = label.StoreUInt(edge, 1); err != nil {
		return nil, err
	}
	childLabel := child.labelSlice()
	if err = label.storeSliceFromSlice(&childLabel, child.labelLen); err != nil {
		return nil, err
	}

	var payload Builder
	child.loader.ToBuilderInto(&payload)
	return storeDictNodeTraced(builderSliceView(label), &payload, remaining, trace)
}

func extractPrefixSubdictRoot(root *Cell, keySz uint, prefix *Cell, removePrefix bool, walk dictWalk) (*Cell, bool, error) {
	if root == nil {
		return nil, false, nil
	}

	var prefixSlice Slice
	if prefix == nil {
		return extractPrefixSubdictRootSlice(root, keySz, prefixSlice, removePrefix, nil, walk)
	}
	if err := prefix.BeginParseInto(&prefixSlice); err != nil {
		return nil, false, fmt.Errorf("failed to load prefix: %w", err)
	}
	return extractPrefixSubdictRootSlice(root, keySz, prefixSlice, removePrefix, prefix, walk)
}

func extractPrefixSubdictRootSlice(root *Cell, keySz uint, prefix Slice, removePrefix bool, reloadPrefix *Cell, walk dictWalk) (*Cell, bool, error) {
	if root == nil {
		return nil, false, nil
	}
	root = root.withTraceCombined(walk.trace)

	prefixLen := prefix.BitsLeft()
	if prefixLen == 0 {
		return root, false, nil
	}

	if prefixLen > keySz {
		return nil, true, nil
	}

	prefixStart := prefix
	consumed := uint(0)
	branch := root
	for {
		if branch == nil {
			return nil, true, nil
		}
		var node fixedDictNode
		err := node.load(branch, keySz-consumed, branch.Trace())
		if err != nil {
			return nil, false, err
		}
		if err = node.resolveIfSpecial(keySz-consumed, branch.Trace(), walk.resolver); err != nil {
			return nil, false, err
		}
		if err = node.rejectSpecial("dict"); err != nil {
			return nil, false, err
		}
		if err = node.validateForkShape(keySz-consumed, walk.lenient); err != nil {
			return nil, false, err
		}

		toMatch := prefixLen - consumed
		if toMatch > node.labelLen {
			toMatch = node.labelLen
		}

		nodeLabel := node.labelSlice()
		matched, err := consumeCommonPrefix(&nodeLabel, &prefix, toMatch)
		if err != nil {
			return nil, false, err
		}
		if matched < toMatch {
			return nil, true, nil
		}

		if consumed+node.labelLen < prefixLen {
			idx, err := prefix.LoadUInt(1)
			if err != nil {
				return nil, false, err
			}
			consumed += node.labelLen + 1
			branch, err = node.ref(int(idx))
			if err != nil {
				return nil, false, err
			}
			continue
		}

		if !removePrefix {
			if consumed == 0 {
				return branch, false, nil
			}

			prefixLoader := prefixStart
			if reloadPrefix != nil {
				if err := reloadPrefix.BeginParseInto(&prefixLoader); err != nil {
					return nil, false, fmt.Errorf("failed to load prefix: %w", err)
				}
			}

			combined := BeginCell()
			if err = prefixLoader.loadSliceInto(combined.data[:], consumed, false); err != nil {
				return nil, false, err
			}
			combined.bitsSz = consumed

			combinedLabel := node.labelSlice()
			if err = combined.storeSliceFromSlice(&combinedLabel, node.labelLen); err != nil {
				return nil, false, err
			}
			var payload Builder
			node.loader.ToBuilderInto(&payload)
			subdict, err := storeDictNodeTraced(builderSliceView(combined), &payload, keySz, walk.trace)
			return subdict, true, err
		}

		suffixLabel := node.labelSlice()
		suffix := &suffixLabel
		if prefixLen > consumed {
			if err := suffix.SkipBits(prefixLen - consumed); err != nil {
				return nil, false, err
			}
		}
		var payload Builder
		node.loader.ToBuilderInto(&payload)
		subdict, err := storeDictNodeTraced(suffix, &payload, keySz-prefixLen, walk.trace)
		return subdict, true, err
	}
}

// The two child descents share one private key buffer. Starting the
// next branch replaces the direction and clears the rest of that byte.
// Every subsequent label overwrites the bytes below the new prefix.
func (b *Builder) setDictBranch(pos, bit uint) error {
	if pos >= maxDictKeyBits {
		return ErrNotFit1023
	}
	q := &b.data[pos/8]
	shift := 7 - (pos & 7)
	*q = (*q & (0xfe << shift)) | byte(bit)<<shift
	b.bitsSz = pos + 1
	return nil
}

// A sibling starts at its parent's prefix and replaces everything below.
// The restart happens just before descent, so neither the leaf nor an
// early return has to restore the builder while unwinding.
func (n *fixedDictNode) appendPrefix(b *Builder, remaining uint) error {
	size := n.labelLen
	if size == 0 {
		return nil
	}
	width := b.bitsSz + size
	if width > maxDictKeyBits {
		return ErrNotFit1023
	}
	src, start := n.label.cell.data, uint(n.label.bitStart)
	if size <= 3 && start+size <= 8 && (b.bitsSz&7)+size <= 8 {
		bits := (src[0] << start) & (0xff << ((-size) & 7))
		p := &b.data[b.bitsSz/8]
		*p = *p&(^(byte(0xff) >> (b.bitsSz & 7))) | bits>>(b.bitsSz&7)
	} else if size == remaining && size >= 72 {
		writeDictKeyTail(b.data[:(width+7)/8], width, b.bitsSz, src, start)
	} else {
		appendBitRange(b.data[:], b.bitsSz, src, start, size)
	}
	b.bitsSz = width
	return nil
}

func (b *Builder) filterKey() *Cell {
	return ownedDictKey(b.data[:b.usedBytes()], b.bitsSz)
}
