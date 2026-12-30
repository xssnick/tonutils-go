package cell

import (
	"bytes"
	"encoding/binary"
	"github.com/xssnick/tonutils-go/address"
	"math/big"
	"math/bits"
)

type Builder struct {
	trace   *Trace
	data    [maxCellDataBytes]byte
	refs    [4]*Cell
	bitsSz  uint
	refsNum uint8
}

type SerializableToCell interface {
	ToCell() (*Cell, error)
}

func (b *Builder) usedBytes() int {
	return int((b.bitsSz + 7) / 8)
}

func (b *Builder) dataSlice() []byte {
	return b.data[:b.usedBytes()]
}

func (b *Builder) rawRefs() []*Cell {
	return b.refs[:b.refsNum:b.refsNum]
}

// EqualsCell reports whether the builder currently holds exactly c: the same
// bits and the same references. References are compared by pointer first and by
// hash only when the pointers differ, so a subtree that was carried over
// unchanged costs nothing to compare.
//
// It exists so a caller can check "does this builder reproduce that cell"
// without EndCell()+Hash(), which would hash every inlined byte just to throw
// the result away.
func (b *Builder) EqualsCell(c *Cell) bool {
	if c == nil {
		return false
	}
	loaded := c
	if c.IsLazy() {
		var err error
		loaded, err = c.load()
		if err != nil || loaded == nil {
			return false
		}
	}
	if b.bitsSz != uint(loaded.bitsSz) || int(b.refsNum) != loaded.refsCount() {
		return false
	}

	used := b.usedBytes()
	if len(loaded.data) < used {
		return false
	}
	if used > 0 {
		// A cell can have a partial last byte. For a short field compare
		// only the significant high bits, without reading past its end.
		if used <= 8 {
			var word uint64
			if used <= 2 {
				if used == 1 {
					word = uint64(loaded.data[0]) << 56
				} else {
					word = uint64(binary.BigEndian.Uint16(loaded.data)) << 48
				}
			} else {
				word = loadShortWord(loaded.data[:used])
			}
			if (binary.BigEndian.Uint64(b.data[:])^word)>>((-b.bitsSz)&63) != 0 {
				return false
			}
		} else {
			last := used - 1
			if !bytes.Equal(b.data[:last], loaded.data[:last]) {
				return false
			}
			// The trailing byte may carry unused low bits; compare only the
			// significant ones, exactly as ToBuilder masks them.
			mask := byte(0xFF)
			if rem := b.bitsSz % 8; rem != 0 {
				mask = byte(0xFF << (8 - rem))
			}
			if b.data[last]&mask != loaded.data[last]&mask {
				return false
			}
		}
	}

	if b.refsNum == 0 {
		return true
	}
	for i, ref := range b.rawRefs() {
		other := loaded.refs[i]
		if ref == other {
			continue
		}
		if ref == nil || other == nil {
			return false
		}
		if ref.meta == nil && other.meta == nil && (ref.flags|other.flags)&cellFlagLevelMaskMask == 0 {
			if !equalHashWords(&ref.hash0, &other.hash0) {
				return false
			}
		} else if !equalHashWords(topHashRef(ref), topHashRef(other)) {
			return false
		}
	}
	return true
}

// equalsSlice is EqualsCell against a window into an existing cell. A caller
// that already holds the stored bits as a view uses it instead of cutting a
// cell out of them just to have something to compare against.
func (b *Builder) equalsSlice(s *Slice) bool {
	if s == nil || b.bitsSz != s.BitsLeft() || int(b.refsNum) != s.RefsNum() {
		return false
	}

	if n := b.bitsSz; n != 0 {
		start := uint(s.bitStart)
		if n <= 64 {
			// The low padding bits in either input may be nonzero.
			p := s.cell.data[start/8:]
			shift := start & 7
			var word uint64
			if shift+n <= 16 {
				if shift+n <= 8 {
					word = uint64(p[0]) << (56 + shift)
				} else {
					word = uint64(binary.BigEndian.Uint16(p)) << (48 + shift)
				}
			} else if len(p) >= 8 {
				word = readHighWord(p, shift, n)
			} else {
				word = loadEndingWord(s.cell.data) << endingWordShift(s.cell.data, start)
			}
			diff := binary.BigEndian.Uint64(b.data[:]) ^ word
			if diff>>(64-n) != 0 {
				return false
			}
		} else if n <= 5*56 {
			// The builder starts at bit zero. Each 8-byte load from the
			// other window yields 56 useful bits even at a 7-bit shift.
			p, shift := s.cell.data[start/8:], start&7
			if (binary.BigEndian.Uint64(b.data[:])^binary.BigEndian.Uint64(p)<<shift)>>8 != 0 {
				return false
			}
			if n > 2*56 && (binary.BigEndian.Uint64(b.data[7:])^binary.BigEndian.Uint64(p[7:])<<shift)>>8 != 0 {
				return false
			}
			if n > 3*56 && (binary.BigEndian.Uint64(b.data[14:])^binary.BigEndian.Uint64(p[14:])<<shift)>>8 != 0 {
				return false
			}
			if n > 4*56 && (binary.BigEndian.Uint64(b.data[21:])^binary.BigEndian.Uint64(p[21:])<<shift)>>8 != 0 {
				return false
			}
			// Anchor both final loads at the last byte. Overlap is fine,
			// but bits beyond either end are outside the comparison.
			end := n + shift
			left := binary.BigEndian.Uint64(b.data[(n-57)>>3:]) >> (-n & 7)
			right := binary.BigEndian.Uint64(p[(end-57)>>3:]) >> (-end & 7)
			if (left^right)<<8 != 0 {
				return false
			}
		} else if !wideBitsMatch(b.data[:], s.cell.data, 0, start, n) {
			return false
		}
	}
	if b.refsNum == 0 {
		return true
	}
	for i, ref := range b.rawRefs() {
		var other *Cell
		if s.trace == nil && s.cell.meta == nil {
			other = s.cell.refs[int(s.refStart)+i]
		} else {
			var err error
			other, err = s.peekRefCellAt(i)
			if err != nil {
				return false
			}
		}
		if ref == nil || other == nil {
			return false
		}
		if ref == other {
			continue
		}
		// Compare the stored words directly only when both top hashes
		// are at level zero. Views can expose a different level.
		if ref.meta == nil && other.meta == nil && (ref.flags|other.flags)&cellFlagLevelMaskMask == 0 {
			if !equalHashWords(&ref.hash0, &other.hash0) {
				return false
			}
		} else if !equalHashWords(topHashRef(ref), topHashRef(other)) {
			return false
		}
	}
	return true
}

