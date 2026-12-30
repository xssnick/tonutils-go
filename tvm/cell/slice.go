package cell

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"math/bits"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/internal/bigint"
)

type Slice struct {
	cell  *Cell
	trace *Trace

	bitStart uint16
	bitEnd   uint16
	refStart uint8
	refEnd   uint8

	forceCopyOnToCell bool
}

func newSliceFromCell(c *Cell, trace *Trace) *Slice {
	return &Slice{
		cell:   c,
		trace:  trace,
		bitEnd: c.bitsSz,
		refEnd: uint8(c.refsCount()),
	}
}

// cursor and restoreCursor name the read position of the slice so a partially
// consumed load can put it back. Both fields are small integers, so this is a
// register pair rather than a copy of the Slice.
func (c *Slice) cursor() (uint16, uint8) {
	return c.bitStart, c.refStart
}

func (c *Slice) restoreCursor(bitPos uint16, refPos uint8) {
	c.bitStart, c.refStart = bitPos, refPos
}

func (c *Slice) refCellAt(i int) (*Cell, error) {
	refView := newCellRefView(c.cell)
	return refView.boundaryRef(int(c.refStart) + i)
}

func (c *Slice) boundaryRefCellAt(i int) *Cell {
	refView := newCellRefView(c.cell)
	ref, _ := refView.boundaryRef(int(c.refStart) + i)
	return ref
}

func (c *Slice) peekRefCellAt(i int) (*Cell, error) {
	if i >= 0 && i < c.RefsNum() && c.trace == nil && !c.cell.IsVirtualized() {
		return c.cell.refs[int(c.refStart)+i], nil
	}
	ref, trace, err := c.refAndTraceAt(i)
	if err != nil || c.trace == nil {
		return ref, err
	}
	return ref.WithTrace(trace), nil
}

func (c *Slice) refAndTraceAt(i int) (*Cell, *Trace, error) {
	if i < 0 {
		return nil, nil, ErrNegative
	}
	if i >= c.RefsNum() {
		return nil, nil, ErrNoMoreRefs
	}

	j := int(c.refStart) + i
	var ref *Cell
	if !c.cell.IsVirtualized() {
		ref = c.cell.refs[j]
	} else {
		var err error
		ref, err = c.refCellAt(i)
		if err != nil {
			return nil, nil, err
		}
	}
	if c.trace != nil {
		return ref, c.trace.Child(j), nil
	}
	return ref, ref.Trace(), nil
}

func (c *Slice) withChildTrace(ref *Cell, refIdx int) *Cell {
	if c.trace == nil || ref == nil {
		return ref
	}
	return ref.WithTrace(c.trace.Child(refIdx))
}

func (c *Slice) loadRefCell(advance bool) (*Cell, error) {
	if c.refStart < c.refEnd && c.trace == nil && !c.cell.IsVirtualized() {
		ref := c.cell.refs[c.refStart]
		if advance {
			c.refStart++
		}
		return ref, nil
	}
	ref, err := c.peekRefCellAt(0)
	if err != nil {
		return nil, err
	}

	if advance {
		c.refStart++
	}
	return ref, nil
}

func (c *Slice) loadRefInto(dst *Slice, advance bool) error {
	if c.refStart < c.refEnd && c.trace == nil && !c.cell.IsVirtualized() {
		ref := c.cell.refs[c.refStart]
		if advance {
			c.refStart++
		}
		// A child can carry its own trace even when the parent has none.
		if ref.tryParseOrdinary(dst, ref.Trace()) {
			return nil
		}
		return ref.BeginParseInto(dst)
	}
	ref, trace, err := c.refAndTraceAt(0)
	if err != nil {
		return err
	}

	if advance {
		c.refStart++
	}
	return ref.beginParseIntoWithTrace(dst, trace)
}

func (c *Slice) MustLoadRef() *Slice {
	r, err := c.LoadRef()
	if err != nil {
		panic(err)
	}
	return r
}

func (c *Slice) LoadRef() (*Slice, error) {
	ref := new(Slice)
	if err := c.LoadRefInto(ref); err != nil {
		return nil, err
	}
	return ref, nil
}

// LoadRefInto loads and advances past the next reference, parsing it into dst
// without allocating a Slice. The child trace is carried by dst instead of
// being materialized in a copied Cell. dst must not alias c.
func (c *Slice) LoadRefInto(dst *Slice) error {
	return c.loadRefInto(dst, true)
}

func (c *Slice) PreloadRef() (*Slice, error) {
	ref := new(Slice)
	if err := c.PreloadRefInto(ref); err != nil {
		return nil, err
	}
	return ref, nil
}

// PreloadRefInto parses the next reference into dst without advancing c or
// allocating a Slice. dst must not alias c.
func (c *Slice) PreloadRefInto(dst *Slice) error {
	return c.loadRefInto(dst, false)
}

func (c *Slice) LoadRefCell() (*Cell, error) {
	return c.loadRefCell(true)
}

func (c *Slice) PreloadRefCell() (*Cell, error) {
	return c.loadRefCell(false)
}

func (c *Slice) PeekRefCell() (*Cell, error) {
	return c.peekRefCellAt(0)
}

func (c *Slice) MustLoadMaybeRef() *Slice {
	r, err := c.LoadMaybeRef()
	if err != nil {
		panic(err)
	}
	return r
}

// LoadMaybeRef loads a maybe-reference, returning nil when the tag says there
// is no reference. A present tag with no reference behind it rolls the tag bit
// back, leaving c where it was before the call.
func (c *Slice) LoadMaybeRef() (*Slice, error) {
	bitPos, refPos := c.cursor()
	has, err := c.LoadBoolBit()
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, nil
	}

	ref := new(Slice)
	if err = c.PreloadRefInto(ref); err != nil {
		c.restoreCursor(bitPos, refPos)
		return nil, err
	}
	c.refStart++
	return ref, nil
}

// LoadMaybeRefInto loads a maybe-reference into dst. It reports whether the
// reference was present and does not allocate. A tag saying there is no
// reference resets dst; a present tag with no reference behind it resets dst
// and rolls the tag bit back, leaving c where it was before the call; a
// missing tag leaves both dst and c unchanged. dst must not alias c.
func (c *Slice) LoadMaybeRefInto(dst *Slice) (bool, error) {
	bitPos, refPos := c.cursor()
	has, err := c.LoadBoolBit()
	if err != nil {
		return false, err
	}

	if !has {
		*dst = Slice{}
		return false, nil
	}

	if err := c.PreloadRefInto(dst); err != nil {
		c.restoreCursor(bitPos, refPos)
		*dst = Slice{}
		return false, err
	}
	c.refStart++
	return true, nil
}

func (c *Slice) RefsNum() int {
	return int(c.refEnd - c.refStart)
}

func (c *Slice) BitAt(offset uint) (uint8, error) {
	left := c.BitsLeft()
	if offset >= left {
		return 0, ErrNotEnoughData(int(left), int(offset+1))
	}

	bitPos := uint(c.bitStart) + offset
	byteIdx := bitPos / 8
	bitIdx := 7 - (bitPos % 8)
	return (c.cell.data[byteIdx] >> bitIdx) & 1, nil
}

func (c *Slice) SkipBits(bits uint) error {
	left := c.BitsLeft()
	if left < bits {
		return ErrNotEnoughData(int(left), int(bits))
	}

	c.bitStart += uint16(bits)
	return nil
}

func (c *Slice) SkipBitsAndRefs(bits uint, refs int) error {
	if refs < 0 || c.RefsNum() < refs {
		return ErrNoMoreRefs
	}

	left := c.BitsLeft()
	if left < bits {
		return ErrNotEnoughData(int(left), int(bits))
	}

	c.bitStart += uint16(bits)
	c.refStart += uint8(refs)
	return nil
}

func (c *Slice) FetchSubslice(bits uint, refs int) (*Slice, error) {
	out := new(Slice)
	if err := c.FetchSubsliceInto(out, bits, refs); err != nil {
		return nil, err
	}
	return out, nil
}

// FetchSubsliceInto copies the requested leading view into dst and advances c
// without allocating a Slice. dst must not alias c.
func (c *Slice) FetchSubsliceInto(dst *Slice, bits uint, refs int) error {
	if err := c.PreloadSubsliceInto(dst, bits, refs); err != nil {
		return err
	}
	c.bitStart = dst.bitEnd
	c.refStart = dst.refEnd
	return nil
}

func (c *Slice) PreloadSubslice(bits uint, refs int) (*Slice, error) {
	out := new(Slice)
	if err := c.PreloadSubsliceInto(out, bits, refs); err != nil {
		return nil, err
	}
	return out, nil
}

// PreloadSubsliceInto copies the requested leading view into dst without
// advancing c or allocating a Slice. dst must not alias c.
func (c *Slice) PreloadSubsliceInto(dst *Slice, bits uint, refs int) error {
	if refs < 0 || c.RefsNum() < refs {
		return ErrNoMoreRefs
	}

	left := c.BitsLeft()
	if left < bits {
		return ErrNotEnoughData(int(left), int(bits))
	}
	*dst = Slice{
		cell:              c.cell,
		trace:             c.trace,
		bitStart:          c.bitStart,
		bitEnd:            c.bitStart + uint16(bits),
		refStart:          c.refStart,
		refEnd:            c.refStart + uint8(refs),
		forceCopyOnToCell: c.forceCopyOnToCell,
	}
	return nil
}

func (c *Slice) MustLoadCoins() uint64 {
	r, err := c.LoadCoins()
	if err != nil {
		panic(err)
	}
	return r
}

func (c *Slice) LoadCoins() (uint64, error) {
	left := c.BitsLeft()
	if left < 4 {
		return 0, ErrNotEnoughData(int(left), 4)
	}

	start := uint(c.bitStart)
	data := c.cell.data
	shift := start & 7
	var word uint64
	if start/8+8 <= uint(len(data)) {
		p := data[start/8:]
		word = binary.BigEndian.Uint64(p) << shift
		// Four length bits and at most 56 payload bits can cross the
		// word boundary only at offsets 5, 6 and 7.
		if shift > 4 && len(p) > 8 {
			word |= uint64(p[8]) >> (8 - shift)
		}
	} else {
		word = loadEndingWord(data) << endingWordShift(data, start)
	}

	// The first four bits give the byte length. At most seven payload
	// bytes fit in the rest of the window.
	n := uint(word>>60) * 8
	if left < 4+n {
		return 0, ErrNotEnoughData(int(left-4), int(n))
	}
	if n == 0 {
		c.bitStart += 4
		return 0, nil
	}
	if n <= 56 {
		c.bitStart += uint16(4 + n)
		return word << 4 >> ((64 - n) & 63), nil
	}
	return c.loadLongCoins(n, word)
}