func validateCellRefDepthLimit(refs []*Cell) error {
	for _, ref := range refs {
		if ref.Depth() >= maxDepth {
			return ErrCellDepthLimit
		}
	}
	return nil
}

func (b *Builder) MustStoreCoins(value uint64) *Builder {
	err := b.StoreCoins(value)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreCoins(value uint64) error {
	// Grams always has a four-bit length prefix. The all-zero encoding
	// needs no data write, and up to seven value bytes fit next to the tag.
	if value == 0 {
		if b.bitsSz+4 >= 1024 {
			return ErrNotFit1023
		}
		b.bitsSz += 4
		return nil
	}
	n := uint((bits.Len64(value) + 7) >> 3)
	if n <= 7 {
		end := b.bitsSz + 4 + 8*n
		if end >= 1024 {
			return ErrNotFit1023
		}
		idx := b.bitsSz >> 3
		off := b.bitsSz & 7
		b.bitsSz = end
		v := uint64(n)<<(8*n) | value
		if idx > uint(len(b.data)-8) {
			dst := b.data[len(b.data)-8:]
			binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(dst)|v<<(1024-end))
			return nil
		}
		v <<= 60 - n*8
		binary.BigEndian.PutUint64(b.data[idx:], uint64(b.data[idx])<<56|v>>off)
		if n == 7 && off > 4 {
			b.data[idx+8] = byte(v << (8 - off))
		}
		return nil
	}
	return b.putLongVar(value, 8, 4)
}

func (b *Builder) MustStoreBigCoins(value *big.Int) *Builder {
	err := b.StoreBigCoins(value)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreBigCoins(value *big.Int) error {
	// varInt 16 https://github.com/ton-blockchain/ton/blob/24dc184a2ea67f9c47042b4104bbb4d82289fac1/crypto/block/block-parse.cpp#L319
	return b.StoreBigVarUInt(value, 16)
}

func (b *Builder) StoreVarUInt(val uint64, sz uint) error {
	if sz == 0 {
		return ErrInvalidSize
	}
	n := uint((bits.Len64(val) + 7) >> 3)
	if sz == 16 {
		return b.putVarWord(val, n, 4)
	}
	if n >= sz {
		return ErrTooBigValue
	}
	width := uint(bits.Len(sz - 1))
	return b.putVarWord(val, n, width)
}

func (b *Builder) StoreVarInt(val int64, sz uint) error {
	if sz == 0 {
		return ErrInvalidSize
	}
	// Invert negative values to count the bits below their sign extension.
	var ln uint
	if val != 0 {
		ln = uint(bits.Len64(uint64(val^(val>>63)))+8) >> 3
	}
	if sz != 16 && ln >= sz {
		return ErrTooBigValue
	}
	szLen := uint(bits.Len(sz - 1))
	n := ln * 8
	// Discard the sign extension. At n == 0 the only input is zero.
	shift := -n & 63
	low := uint64(val) & (^uint64(0) >> shift)
	return b.putVarWord(low, ln, szLen)
}

// putVarWord receives count bytes of value and a width-bit length.
// Combine the fields before writing so that the usual case needs one store.
func (b *Builder) putVarWord(value uint64, count, width uint) error {
	total := 8*count + width
	if total <= 64 {
		end := b.bitsSz + total
		if end >= 1024 {
			return ErrNotFit1023
		}
		if count == 0 {
			b.bitsSz = end
			return nil
		}
		value |= uint64(count) << (8 * count)
		if end <= 64 {
			binary.BigEndian.PutUint64(b.data[:], binary.BigEndian.Uint64(b.data[:])|value<<((-end)&63))
			b.bitsSz = end
			return nil
		}
		idx, off := b.bitsSz/8, b.bitsSz&7
		b.bitsSz = end
		if idx > uint(len(b.data)-8) {
			dst := b.data[len(b.data)-8:]
			binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(dst)|value<<(-end&63))
			return nil
		}
		v := value << (-total & 63)
		binary.BigEndian.PutUint64(b.data[idx:], uint64(b.data[idx])<<56|v>>off)
		if off+total > 64 {
			b.data[idx+8] = byte(v << (8 - off))
		}
		return nil
	}
	return b.putLongVar(value, count, width)
}

// The encoded tag is at most four significant bits. Append it
// directly before the low word when both do not fit in 64 bits.
func (b *Builder) putLongVar(value uint64, count, width uint) error {
	end := b.bitsSz + width + 8*count
	if end >= 1024 {
		return ErrNotFit1023
	}
	pad := (-end) & 7
	last := (end - 65) / 8
	var high uint16
	word := value << pad
	if count == 8 {
		high = uint16(8<<pad) | uint16(value>>1>>(63-pad))
		if high >= 256 {
			b.data[last-1] |= byte(high >> 8)
		}
	} else {
		n := 8*count + pad
		word |= uint64(count) << n
		high = uint16(uint64(count) >> (64 - n))
	}
	b.data[last] |= byte(high)
	binary.BigEndian.PutUint64(b.data[last+1:], word)
	b.bitsSz = end
	return nil
}

func (b *Builder) StoreBigVarUInt(val *big.Int, sz uint) error {
	if val == nil {
		return ErrNilBigInt
	}
	if sz == 0 {
		return ErrInvalidSize
	}
	if val.Sign() < 0 {
		return ErrNegative
	}

	if val.IsUint64() {
		return b.StoreVarUInt(val.Uint64(), sz)
	}
	ln := uint((val.BitLen() + 7) >> 3) // bytes required for value
	if ln >= sz {
		return ErrTooBigValue
	}

	szLen := uint(bits.Len(sz - 1))
	if b.bitsSz+szLen+(ln*8) >= 1024 {
		return ErrNotFit1023
	}

	b.putBigLength(ln, szLen)
	// The unsigned writer historically appends the length before
	// reporting this particular error. Keep that cursor position.
	if ln > 32 {
		return ErrTooBigSize
	}
	return b.storeBig(val, ln*8)
}