// loadLongCoins reads the low 64 bits after checking any leading bytes.
func (c *Slice) loadLongCoins(n uint, word uint64) (uint64, error) {
	start := uint(c.bitStart)
	data := c.cell.data
	if n > 64 && word<<4>>((128-n)&63) != 0 {
		return 0, ErrTooBigValue
	}
	pos := start + 4 + n - 64
	raw := data[pos/8:]
	off := pos & 7
	v := binary.BigEndian.Uint64(raw)
	if off != 0 {
		v = v<<off | uint64(raw[8])>>(8-off)
	}
	c.bitStart += uint16(n + 4)
	return v, nil
}

func (c *Slice) MustLoadBigCoins() *big.Int {
	r, err := c.LoadBigCoins()
	if err != nil {
		panic(err)
	}
	return r
}

func (c *Slice) LoadBigCoins() (*big.Int, error) {
	// varInt 16 https://github.com/ton-blockchain/ton/blob/24dc184a2ea67f9c47042b4104bbb4d82289fac1/crypto/block/block-parse.cpp#L319
	return c.LoadVarUInt(16)
}

func (c *Slice) loadBigCoinsInto(dst *big.Int) error {
	ln, err := c.LoadUInt(4)
	if err != nil {
		return err
	}
	if ln >= 16 {
		return ErrTooBigValue
	}
	return c.LoadBigUIntInto(dst, uint(ln*8))
}

func (c *Slice) MustLoadUInt(sz uint) uint64 {
	res, err := c.LoadUInt(sz)
	if err != nil {
		panic(err)
	}
	return res
}

func (c *Slice) MustPreloadUInt(sz uint) uint64 {
	res, err := c.PreloadUInt(sz)
	if err != nil {
		panic(err)
	}
	return res
}

func (c *Slice) LoadUInt(sz uint) (uint64, error)    { return c.loadUintFast(sz, false) }
func (c *Slice) PreloadUInt(sz uint) (uint64, error) { return c.loadUintFast(sz, true) }

// loadExtendedWord reads a field wider than 64 bits. It fits in the
// requested machine word if every discarded bit is zero (unsigned)
// or equal to bit 63 of the result (signed). Check before advancing.
// Restrict the width to 256 bits, or 257 for a signed value.
func (c *Slice) loadExtendedWord(sz uint, signed, preload bool) (uint64, error) {
	if sz > 256 && (!signed || sz > 257) {
		return 0, ErrTooBigSize
	}
	if uint(c.bitStart)+sz > uint(c.bitEnd) {
		left := c.BitsLeft()
		return 0, ErrNotEnoughData(int(left), int(sz))
	}

	start := uint(c.bitStart)
	p := c.cell.data[start/8:]
	skip := start & 7
	span := sz - 64 + skip
	q := p[span>>3:]
	v := binary.BigEndian.Uint64(q)
	if shift := span & 7; shift != 0 {
		v = v<<shift | uint64(q[8])>>((-span)&7)
	}
	var sign uint64
	if signed {
		sign = uint64(int64(v) >> 63)
	}
	// Every discarded bit has to match the sign bit. The byte order
	// of a whole word does not matter when testing for all zeros or ones.
	bad := (binary.BigEndian.Uint64(p) ^ sign) << skip
	if span > 64 && bad != 0 {
		return 0, ErrTooBigValue
	}

	if span >= 192 {
		// A signed field can have 193 extension bits plus up to
		// seven leading bits. At most one byte follows three words.
		_ = p[24]
		bad |= (binary.NativeEndian.Uint64(p[8:]) ^ sign) | (binary.NativeEndian.Uint64(p[16:]) ^ sign)
		bad |= uint64(p[24]^byte(sign)) >> ((25*8 - span) & 15)
	} else if span <= 64 {
		bad >>= (-sz) & 63
	} else {
		if span > 128 {
			bad |= binary.NativeEndian.Uint64(p[8:]) ^ sign
		}
		bad |= (binary.BigEndian.Uint64(p[(span-1)/64*8:]) ^ sign) >> ((-span) & 63)
	}
	if bad != 0 {
		return 0, ErrTooBigValue
	}
	if !preload {
		c.bitStart = uint16(start + sz)
	}
	return v, nil
}

// PreloadUInt64Padded reads a big-endian prefix without advancing c.
// Bits past the current window are zero.
func (c *Slice) PreloadUInt64Padded() uint64 {
	n := c.BitsLeft()
	if n == 0 {
		return 0
	}
	start := uint(c.bitStart)
	data := c.cell.data
	shift := start & 7
	var word uint64
	if start/8+8 < uint(len(data)) {
		p := data[start/8:]
		word = binary.BigEndian.Uint64(p)
		if shift != 0 {
			word = word<<shift | uint64(p[8])>>(8-shift)
		}
	} else {
		word = loadEndingWord(data) << endingWordShift(data, start)
	}
	if n >= 64 {
		return word
	}
	return word & (^uint64(0) << ((-n) & 63))
}

// PreloadUInt16Padded reads a big-endian prefix without advancing c,
// filling bits beyond the end of the current window with zeroes.
func (c *Slice) PreloadUInt16Padded() uint16 {
	pos := uint(c.bitStart)
	n := uint(c.bitEnd) - pos
	if n == 0 {
		return 0
	}
	data := c.cell.data
	off := int(pos >> 3)
	shift := pos & 7
	var v uint16
	l := len(data)
	if off+2 < l {
		p := data[off:]
		_ = p[2]
		v = binary.BigEndian.Uint16(p)
		if shift != 0 {
			v = v<<shift | uint16(p[2])>>((-shift)&7)
		}
	} else if off+1 < l {
		v = binary.BigEndian.Uint16(data[off:]) << shift
	} else {
		v = uint16(data[off]) << (8 + shift)
	}
	// The slice may end before the cell data does.
	if n < 16 {
		v &= 0xffff << ((-n) & 15)
	}
	return v
}