func (b *Builder) StoreBigVarInt(val *big.Int, sz uint) error {
	if val == nil {
		return ErrNilBigInt
	}
	if sz == 0 {
		return ErrInvalidSize
	}

	if val.IsInt64() {
		return b.StoreVarInt(val.Int64(), sz)
	}
	ln := varIntBytes(val)
	if ln >= sz {
		return ErrTooBigValue
	}
	if ln > 32 {
		return ErrTooBigSize
	}

	szLen := uint(bits.Len(sz - 1))
	if b.bitsSz+szLen+(ln*8) >= 1024 {
		return ErrNotFit1023
	}

	b.putBigLength(ln, szLen)
	return b.storeBig(val, ln*8)
}

// putBigLength is called only after the size and capacity checks.
// The entire field is shorter than 1024 bits. Its byte count
// fits in the final two bytes even for a long length prefix.
func (b *Builder) putBigLength(ln, szLen uint) {
	end := b.bitsSz + szLen
	last := (end - 1) >> 3
	tag := uint16(ln) << (-end & 7)
	if tag > 255 {
		b.data[last-1] |= byte(tag >> 8)
	}
	b.data[last] |= byte(tag)
	b.bitsSz = end
}

func (b *Builder) MustStoreBigVarUInt(val *big.Int, sz uint) *Builder {
	err := b.StoreBigVarUInt(val, sz)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) MustStoreBigVarInt(val *big.Int, sz uint) *Builder {
	err := b.StoreBigVarInt(val, sz)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) MustStoreVarUInt(val uint64, sz uint) *Builder {
	err := b.StoreVarUInt(val, sz)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) MustStoreVarInt(val int64, sz uint) *Builder {
	err := b.StoreVarInt(val, sz)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) MustStoreUInt(value uint64, sz uint) *Builder {
	err := b.StoreUInt(value, sz)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreUInt(value uint64, sz uint) error {
	if sz < 64 {
		if value>>sz != 0 {
			return ErrTooBigValue
		}
		if sz == 0 {
			return nil
		}
	} else if sz > 256 {
		return ErrTooBigSize
	}
	pos, end := b.bitsSz, b.bitsSz+sz
	if end >= 1024 {
		return ErrNotFit1023
	}
	// Wider fields are zero-extended. Store only the significant tail.
	if sz > 64 {
		b.bitsSz = end
		last := (end + 7) / 8
		shift := (-end) & 7
		// Splitting the shift also handles an aligned end (shift by 64).
		b.data[last-9] |= byte(value >> 1 >> (63 - shift))
		binary.BigEndian.PutUint64(b.data[last-8:last], value<<shift)
		return nil
	}
	b.bitsSz = end
	idx := pos / 8
	off := pos & 7
	if off+sz <= 8 {
		b.data[idx] |= byte(value << (-end & 7))
		return nil
	}
	// At the end of the buffer, merge into the last eight bytes.
	if idx+8 > uint(len(b.data)) {
		dst := b.data[len(b.data)-8:]
		binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(dst)|value<<((-end)&63))
		return nil
	}
	// On a byte boundary there is no prefix to preserve.
	// Unused bits in the backing array stay zero.
	if off == 0 {
		binary.BigEndian.PutUint64(b.data[idx:], value<<(-sz&63))
		return nil
	}
	v := uint64(b.data[idx]) << 56
	if n := off + sz; n <= 64 {
		binary.BigEndian.PutUint64(b.data[idx:], v|value<<((-n)&63))
	} else {
		binary.BigEndian.PutUint64(b.data[idx:], v|value>>(n&7))
		b.data[idx+8] = byte(value << ((72 - n) & 7))
	}
	return nil
}