func (c *Slice) MustLoadInt(sz uint) int64 {
	res, err := c.LoadInt(sz)
	if err != nil {
		panic(err)
	}
	return res
}

func (c *Slice) LoadInt(sz uint) (int64, error) {
	if sz > 64 {
		v, err := c.loadExtendedWord(sz, true, false)
		return int64(v), err
	}
	if left := c.BitsLeft(); sz > left {
		return 0, ErrNotEnoughData(int(left), int(sz))
	}
	if sz == 0 {
		return 0, nil
	}
	start := uint(c.bitStart)
	data := c.cell.data
	var word uint64
	shift := start & 7
	off := start >> 3
	if int(off) < len(data)-8 {
		p := data[off:]
		word = binary.BigEndian.Uint64(p) << shift
		// Short fields fit in one word even at a nonzero bit offset.
		if sz > 56 {
			word |= uint64(p[8]) >> ((8 - shift) & 15)
		}
	} else {
		word = loadEndingWord(data) << endingWordShift(data, start)
	}
	c.bitStart += uint16(sz)
	return int64(word) >> ((64 - sz) & 63), nil
}

func (c *Slice) MustLoadBoolBit() bool {
	r, err := c.LoadBoolBit()
	if err != nil {
		panic(err)
	}
	return r
}

func (c *Slice) LoadBoolBit() (bool, error) {
	if c.bitStart >= c.bitEnd {
		return false, ErrNotEnoughData(0, 1)
	}

	bitPos := c.bitStart
	bit := (c.cell.data[bitPos/8] >> (7 - (bitPos % 8))) & 1
	c.bitStart++
	return bit == 1, nil
}

func (c *Slice) MustLoadBigUInt(sz uint) *big.Int {
	r, err := c.LoadBigUInt(sz)
	if err != nil {
		panic(err)
	}
	return r
}

func (c *Slice) MustPreloadBigUInt(sz uint) *big.Int {
	r, err := c.PreloadBigUInt(sz)
	if err != nil {
		panic(err)
	}
	return r
}

// loadEndingWord reads the last eight bytes as a big-endian integer.
// Shorter cells are left-padded with zeros. Two overlapping reads
// cover 2..7 bytes and stay inside the backing slice.
func loadEndingWord(data []byte) uint64 {
	n := len(data)
	if n >= 8 {
		return binary.BigEndian.Uint64(data[n-8:])
	}
	if n >= 4 {
		return uint64(binary.BigEndian.Uint32(data[n-4:])) | uint64(binary.BigEndian.Uint32(data))<<((n*8)&31)
	}
	if n >= 2 {
		return uint64(binary.BigEndian.Uint16(data[n-2:])) | uint64(data[0])<<(((n-1)*8)&31)
	}
	return uint64(data[0])
}

// endingWordShift locates start in the last word, including its left
// padding. The distance to the end of data is in [1,64], so subtracting
// that distance modulo 64 also handles a start on the word boundary.
func endingWordShift(data []byte, start uint) uint {
	return (start - uint(len(data))*8) & 63
}

// readHighWord returns up to 64 bits at the high end of a word.
// The caller has checked that the requested field fits the slice.
func readHighWord(p []byte, shift, n uint) uint64 {
	v := binary.BigEndian.Uint64(p) << shift
	if shift+n > 64 {
		v |= uint64(p[8]) >> ((8 - shift) & 7)
	}
	return v
}

func (c *Slice) loadUintFast(sz uint, preload bool) (uint64, error) {
	if sz > 64 {
		return c.loadExtendedWord(sz, false, preload)
	}
	if left := c.BitsLeft(); left < sz {
		return 0, ErrNotEnoughData(int(left), int(sz))
	}
	if sz == 0 {
		return 0, nil
	}
	start := uint(c.bitStart)
	data := c.cell.data
	var word uint64
	shift := start & 7
	off := start >> 3
	if int(off) < len(data)-8 {
		p := data[off:]
		word = binary.BigEndian.Uint64(p) << shift
		// Short fields fit in one word even at a nonzero bit offset.
		if sz > 56 {
			word |= uint64(p[8]) >> ((8 - shift) & 15)
		}
	} else {
		word = loadEndingWord(data) << endingWordShift(data, start)
	}
	if !preload {
		c.bitStart += uint16(sz)
	}
	return word >> ((64 - sz) & 63), nil
}

func (c *Slice) LoadBigUInt(sz uint) (*big.Int, error) {
	if sz > 256 {
		return nil, ErrTooBigSize
	}

	return c.readBigNumber(sz, false)
}

func (c *Slice) PreloadBigUInt(sz uint) (*big.Int, error) {
	if sz > 256 {
		return nil, ErrTooBigSize
	}

	return c.readBigNumber(sz, true)
}

// LoadBigUIntInto decodes sz bits into dst and advances the slice. Reusing dst
// avoids the allocation performed by LoadBigUInt. On error, neither dst nor
// the slice cursor is changed.
func (c *Slice) LoadBigUIntInto(dst *big.Int, sz uint) error {
	if sz > 256 {
		return ErrTooBigSize
	}
	return c.readBigNumberInto(dst, sz, false)
}

// PreloadBigUIntInto decodes sz bits into dst without advancing the slice.
// Reusing dst avoids the allocation performed by PreloadBigUInt. On error,
// dst is not changed.
func (c *Slice) PreloadBigUIntInto(dst *big.Int, sz uint) error {
	if sz > 256 {
		return ErrTooBigSize
	}
	return c.readBigNumberInto(dst, sz, true)
}

func (c *Slice) readBigNumber(sz uint, preload bool) (*big.Int, error) {
	if sz <= 64 {
		v, err := c.loadUintFast(sz, preload)
		if err != nil {
			return nil, err
		}
		return bigint.FromUint64(v), nil
	}
	return c.readBigField(sz, preload, false)
}

func (c *Slice) readBigNumberInto(dst *big.Int, sz uint, preload bool) error {
	if sz <= 64 {
		v, err := c.loadUintFast(sz, preload)
		if err != nil {
			return err
		}
		dst.SetUint64(v)
		return nil
	}
	if left := c.BitsLeft(); left < sz {
		return ErrNotEnoughData(int(left), int(sz))
	}
	if (uint(c.bitStart)|sz)&7 == 0 {
		start := uint(c.bitStart) / 8
		dst.SetBytes(c.cell.data[start : start+sz/8])
	} else {
		count := (sz + bits.UintSize - 1) / bits.UintSize
		words := dst.Bits()
		if cap(words) < int(count) {
			words = make([]big.Word, count)
		} else {
			words = words[:count]
		}
		readMagnitude(words, c.cell.data, uint(c.bitStart), sz, false)
		dst.SetBits(words)
	}
	if !preload {
		c.bitStart += uint16(sz)
	}
	return nil
}

func (c *Slice) LoadBigInt(sz uint) (*big.Int, error) {
	if sz > 257 {
		return nil, ErrTooBigSize
	}
	if sz <= 64 {
		v, err := c.LoadInt(sz)
		if err != nil {
			return nil, err
		}
		return bigint.FromInt64(v), nil
	}

	return c.readBigField(sz, false, true)
}

func (c *Slice) PreloadBigInt(sz uint) (*big.Int, error) {
	if sz > 257 {
		return nil, ErrTooBigSize
	}

	cp := *c
	return cp.LoadBigInt(sz)
}

func (c *Slice) LoadVarUInt(sz uint) (*big.Int, error) {
	if sz == 0 {
		return nil, ErrInvalidSize
	}

	lnBits := uint(bits.Len64(uint64(sz - 1)))
	ln, err := c.LoadUInt(lnBits)
	if err != nil {
		return nil, err
	}
	if ln >= uint64(sz) {
		return nil, ErrTooBigValue
	}

	value, err := c.LoadBigUInt(uint(ln * 8))
	if err != nil {
		return nil, err
	}

	return value, nil
}

func (c *Slice) LoadVarInt(sz uint) (*big.Int, error) {
	if sz == 0 {
		return nil, ErrInvalidSize
	}

	lnBits := uint(bits.Len64(uint64(sz - 1)))
	ln, err := c.LoadUInt(lnBits)
	if err != nil {
		return nil, err
	}
	if ln >= uint64(sz) {
		return nil, ErrTooBigValue
	}

	value, err := c.LoadBigInt(uint(ln * 8))
	if err != nil {
		return nil, err
	}

	return value, nil
}

func (c *Slice) MustLoadVarUInt(sz uint) *big.Int {
	s, err := c.LoadVarUInt(sz)
	if err != nil {
		panic(err)
	}
	return s
}

func (c *Slice) MustLoadVarInt(sz uint) *big.Int {
	s, err := c.LoadVarInt(sz)
	if err != nil {
		panic(err)
	}
	return s
}

func (c *Slice) MustLoadSlice(sz uint) []byte {
	s, err := c.LoadSlice(sz)
	if err != nil {
		panic(err)
	}
	return s
}

func (c *Slice) MustPreloadSlice(sz uint) []byte {
	s, err := c.PreloadSlice(sz)
	if err != nil {
		panic(err)
	}
	return s
}

func (c *Slice) LoadSlice(sz uint) ([]byte, error) {
	return c.loadSlice(sz, false)
}

func (c *Slice) PreloadSlice(sz uint) ([]byte, error) {
	return c.loadSlice(sz, true)
}

// LoadSliceInto copies sz bits into dst and advances the slice. The copied
// bits are left-aligned in dst, matching LoadSlice. It returns io.ErrShortBuffer
// when dst cannot hold the result and leaves the slice cursor unchanged on
// every error.
func (c *Slice) LoadSliceInto(dst []byte, sz uint) error {
	return c.loadSliceInto(dst, sz, false)
}

// PreloadSliceInto copies sz bits into dst without advancing the slice. The
// copied bits are left-aligned in dst, matching PreloadSlice. It returns
// io.ErrShortBuffer when dst cannot hold the result.
func (c *Slice) PreloadSliceInto(dst []byte, sz uint) error {
	return c.loadSliceInto(dst, sz, true)
}

func (c *Slice) loadSlice(sz uint, preload bool) ([]byte, error) {
	if sz == 0 {
		return []byte{}, nil
	}

	// Reject a short source before allocating the result.
	if left := c.BitsLeft(); left < sz {
		return nil, ErrNotEnoughData(int(left), int(sz))
	}

	start := uint(c.bitStart)
	if (start|sz)&7 == 0 {
		n := int(sz / 8)
		data := c.cell.data[start/8:][:n]
		dst := make([]byte, n)
		copy(dst, data)
		if !preload {
			c.bitStart += uint16(sz)
		}
		return dst, nil
	}
	loadedData := make([]byte, int((sz+7)/8))
	if err := c.loadSliceInto(loadedData, sz, preload); err != nil {
		return nil, err
	}

	return loadedData, nil
}