func (b *Builder) MustStoreInt(value int64, sz uint) *Builder {
	err := b.StoreInt(value, sz)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreInt(value int64, sz uint) error {
	if sz > 257 {
		return ErrTooBigSize
	}
	if sz < 64 {
		if sz == 0 {
			if value != 0 {
				return ErrTooBigValue
			}
			return nil
		}
		// Bias the signed range so both overflow checks fit one comparison.
		limit := uint64(1) << sz
		if uint64(value)+limit/2 >= limit {
			return ErrTooBigValue
		}
		pos := b.bitsSz
		if pos&7 == 0 && pos <= uint(len(b.data)-8)*8 {
			binary.BigEndian.PutUint64(b.data[pos/8:], uint64(value)<<(-sz&63))
			b.bitsSz = pos + sz
			return nil
		}
		// Up to 57 bits fit at every bit offset. Left alignment also
		// removes the sign extension above the requested field.
		if pos <= uint(len(b.data)-8)*8 && sz <= 57 {
			i := pos / 8
			v := uint64(b.data[i])<<56 | uint64(value)<<(-sz&63)>>(pos&7)
			binary.BigEndian.PutUint64(b.data[i:], v)
			b.bitsSz = pos + sz
			return nil
		}
		return b.StoreUInt(uint64(value)&(limit-1), sz)
	}
	pos, end := b.bitsSz, b.bitsSz+sz
	if end >= 1024 {
		return ErrNotFit1023
	}
	if end == 64 {
		binary.BigEndian.PutUint64(b.data[:], uint64(value))
		b.bitsSz = end
		return nil
	}
	last := (end - 65) / 8
	pad := (-end) & 7
	// The byte immediately before the final word holds at most seven
	// high bits plus any sign extension. Keep pre-existing prefix bits.
	if value < 0 && sz > 64 {
		start := pos / 8
		prev := pos & 7
		if start < last {
			b.data[start] |= byte(0xff >> prev)
			prev = 0
			start++
			// At most 24 whole bytes need sign extension. A pair of
			// fixed-size copies can overlap within those bytes.
			p := b.data[start:last]
			switch n := len(p); {
			case n >= 16:
				copy(p[:16], oneBits[:16])
				copy(p[n-16:], oneBits[:16])
			case n >= 8:
				copy(p[:8], oneBits[:8])
				copy(p[n-8:], oneBits[:8])
			default:
				copy(p, oneBits)
			}
		}
		b.data[last] |= byte(value>>1>>(63-pad)) & (0xff >> prev)
	} else {
		b.data[last] |= byte(uint64(value) >> 1 >> (63 - pad))
	}
	binary.BigEndian.PutUint64(b.data[last+1:], uint64(value)<<pad)
	b.bitsSz = end
	return nil
}

func (b *Builder) MustStoreBoolBit(value bool) *Builder {
	err := b.StoreBoolBit(value)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreBoolBit(value bool) error {
	if b.bitsSz+1 >= 1024 {
		return ErrNotFit1023
	}

	if value {
		b.data[b.bitsSz/8] |= 0x80 >> (b.bitsSz & 7)
	}
	b.bitsSz++
	return nil
}

func (b *Builder) MustStoreBigUInt(value *big.Int, sz uint) *Builder {
	err := b.StoreBigUInt(value, sz)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreBigUInt(value *big.Int, sz uint) error {
	if value == nil {
		return ErrNilBigInt
	}
	if value.Sign() < 0 {
		return ErrNegative
	}
	// A normalized four-word magnitude always fits 256 bits.
	if sz == 256 && bits.UintSize == 64 && len(value.Bits()) == 4 {
		words := value.Bits()
		return b.storeFullField(uint64(words[0]), uint64(words[1]), uint64(words[2]), uint64(words[3]), false, sz)
	}
	if value.IsUint64() {
		return b.StoreUInt(value.Uint64(), sz)
	}
	if sz > 256 {
		return ErrTooBigSize
	}
	if value.BitLen() > int(sz) {
		return ErrTooBigValue
	}
	return b.storeBig(value, sz)
}

// storeFullField writes a four-word magnitude into a 256-bit unsigned
// or 257-bit signed field. A word of carry is not needed for the
// leading sign bit, which can be copied straight from the sign.
func (b *Builder) storeFullField(w0, w1, w2, w3 uint64, negative bool, n uint) error {
	end := b.bitsSz + n
	if end >= 1024 {
		return ErrNotFit1023
	}
	var sign uint64
	if negative {
		var borrow uint64
		w0, borrow = bits.Sub64(0, w0, 0)
		w1, borrow = bits.Sub64(0, w1, borrow)
		w2, borrow = bits.Sub64(0, w2, borrow)
		w3, _ = bits.Sub64(0, w3, borrow)
		sign = 1
	}
	b.bitsSz = end
	start := ((end + 7) >> 3) - 32
	pad := -end & 7
	dst := b.data[start:]
	// Four words occupy exactly 32 bytes. Only the low pad bits
	// and the optional sign extend into the preceding byte.
	if pad == 0 {
		if n == 257 {
			b.data[start-1] |= byte(sign)
		}
		storeFourWords(dst, w0, w1, w2, w3)
		return nil
	}
	b.data[start-1] |= byte(writeShiftWord(sign, w3, pad))
	w3 = writeShiftWord(w3, w2, pad)
	w2 = writeShiftWord(w2, w1, pad)
	w1 = writeShiftWord(w1, w0, pad)
	w0 <<= pad
	storeFourWords(dst, w0, w1, w2, w3)
	return nil
}

// The arguments are in magnitude order, least significant word first.
func storeFourWords(dst []byte, w0, w1, w2, w3 uint64) {
	_ = dst[31]
	binary.BigEndian.PutUint64(dst[24:], w0)
	binary.BigEndian.PutUint64(dst[16:], w1)
	binary.BigEndian.PutUint64(dst[8:], w2)
	binary.BigEndian.PutUint64(dst, w3)
}

// storeBig receives a range-checked integer of 65 to 257 bits.
// It never modifies v or retains its words.
func (b *Builder) storeBig(v *big.Int, n uint) error {
	pos, end := b.bitsSz, b.bitsSz+n
	if end >= 1024 {
		return ErrNotFit1023
	}
	words := v.Bits()
	var w0, w1, w2, w3, w4 uint64
	if bits.UintSize == 64 {
		if len(words) == 2 {
			w0, w1 = uint64(words[0]), uint64(words[1])
		} else if len(words) >= 4 {
			w0, w1, w2, w3 = uint64(words[0]), uint64(words[1]), uint64(words[2]), uint64(words[3])
			if len(words) == 5 {
				w4 = uint64(words[4])
			}
		} else if len(words) == 3 {
			w0, w1, w2 = uint64(words[0]), uint64(words[1]), uint64(words[2])
		} else if len(words) == 1 {
			w0 = uint64(words[0])
		}
	} else {
		var z [5]uint64
		for i, x := range words {
			z[i/2] |= uint64(x) << ((i % 2) * 32)
		}
		w0, w1, w2, w3, w4 = z[0], z[1], z[2], z[3], z[4]
	}
	// Negate all words together. The fifth word includes the sign
	// bit for -2^256, whose low four magnitude words are all zero.
	if v.Sign() < 0 {
		var borrow uint64
		w0, borrow = bits.Sub64(0, w0, 0)
		w1, borrow = bits.Sub64(0, w1, borrow)
		w2, borrow = bits.Sub64(0, w2, borrow)
		w3, borrow = bits.Sub64(0, w3, borrow)
		w4, _ = bits.Sub64(0, w4, borrow)
	}
	b.bitsSz = end
	pad := (-end) & 7
	dst := b.data[pos/8 : (end+7)/8]
	// A TVM integer often ends at a byte boundary following
	// its 15-bit tag. Only the extra sign bit needs to be merged.
	if n >= 256 && pad == 0 {
		if n == 257 {
			dst[0] |= byte(w4 & 1)
			dst = dst[1:]
		}
		storeFourWords(dst, w0, w1, w2, w3)
		return nil
	}
	length := len(dst)
	if length == 16 {
		binary.BigEndian.PutUint64(dst[8:], w0<<pad)
		top := writeShiftWord(w1, w0, pad)
		high := top&(^uint64(0)>>(pos&7)) | uint64(dst[0])<<56
		binary.BigEndian.PutUint64(dst, high)
		return nil
	}
	binary.BigEndian.PutUint64(dst[length-8:], w0<<pad)
	top := writeShiftWord(w1, w0, pad)
	if length > 16 {
		binary.BigEndian.PutUint64(dst[length-16:], top)
		top = writeShiftWord(w2, w1, pad)
		if length > 24 {
			binary.BigEndian.PutUint64(dst[length-24:], top)
			top = writeShiftWord(w3, w2, pad)
			if length > 32 {
				binary.BigEndian.PutUint64(dst[length-32:], top)
				top = writeShiftWord(w4, w3, pad)
			}
		}
	}
	// A single leading byte remains on a shifted, word-sized
	// field. No need to load the first eight bytes again.
	if length&7 == 1 {
		dst[0] |= byte(top) & (0xff >> (pos & 7))
		return nil
	}
	// The high store can overlap the low words. All new bits start at
	// zero and the mask excludes the prefix before this field.
	high := top << ((-length * 8) & 63) & (^uint64(0) >> (pos & 7))
	binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(dst)|high)
	return nil
}

// pad is in [0,7]. Two shifts also cover an aligned word without
// a shift of 64 or a branch for the aligned case.
func writeShiftWord(high, low uint64, pad uint) uint64 {
	return high<<pad | low>>1>>(63-pad)
}

func (b *Builder) MustStoreBigInt(value *big.Int, sz uint) *Builder {
	err := b.StoreBigInt(value, sz)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreBigInt(value *big.Int, sz uint) error {
	if value == nil {
		return ErrNilBigInt
	}

	// Four magnitude words fit the signed 257-bit field. The minimum
	// value -2^256 needs five words and follows the range check below.
	if sz == 257 && bits.UintSize == 64 {
		words := value.Bits()
		negative := value.Sign() < 0
		if len(words) == 4 {
			return b.storeFullField(uint64(words[0]), uint64(words[1]), uint64(words[2]), uint64(words[3]), negative, sz)
		}
		switch len(words) {
		case 3:
			return b.storeFullField(uint64(words[0]), uint64(words[1]), uint64(words[2]), 0, negative, sz)
		case 2:
			return b.storeFullField(uint64(words[0]), uint64(words[1]), 0, 0, negative, sz)
		case 1:
			return b.storeFullField(uint64(words[0]), 0, 0, 0, negative, sz)
		case 0:
			return b.storeFullField(0, 0, 0, 0, negative, sz)
		}
	}
	if value.IsInt64() {
		return b.StoreInt(value.Int64(), sz)
	}
	if sz > 257 {
		return ErrTooBigSize
	}
	n := uint(value.BitLen())
	// At full width only the most negative signed integer fits.
	if n > sz || (n == sz && (value.Sign() >= 0 || value.TrailingZeroBits() != sz-1)) {
		return ErrTooBigValue
	}
	return b.storeBig(value, sz)
}

// storeBigIntWrap stores the low sz bits of value in two's complement while
// accepting the full unsigned magnitude range (BitLen up to sz). Dictionary
// integer keys keep this wider historical contract; StoreBigInt itself
// enforces the signed range.
func (b *Builder) storeBigIntWrap(value *big.Int, sz uint) error {
	if value == nil {
		return ErrNilBigInt
	}
	if sz > 257 {
		return ErrTooBigSize
	}
	if sz == 0 {
		if value.Sign() != 0 {
			return ErrTooBigValue
		}
		return nil
	}
	if value.Sign() >= 0 {
		if value.BitLen() > int(sz) {
			return ErrTooBigValue
		}
		if sz <= 64 {
			return b.StoreUInt(value.Uint64(), sz)
		}
	} else {
		if !fitsNegativeBigInt(value, sz) {
			return ErrTooBigValue
		}
		if sz <= 64 {
			return b.StoreInt(value.Int64(), sz)
		}
	}
	return b.storeBig(value, sz)
}

func (b *Builder) MustStoreAddr(addr *address.Address) *Builder {
	err := b.StoreAddr(addr)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreAddr(addr *address.Address) error {
	if addr == nil || addr.IsAddrNone() {
		if b.bitsSz+2 >= 1024 {
			return ErrNotFit1023
		}
		return b.StoreUInt(0, 2)
	}

	anycast := addr.Anycast()
	anycastBits := uint(0)
	if anycast != nil {
		if anycast.Depth() == 0 || anycast.Depth() > 30 {
			return ErrTooBigSize
		}
		if uint(len(anycast.Prefix())*8) < anycast.Depth() {
			return ErrSmallSlice
		}
		anycastBits = 5 + anycast.Depth()
	}

	switch addr.Type() {
	case address.ExtAddress:
		if b.bitsSz+2+9+addr.BitsLen() >= 1024 {
			return ErrNotFit1023
		}

		// addr ext
		err := b.StoreUInt(0b01, 2)
		if err != nil {
			return err
		}

		err = b.StoreUInt(uint64(addr.BitsLen()), 9)
		if err != nil {
			return err
		}

		err = b.StoreSlice(addr.Data(), addr.BitsLen())
		if err != nil {
			return err
		}

		return nil
	case address.StdAddress:
		if b.bitsSz+2+1+anycastBits+8+256 >= 1024 {
			return ErrNotFit1023
		}

		if anycast == nil {
			data := addr.Data()
			tag := 0b100<<8 | uint32(byte(addr.Workchain()))
			if len(data) < 32 {
				// StoreAddr has always left the header written on short data.
				if err := b.StoreUInt(uint64(tag), 11); err != nil {
					return err
				}
				return ErrSmallSlice
			}
			off := b.bitsSz & 7
			buf := b.data[b.bitsSz/8:]
			if off == 5 {
				// The 11-bit header ends at the second byte.
				binary.BigEndian.PutUint16(buf, uint16(buf[0])<<8|uint16(tag))
				*(*[32]byte)(buf[2:]) = *(*[32]byte)(data)
				b.bitsSz += 267
				return nil
			}
			// Include the first account byte so the header need not be
			// read back to fill its final byte. Continue at the first whole
			// destination byte inside the 256-bit account.
			h := tag<<8 | uint32(data[0])
			binary.BigEndian.PutUint32(buf, uint32(buf[0])<<24|h<<(13-off))
			dst := buf[(off+11+7)/8:]
			shift := (-(off + 11)) & 7
			_ = dst[31]
			_ = data[31]
			binary.BigEndian.PutUint64(dst, shiftedFull(data, shift))
			binary.BigEndian.PutUint64(dst[8:], shiftedFull(data[8:], shift))
			binary.BigEndian.PutUint64(dst[16:], shiftedFull(data[16:], shift))
			binary.BigEndian.PutUint64(dst[24:], binary.BigEndian.Uint64(data[24:])<<shift)
			b.bitsSz += 267
			return nil
		}
		// addr_std$10 with anycast.
		if err := b.StoreUInt(0b101, 3); err != nil {
			return err
		}
		if err := b.StoreUInt(uint64(anycast.Depth()), 5); err != nil {
			return err
		}
		if err := b.StoreSlice(anycast.Prefix(), anycast.Depth()); err != nil {
			return err
		}
		if err := b.StoreUInt(uint64(uint8(addr.Workchain())), 8); err != nil {
			return err
		}
		return b.StoreSlice(addr.Data(), 256)
	case address.VarAddress:
		if b.bitsSz+2+1+anycastBits+9+32+addr.BitsLen() >= 1024 {
			return ErrNotFit1023
		}

		// addr var
		err := b.StoreUInt(0b11, 2)
		if err != nil {
			return err
		}

		if anycast == nil {
			err = b.StoreUInt(0b0, 1)
			if err != nil {
				return err
			}
		} else {
			err = b.StoreUInt(0b1, 1)
			if err != nil {
				return err
			}
			err = b.StoreUInt(uint64(anycast.Depth()), 5)
			if err != nil {
				return err
			}
			err = b.StoreSlice(anycast.Prefix(), anycast.Depth())
			if err != nil {
				return err
			}
		}

		err = b.StoreUInt(uint64(addr.BitsLen()), 9)
		if err != nil {
			return err
		}

		err = b.StoreInt(int64(addr.Workchain()), 32)
		if err != nil {
			return err
		}

		err = b.StoreSlice(addr.Data(), addr.BitsLen())
		if err != nil {
			return err
		}

		return nil
	}

	return ErrAddressTypeNotSupported
}

func fitsNegativeBigInt(value *big.Int, sz uint) bool {
	if sz == 0 {
		return value.Sign() == 0
	}
	if value.Sign() >= 0 {
		return false
	}

	// The only negative magnitude with sz bits that fits is 2^(sz-1).
	n := uint(value.BitLen())
	return n < sz || n == sz && value.TrailingZeroBits() == sz-1
}

func varIntBytes(val *big.Int) uint {
	n := val.BitLen()
	if n == 0 {
		return 0
	}
	// For a negative power of two, the sign bit already carries
	// the highest magnitude bit. Only byte boundaries change size.
	if val.Sign() < 0 && n&7 == 0 && val.TrailingZeroBits() == uint(n-1) {
		return uint(n) >> 3
	}
	return uint(n+8) >> 3
}

func (b *Builder) MustStoreStringSnake(str string) *Builder {
	err := b.StoreStringSnake(str)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) MustStoreBinarySnake(data []byte) *Builder {
	err := b.StoreBinarySnake(data)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreStringSnake(str string) error {
	first := min(len(str), int(b.BitsLeft()/8))
	if err := preflightSnake(b, len(str)-first); err != nil {
		return err
	}

	tmp := *b
	if err := tmp.storeStringBytes(str[:first]); err != nil {
		return err
	}
	if first < len(str) {
		child, err := buildStringSnakeTail(str[first:])
		if err != nil {
			return err
		}
		if err = tmp.StoreRef(child); err != nil {
			return err
		}
	}

	*b = tmp
	return nil
}

func (b *Builder) StoreBinarySnake(data []byte) error {
	first := min(len(data), int(b.BitsLeft()/8))
	if err := preflightSnake(b, len(data)-first); err != nil {
		return err
	}

	tmp := *b
	if err := tmp.StoreSlice(data[:first], uint(first)*8); err != nil {
		return err
	}
	if first < len(data) {
		child, err := buildBinarySnakeTail(data[first:])
		if err != nil {
			return err
		}
		if err = tmp.StoreRef(child); err != nil {
			return err
		}
	}

	*b = tmp
	return nil
}

func preflightSnake(b *Builder, tailBytes int) error {
	if tailBytes == 0 {
		return nil
	}
	if b.refsNum >= 4 {
		return ErrTooMuchRefs
	}

	// Every tail cell stores at most 127 bytes. The last cell has depth zero,
	// hence a chain with n cells is a reference of depth n-1.
	cells := (tailBytes-1)/127 + 1
	if cells-1 >= maxDepth {
		return ErrCellDepthLimit
	}
	return nil
}

func buildBinarySnakeTail(data []byte) (*Cell, error) {
	var child *Cell
	for end := len(data); end > 0; {
		start := max(0, end-127)
		part := BeginCell()
		if err := part.StoreSlice(data[start:end], uint(end-start)*8); err != nil {
			return nil, err
		}
		if child != nil {
			if err := part.StoreRef(child); err != nil {
				return nil, err
			}
		}

		var err error
		child, err = part.EndCellSpecial(false)
		if err != nil {
			return nil, err
		}
		end = start
	}
	return child, nil
}

func buildStringSnakeTail(str string) (*Cell, error) {
	var child *Cell
	for end := len(str); end > 0; {
		start := max(0, end-127)
		part := BeginCell()
		if err := part.storeStringBytes(str[start:end]); err != nil {
			return nil, err
		}
		if child != nil {
			if err := part.StoreRef(child); err != nil {
				return nil, err
			}
		}

		var err error
		child, err = part.EndCellSpecial(false)
		if err != nil {
			return nil, err
		}
		end = start
	}
	return child, nil
}

func (b *Builder) storeStringBytes(str string) error {
	if len(str) == 0 {
		return nil
	}
	var data [127]byte
	copy(data[:], str)
	return b.StoreSlice(data[:len(str)], uint(len(str))*8)
}

func (b *Builder) MustStoreDict(dict SerializableToCell) *Builder {
	err := b.StoreDict(dict)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) MustStoreMaybeRef(ref *Cell) *Builder {
	err := b.StoreMaybeRef(ref)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreDict(dict SerializableToCell) error {
	if dict == nil {
		return b.StoreMaybeRef(nil)
	}

	c, err := dict.ToCell()
	if err != nil {
		return err
	}
	return b.StoreMaybeRef(c)
}

func (b *Builder) StoreMaybeRef(ref *Cell) error {
	return b.storeMaybeRef(ref, true)
}

func (b *Builder) StoreMaybeRefUncheckedDepth(ref *Cell) error {
	return b.storeMaybeRef(ref, false)
}

func (b *Builder) storeMaybeRef(ref *Cell, checkDepth bool) error {
	if ref == nil {
		return b.StoreUInt(0, 1)
	}

	if b.bitsSz+1 >= 1024 {
		return ErrNotFit1023
	}
	if checkDepth && ref.Depth() >= maxDepth {
		return ErrCellDepthLimit
	}

	if err := b.StoreUInt(1, 1); err != nil {
		return err
	}
	// C++ store_maybe_ref commits the presence bit before attempting to store
	// the reference. Preserve that failure-state behavior on ref overflow.
	if b.refsNum >= 4 {
		return ErrTooMuchRefs
	}
	b.refs[b.refsNum] = ref
	b.refsNum++
	return nil
}

func (b *Builder) MustStoreRef(ref *Cell) *Builder {
	err := b.StoreRef(ref)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreRef(ref *Cell) error {
	return b.storeRef(ref, true)
}

func (b *Builder) StoreRefUncheckedDepth(ref *Cell) error {
	return b.storeRef(ref, false)
}

func (b *Builder) storeRef(ref *Cell, checkDepth bool) error {
	if b.refsNum >= 4 {
		return ErrTooMuchRefs
	}
	if ref == nil {
		return ErrRefCannotBeNil
	}
	if checkDepth && ref.Depth() >= maxDepth {
		return ErrCellDepthLimit
	}
	b.refs[b.refsNum] = ref
	b.refsNum++

	return nil
}

func (b *Builder) MustStoreSlice(bytes []byte, sz uint) *Builder {
	err := b.StoreSlice(bytes, sz)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreSlice(bytes []byte, sz uint) error {
	if sz == 0 {
		return nil
	}

	if b.bitsSz+sz >= 1024 {
		return ErrNotFit1023
	}

	if uint(len(bytes)*8) < sz {
		return ErrSmallSlice
	}

	// Account IDs and hashes fill exactly 32 bytes. A non-byte
	// boundary leaves a partial byte at each end.
	if sz == 256 {
		dst := b.data[b.bitsSz/8:]
		if off := b.bitsSz & 7; off == 0 {
			*(*[32]byte)(dst) = *(*[32]byte)(bytes)
		} else {
			_ = dst[32]
			s := 8 - off
			dst[0] |= bytes[0] >> off
			binary.BigEndian.PutUint64(dst[1:], shiftedFull(bytes, s))
			binary.BigEndian.PutUint64(dst[9:], shiftedFull(bytes[8:], s))
			binary.BigEndian.PutUint64(dst[17:], shiftedFull(bytes[16:], s))
			binary.BigEndian.PutUint64(dst[25:], binary.BigEndian.Uint64(bytes[24:])<<s)
		}
		b.bitsSz += 256
		return nil
	}
	bytesNeeded := int((sz + 7) / 8)

	dstByte := int(b.bitsSz / 8)
	dstBitOffset := b.bitsSz % 8

	if dstBitOffset == 0 {
		dst := b.data[dstByte:]
		// A fixed-size assignment copies the input before writing dst,
		// including when the byte ranges overlap.
		switch sz {
		case 8:
			dst[0] = bytes[0]
		case 16:
			*(*[2]byte)(dst) = *(*[2]byte)(bytes)
		case 32:
			*(*[4]byte)(dst) = *(*[4]byte)(bytes)
		case 64:
			*(*[8]byte)(dst) = *(*[8]byte)(bytes)
		case 128:
			*(*[16]byte)(dst) = *(*[16]byte)(bytes)
		default:
			copy(dst, bytes[:bytesNeeded])
			if rem := sz & 7; rem != 0 {
				dst[bytesNeeded-1] &= 0xff << (8 - rem)
			}
		}
	} else if sz <= 64 {
		bytes = bytes[:bytesNeeded]
		var word uint64
		if len(bytes) >= 8 {
			word = binary.BigEndian.Uint64(bytes)
		} else {
			word = loadShortWord(bytes)
		}
		word &= ^uint64(0) << (-sz & 63)
		// The unused suffix of a builder is zero. At the end of
		// the buffer merge into its last word instead.
		if dstByte <= len(b.data)-8 {
			binary.BigEndian.PutUint64(b.data[dstByte:], uint64(b.data[dstByte])<<56|word>>dstBitOffset)
			if sz+dstBitOffset > 64 {
				b.data[dstByte+8] = byte(word << (8 - dstBitOffset))
			}
		} else {
			dst := b.data[len(b.data)-8:]
			binary.BigEndian.PutUint64(dst, binary.BigEndian.Uint64(dst)|word>>(b.bitsSz&63))
		}
	} else {
		bytes = bytes[:bytesNeeded]
		dst := b.data[dstByte : (b.bitsSz+sz+7)/8]
		dst[0] |= bytes[0] >> dstBitOffset
		inv := 8 - dstBitOffset
		// After the partial prefix there are at least 58 bits.
		shiftBytes(dst[1:], bytes, inv, sz-inv)
	}

	b.bitsSz += sz
	return nil
}

// appendBitRange appends to a zeroed suffix, preserving the prefix in
// the first byte. Dictionary labels often end at the same bit alignment
// as their output, so align the destination before copying long runs.
func appendBitRange(dst []byte, dstBitOffset uint, data []byte, bitOffset, sz uint) {
	if sz == 0 {
		return
	}
	dst = dst[dstBitOffset/8:]
	src := data[bitOffset/8:]
	shift, used := bitOffset&7, dstBitOffset&7
	if sz == 64 {
		v := readHighWord(src, shift, 64)
		if used == 0 {
			binary.BigEndian.PutUint64(dst, v)
		} else {
			dst[0] |= byte(v >> (56 + used))
			binary.BigEndian.PutUint64(dst[1:], v<<(8-used))
		}
		return
	}
	if used != 0 {
		v := uint16(src[0]) << 8
		if len(src) > 1 {
			v |= uint16(src[1])
		}
		dst[0] |= byte(v << shift >> (8 + used))
		n := 8 - used
		if sz <= n {
			dst[0] &= 0xff << (n - sz)
			return
		}
		dst, sz = dst[1:], sz-n
		bitOffset += n
		src, shift = data[bitOffset/8:], bitOffset&7
	}
	dst = dst[:(sz+7)/8]
	switch {
	case shift == 0:
		copy(dst, src[:len(dst)])
	case len(dst) >= 8:
		shiftBytes(dst, src, shift, sz)
		return
	default:
		shiftFewBytes(dst, src, shift)
	}
	if rem := sz & 7; rem != 0 {
		dst[len(dst)-1] &= 0xff << (8 - rem)
	}
}

func (b *Builder) storeBitRange(data []byte, bitOffset, sz uint) error {
	if sz == 0 {
		return nil
	}
	if b.bitsSz+sz >= 1024 {
		return ErrNotFit1023
	}
	if bitOffset+sz > uint(len(data))*8 {
		return ErrSmallSlice
	}

	appendBitRange(b.data[:], b.bitsSz, data, bitOffset, sz)
	b.bitsSz += sz
	return nil
}

func (b *Builder) storeSliceFromSlice(slice *Slice, sz uint) error {
	if left := slice.BitsLeft(); left < sz {
		return ErrNotEnoughData(int(left), int(sz))
	}

	start := uint(slice.bitStart)
	slice.bitStart += uint16(sz)
	return b.storeBitRange(slice.cell.data, start, sz)
}

// StoreSliceFrom stores all remaining bits and references of slice directly,
// without materializing an intermediate Builder.
func (b *Builder) StoreSliceFrom(slice *Slice) error {
	return b.storeSliceView(slice, true)
}

// StoreSliceFromUncheckedDepth is StoreSliceFrom without checking the depth of
// referenced cells. It is intended for TVM paths which enforce depth elsewhere.
func (b *Builder) StoreSliceFromUncheckedDepth(slice *Slice) error {
	return b.storeSliceView(slice, false)
}

func (b *Builder) storeSliceView(slice *Slice, checkDepth bool) error {
	refsNum := slice.RefsNum()
	if int(b.refsNum)+refsNum > 4 {
		return ErrTooMuchRefs
	}
	bits := slice.BitsLeft()
	if b.bitsSz+bits >= 1024 {
		return ErrNotFit1023
	}

	if refsNum == 0 {
		data := slice.cell.data
		if bits == 0 {
			return nil
		}
		start := uint(slice.bitStart)
		if start+bits > uint(len(data))*8 {
			return ErrSmallSlice
		}
		appendBitRange(b.data[:], b.bitsSz, data, start, bits)
		b.bitsSz += bits
		return nil
	}
	var refs [4]*Cell
	for i := 0; i < refsNum; i++ {
		refIdx := int(slice.refStart) + i
		refs[i] = slice.withChildTrace(slice.boundaryRefCellAt(i), refIdx)
	}
	if checkDepth {
		if err := validateCellRefDepthLimit(refs[:refsNum]); err != nil {
			return err
		}
	}

	// storeSliceFromSlice is the consuming helper used by dictionary walkers.
	// This public store operation must preserve the caller's slice cursor, like
	// the old ToBuilder + StoreBuilder path did.
	view := *slice
	if err := b.storeSliceFromSlice(&view, bits); err != nil {
		return err
	}
	copy(b.refs[b.refsNum:], refs[:refsNum])
	b.refsNum += uint8(refsNum)
	return nil
}

func (b *Builder) MustStoreBuilder(builder *Builder) *Builder {
	err := b.StoreBuilder(builder)
	if err != nil {
		panic(err)
	}
	return b
}

func (b *Builder) StoreBuilder(builder *Builder) error {
	return b.storeBuilder(builder, true)
}

func (b *Builder) StoreBuilderUncheckedDepth(builder *Builder) error {
	return b.storeBuilder(builder, false)
}

func (b *Builder) storeBuilder(builder *Builder, checkDepth bool) error {
	if int(b.refsNum)+int(builder.refsNum) > 4 {
		return ErrTooMuchRefs
	}
	if b.bitsSz+builder.bitsSz >= 1024 {
		return ErrNotFit1023
	}

	refs := builder.rawRefs()
	if checkDepth {
		if err := validateCellRefDepthLimit(refs); err != nil {
			return err
		}
	}

	copy(b.refs[b.refsNum:], refs)
	b.refsNum += builder.refsNum

	return b.StoreSlice(builder.dataSlice(), builder.bitsSz)
}

func (b *Builder) RefsUsed() int {
	return int(b.refsNum)
}

func (b *Builder) BitsUsed() uint {
	return b.bitsSz
}

func (b *Builder) BitsLeft() uint {
	return 1023 - b.bitsSz
}

func (b *Builder) RefsLeft() uint {
	return 4 - uint(b.refsNum)
}

// truncateBits rolls the builder back to an earlier length for backtracking
// tree walks. The whole rolled-back range is zeroed to restore the builder
// invariant that bits past bitsSz are zero: stores rely on it by extending
// partially written bytes with OR.
func (b *Builder) truncateBits(sz uint) {
	if sz >= b.bitsSz {
		return
	}

	from := sz / 8
	if rem := sz % 8; rem != 0 {
		b.data[from] &= byte(0xFF << (8 - rem))
		from++
	}
	to := (b.bitsSz + 7) / 8
	if from < to {
		clear(b.data[from:to])
	}
	b.bitsSz = sz
}

func (b *Builder) Copy() *Builder {
	cp := new(Builder)
	return b.CopyInto(cp)
}

// CopyInto copies the builder into dst without allocating.
func (b *Builder) CopyInto(dst *Builder) *Builder {
	if b == dst {
		return dst
	}

	*dst = Builder{
		trace:   b.trace,
		bitsSz:  b.bitsSz,
		refsNum: b.refsNum,
	}
	copy(dst.data[:], b.dataSlice())
	copy(dst.refs[:], b.rawRefs())
	return dst
}

func BeginCell() *Builder {
	return &Builder{}
}

func (b *Builder) EndCell() *Cell {
	if err := b.trace.NotifyCreate(); err != nil {
		panic(err)
	}
	c, err := finalizeCellFromBuilder(b, false)
	if err != nil {
		panic(err)
	}
	return c
}

func (b *Builder) ToSlice() *Slice {
	return newSliceFromCell(b.EndCell(), b.trace)
}

func (b *Builder) String() string {
	return b.WithoutTrace().EndCell().String()
}

func (b *Builder) SetTrace(trace *Trace) *Builder {
	b.trace = trace
	return b
}

func (b *Builder) Trace() *Trace {
	if b == nil {
		return nil
	}
	return b.trace
}

func (b *Builder) WithoutTrace() *Builder {
	cp := b.Copy()
	cp.trace = nil
	return cp
}