func (c *Slice) loadSliceInto(loadedData []byte, sz uint, preload bool) error {
	left := c.BitsLeft()
	if left < sz {
		return ErrNotEnoughData(int(left), int(sz))
	}

	outLen := int((sz + 7) / 8)
	if len(loadedData) < outLen {
		return io.ErrShortBuffer
	}
	if sz == 0 {
		return nil
	}

	startBit := uint(c.bitStart)
	startBitOffset := startBit % 8
	data := c.cell.data[startBit/8:]
	loadedData = loadedData[:outLen]
	if !preload {
		c.bitStart += uint16(sz)
	}

	if startBitOffset == 0 {
		copy(loadedData, data[:outLen])
	} else if outLen == 1 {
		v := data[0] << startBitOffset
		if startBitOffset+sz > 8 {
			v |= data[1] >> ((8 - startBitOffset) & 7)
		}
		loadedData[0] = v
	} else if outLen == 2 {
		v := binary.BigEndian.Uint16(data) << startBitOffset
		if startBitOffset+sz > 16 {
			v |= uint16(data[2]) >> ((8 - startBitOffset) & 7)
		}
		binary.BigEndian.PutUint16(loadedData, v)
	} else if outLen > 8 && outLen <= 16 && sz&7 == 0 {
		dst, src, shift, l := loadedData, data, startBitOffset, outLen
		// Read both ends before writing, including for an in-place shift.
		// If the halves overlap, the second half replaces the carry byte
		// at the end of the first. Otherwise the next word supplies it.
		x0 := binary.BigEndian.Uint64(src)
		x1 := binary.BigEndian.Uint64(src[l-8:])
		back := (-shift) & 63
		y0 := x0<<shift | x1>>back
		y1 := x1 << shift
		y1 |= uint64(src[l]) >> ((-shift) & 7)
		binary.BigEndian.PutUint64(dst, y0)
		binary.BigEndian.PutUint64(dst[l-8:], y1)
		return nil
	} else if outLen == 32 {
		_ = data[31]
		_ = loadedData[31]
		last := readHighWord(data[24:], startBitOffset, sz-192)
		binary.BigEndian.PutUint64(loadedData, shiftedFull(data, startBitOffset))
		binary.BigEndian.PutUint64(loadedData[8:], shiftedFull(data[8:], startBitOffset))
		binary.BigEndian.PutUint64(loadedData[16:], shiftedFull(data[16:], startBitOffset))
		binary.BigEndian.PutUint64(loadedData[24:], last)
	} else if outLen == 8 {
		binary.BigEndian.PutUint64(loadedData, readHighWord(data, startBitOffset, sz))
	} else if outLen < 8 {
		var v uint64
		if len(data) >= 8 {
			v = binary.BigEndian.Uint64(data)
		} else {
			v = loadShortWord(data)
		}
		v <<= startBitOffset
		if outLen >= 4 {
			binary.BigEndian.PutUint32(loadedData, uint32(v>>32))
			binary.BigEndian.PutUint32(loadedData[outLen-4:], uint32(v>>uint((8-outLen)*8)))
		} else {
			binary.BigEndian.PutUint16(loadedData, uint16(v>>48))
			loadedData[2] = byte(v >> 40)
		}
	} else {
		dst, src, shift, n := loadedData, data, startBitOffset, sz
		end := len(dst) - 8
		tail := dst[end:]
		last := binary.BigEndian.Uint64(src[end:]) << shift
		if len(src) > len(dst) {
			last |= uint64(src[len(dst)]) >> ((-shift) & 7)
		}
		last &= ^uint64(0) << (-n & 7)
		// The final word may overlap the first one. Load both before storing.
		if end > 0 && end <= 7 {
			first := binary.BigEndian.Uint64(src) << shift
			binary.BigEndian.PutUint64(dst, first)
			binary.BigEndian.PutUint64(tail, last)
			return nil
		}
		if &dst[0] == &src[0] {
			for len(dst) > 8 {
				binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(src)<<shift|uint64(src[8])>>((-shift)&7))
				dst, src = dst[8:], src[8:]
			}
		} else {
			// The following word replaces the incomplete byte of this word.
			for len(dst) > 28 {
				_ = src[28]
				binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(src)<<shift)
				binary.BigEndian.PutUint64(dst[7:], binary.BigEndian.Uint64(src[7:])<<shift)
				binary.BigEndian.PutUint64(dst[14:], binary.BigEndian.Uint64(src[14:])<<shift)
				binary.BigEndian.PutUint64(dst[21:], binary.BigEndian.Uint64(src[21:])<<shift)
				dst, src = dst[28:], src[28:]
			}
			for len(dst) > 8 {
				binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(src)<<shift)
				dst, src = dst[7:], src[7:]
			}
		}
		binary.BigEndian.PutUint64(tail, last)
		return nil
	}

	if rem := sz % 8; rem != 0 {
		loadedData[outLen-1] &= byte(0xFF << (8 - rem))
	}

	return nil
}

func (c *Slice) MustLoadAddr() *address.Address {
	a, err := c.LoadAddr()
	if err != nil {
		panic(err)
	}
	return a
}

func (c *Slice) LoadAddr() (*address.Address, error) {
	// A full addr_std without anycast has an 11-bit header and 256 bits
	// of data. Short inputs keep the individual reads and error positions.
	if c.BitsLeft() >= 267 {
		header := binary.BigEndian.Uint32(c.cell.data[c.bitStart/8:]) << (c.bitStart % 8) >> 21
		if header>>8 == 0b100 {
			addr, data := address.NewStdAddressBuffer(0, byte(header))
			start := c.bitStart + 11
			p := c.cell.data[start/8:]
			shift := uint(start & 7)
			if shift == 0 {
				*(*[32]byte)(data) = *(*[32]byte)(p)
			} else {
				_ = data[31]
				_ = p[32]
				binary.BigEndian.PutUint64(data, shiftedFull(p, shift))
				binary.BigEndian.PutUint64(data[8:], shiftedFull(p[8:], shift))
				binary.BigEndian.PutUint64(data[16:], shiftedFull(p[16:], shift))
				binary.BigEndian.PutUint64(data[24:], shiftedFull(p[24:], shift))
			}
			c.bitStart = start + 256
			return addr, nil
		}
	}

	typ, err := c.LoadUInt(2)
	if err != nil {
		return nil, err
	}

	switch typ {
	case 0:
		return address.NewAddressNone(), nil
	case 1:
		ln, err := c.LoadUInt(9)
		if err != nil {
			return nil, fmt.Errorf("failed to load len: %w", err)
		}

		data, err := c.LoadSlice(uint(ln))
		if err != nil {
			return nil, fmt.Errorf("failed to load addr data: %w", err)
		}

		return address.NewAddressExt(0, uint(ln), data), nil
	case 2:
		var anycast *address.Anycast
		isAnycast, err := c.LoadBoolBit()
		if err != nil {
			return nil, fmt.Errorf("failed to load anycast bit: %w", err)
		}

		if isAnycast {
			depth, err := c.LoadUInt(5)
			if err != nil {
				return nil, fmt.Errorf("failed to load depth: %w", err)
			}
			if depth == 0 || depth > 30 {
				return nil, fmt.Errorf("invalid anycast depth: %d", depth)
			}

			pfx, err := c.LoadSlice(uint(depth))
			if err != nil {
				return nil, fmt.Errorf("failed to load prefix: %w", err)
			}
			anycast = address.NewAnycast(uint(depth), pfx)
		}

		workchain, err := c.LoadUInt(8)
		if err != nil {
			return nil, fmt.Errorf("failed to load workchain: %w", err)
		}

		// The address and its 32 bytes come out of one allocation; loading
		// straight into that buffer is what makes the pair worth fusing.
		addr, data := address.NewStdAddressBuffer(0, byte(workchain))
		if err = c.LoadSliceInto(data, 256); err != nil {
			return nil, fmt.Errorf("failed to load addr data: %w", err)
		}

		if anycast == nil {
			return addr, nil
		}
		return addr.WithAnycast(anycast), nil
	case 3:
		var anycast *address.Anycast
		isAnycast, err := c.LoadBoolBit()
		if err != nil {
			return nil, fmt.Errorf("failed to load anycast bit: %w", err)
		}

		if isAnycast {
			depth, err := c.LoadUInt(5)
			if err != nil {
				return nil, fmt.Errorf("failed to load depth: %w", err)
			}
			if depth == 0 || depth > 30 {
				return nil, fmt.Errorf("invalid anycast depth: %d", depth)
			}

			pfx, err := c.LoadSlice(uint(depth))
			if err != nil {
				return nil, fmt.Errorf("failed to load prefix: %w", err)
			}
			anycast = address.NewAnycast(uint(depth), pfx)
		}

		ln, err := c.LoadUInt(9)
		if err != nil {
			return nil, fmt.Errorf("failed to load len: %w", err)
		}

		workchain, err := c.LoadInt(32)
		if err != nil {
			return nil, fmt.Errorf("failed to load workchain: %w", err)
		}

		data, err := c.LoadSlice(uint(ln))
		if err != nil {
			return nil, fmt.Errorf("failed to load addr data: %w", err)
		}

		addr := address.NewAddressVar(0, int32(workchain), uint(ln), data)
		if anycast == nil {
			return addr, nil
		}
		return addr.WithAnycast(anycast), nil
	default:
		return nil, errors.New("not supported type of address")
	}
}

func (c *Slice) MustLoadStringSnake() string {
	a, err := c.LoadStringSnake()
	if err != nil {
		panic(err)
	}
	return a
}

func (c *Slice) MustLoadBinarySnake() []byte {
	a, err := c.LoadBinarySnake()
	if err != nil {
		panic(err)
	}
	return a
}

func (c *Slice) LoadStringSnake() (string, error) {
	// Copy a byte-aligned, single-cell value directly into the string.
	if c.RefsNum() == 0 && (c.bitStart|c.bitEnd)&7 == 0 {
		if c.bitStart == c.bitEnd {
			return "", nil
		}

		b := c.cell.data[c.bitStart/8 : c.bitEnd/8]
		c.bitStart = c.bitEnd
		return string(b), nil
	}

	a, err := c.LoadBinarySnake()
	if err != nil {
		return "", err
	}
	return string(a), nil
}

func (c *Slice) LoadBinarySnake() ([]byte, error) {
	var data []byte

	ref := c
	var next Slice
	for {
		bits := ref.BitsLeft()
		start := len(data)
		data = append(data, make([]byte, (bits+7)/8)...)
		if err := ref.loadSliceInto(data[start:], bits, false); err != nil {
			return nil, err
		}

		if ref.RefsNum() > 1 {
			return nil, fmt.Errorf("more than one ref, it is not snake string")
		}

		if ref.RefsNum() == 0 {
			return data, nil
		}
		if err := ref.loadRefInto(&next, true); err != nil {
			return nil, err
		}
		ref = &next
	}
}

func (c *Slice) IsSpecial() bool {
	return c.cell.IsSpecial()
}

func (c *Slice) BitsLeft() uint {
	return uint(c.bitEnd - c.bitStart)
}

func (c *Slice) RestBits() (uint, []byte, error) {
	left := c.BitsLeft()
	data, err := c.LoadSlice(left)
	return left, data, err
}

func (c *Slice) MustToCell() *Cell {
	cl, err := c.ToCell()
	if err != nil {
		panic(err)
	}
	return cl
}

func (c *Slice) Copy() *Slice {
	cp := new(Slice)
	return c.CopyInto(cp)
}

// CopyInto copies the slice cursor and trace context into dst without
// allocating.
func (c *Slice) CopyInto(dst *Slice) *Slice {
	*dst = *c
	return dst
}

// RawCell returns the parsed immutable cell without materializing the Slice's
// trace as Cell metadata. Use Trace together with RawCell when the traversal
// context must be preserved.
func (c *Slice) RawCell() *Cell {
	return c.cell
}

func (c *Slice) BaseCell() *Cell {
	if c.forceCopyOnToCell {
		full := Slice{
			cell:              c.cell,
			bitEnd:            c.cell.bitsSz,
			refEnd:            uint8(c.cell.refsCount()),
			forceCopyOnToCell: true,
		}
		base := full.MustToCell()
		if c.trace != nil {
			return base.WithTrace(c.trace)
		}
		return base
	}
	if c.trace != nil {
		return c.cell.WithTrace(c.trace)
	}
	return c.cell
}

func (c *Slice) BitRange() (start, end uint) {
	return uint(c.bitStart), uint(c.bitEnd)
}

func (c *Slice) RefRange() (start, end int) {
	return int(c.refStart), int(c.refEnd)
}

func (c *Slice) ToBuilder() *Builder {
	b := new(Builder)
	return c.ToBuilderInto(b)
}

// ToBuilderInto copies the remaining slice into dst without allocating a
// Builder. References keep the same trace behavior as ToBuilder.
func (c *Slice) ToBuilderInto(dst *Builder) *Builder {
	left := c.BitsLeft()
	*dst = Builder{}
	dst.bitsSz = left
	dst.trace = c.trace

	if err := c.loadSliceInto(dst.data[:], left, true); err != nil {
		panic(err)
	}

	dst.refsNum = uint8(c.RefsNum())
	for i := uint8(0); i < dst.refsNum; i++ {
		refIdx := int(c.refStart) + int(i)
		dst.refs[i] = c.withChildTrace(c.boundaryRefCellAt(int(i)), refIdx)
	}

	return dst
}

func (c *Slice) ToCell() (*Cell, error) {
	left := c.BitsLeft()
	fullCell := c.bitStart == 0 &&
		c.bitEnd == c.cell.bitsSz &&
		c.refStart == 0 &&
		int(c.refEnd) == c.cell.refsCount()
	if fullCell && c.trace == nil && !c.forceCopyOnToCell {
		if c.cell.Trace() == nil {
			return c.cell, nil
		}
		return c.cell.WithTrace(nil), nil
	}
	if fullCell && !c.forceCopyOnToCell && !c.cell.IsSpecial() && !c.cell.IsVirtualized() {
		// Attaching child traces does not change the cell's contents. Keep its
		// immutable payload and hashes; creation still notifies the active
		// trace, and the new cell owns its reference slots and metadata.
		cl := c.cell.copy()
		for i := 0; i < cl.refsCount(); i++ {
			cl.refs[i] = c.withChildTrace(cl.refs[i], i)
		}
		if err := c.trace.NotifyCreate(); err != nil {
			return nil, err
		}
		return cl, nil
	}

	cl := newCellWithData(int((left + 7) / 8))
	if err := c.PreloadSliceInto(cl.data, left); err != nil {
		return nil, err
	}
	cl.bitsSz = uint16(left)

	refCount := c.RefsNum()
	for i := 0; i < refCount; i++ {
		cl.refs[i] = c.withChildTrace(c.boundaryRefCellAt(i), int(c.refStart)+i)
	}
	cl.setRefsCount(refCount)
	refs := cl.refs[:refCount:refCount]

	var err error
	if c.cell.IsSpecial() && fullCell {
		cl.setSpecial(true)
		if err = refreshSpecialCellLevelMask(cl); err != nil {
			return nil, err
		}
	} else if fullCell {
		cl.setLevelMask(c.cell.getLevelMask())
	} else {
		cl.setLevelMask(ordinaryLevelMask(refs))
	}
	if err = c.trace.NotifyCreate(); err != nil {
		return nil, err
	}
	if err := validateCellRefDepthLimit(refs); err != nil {
		return nil, err
	}
	if err := validateBoundaryCell(cl); err != nil {
		return nil, err
	}
	if err := cl.calculateHashes(); err != nil {
		return nil, err
	}
	return cl, nil
}

func (c *Slice) String() string {
	cl, err := c.WithoutTrace().ToCell()
	if err != nil {
		return "<invalid>"
	}
	return cl.String()
}

func (c *Slice) SetTrace(trace *Trace) *Slice {
	c.trace = trace
	return c
}

func (c *Slice) Trace() *Trace {
	return c.trace
}

func (c *Slice) WithoutTrace() *Slice {
	cp := c.Copy()
	cp.trace = nil
	return cp
}
