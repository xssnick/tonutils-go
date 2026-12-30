package tlb

import (
	"fmt"
	"math/big"
	"math/bits"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// gramsU128 holds a Grams amount as a fixed 128-bit unsigned integer.
//
// Grams is VarUInteger 16 — fifteen bytes at most, so 120 bits — and the
// augmentation of every currency-carrying dictionary sums two of them at every
// fork it rebuilds. Routing that through big.Int costs two heap objects per
// amount for arithmetic a pair of machine words does exactly, and a block
// collation performs it tens of thousands of times. The width is chosen to
// cover the encoding rather than the domain: no valid amount comes close, and
// a sum that would overflow is reported instead of wrapping.
type gramsU128 struct {
	hi, lo uint64
}

func (g gramsU128) bitLen() int {
	if g.hi != 0 {
		return 64 + bits.Len64(g.hi)
	}
	return bits.Len64(g.lo)
}

// loadGramsU128 reads a Grams: a 4-bit byte length followed by that many bytes,
// big-endian. Up to seven bytes and the length fit in the first word.
// A longer value needs a second read for its low 64 bits.
func loadGramsU128(s *cell.Slice) (gramsU128, error) {
	word := s.PreloadUInt64Padded()
	width := uint(word>>60) * 8
	if s.BitsLeft() < 4+width {
		// Match the partial cursor of separate length, high and low reads.
		if _, err := s.LoadUInt(4); err != nil {
			return gramsU128{}, fmt.Errorf("failed to load grams length: %w", err)
		}
		if width > 64 {
			if _, err := s.LoadUInt(width - 64); err != nil {
				return gramsU128{}, fmt.Errorf("failed to load grams value: %w", err)
			}
			width = 64
		}
		_, err := s.LoadUInt(width)
		return gramsU128{}, fmt.Errorf("failed to load grams value: %w", err)
	}
	if width != 0 && byte(word>>52) == 0 {
		s.SkipFirst(4+width, 0)
		return gramsU128{}, fmt.Errorf("grams value has a leading zero byte")
	}
	var v gramsU128
	if width == 0 {
		s.SkipFirst(4, 0)
		return gramsU128{}, nil
	}
	if width == 64 {
		s.SkipFirst(4, 0)
		v0, _ := s.LoadUInt(64)
		v.lo = v0
	} else if width <= 56 {
		v.lo = word << 4 >> ((-width) & 63)
		s.SkipFirst(4+width, 0)
	} else {
		v.hi = word << 4 >> ((-width) & 63)
		s.SkipFirst(4+width-64, 0)
		v.lo, _ = s.LoadUInt(64)
	}
	return v, nil
}

// storeTo appends the canonical encoding: the byte length in 4 bits, then that
// many bytes with no leading zero. This is StoreBigVarUInt(v, 16) without the
// big.Int, including its refusal of anything needing sixteen bytes.
func (g gramsU128) storeTo(b *cell.Builder) error {
	ln := uint((g.bitLen() + 7) / 8)
	if ln >= 16 {
		return fmt.Errorf("grams value does not fit VarUInteger 16")
	}
	if b.BitsLeft() >= 4+8*ln {
		if ln <= 7 {
			return b.StoreUInt(uint64(ln)<<(8*ln)|g.lo, 4+8*ln)
		}
		hi := (ln - 8) * 8
		if err := b.StoreUInt(uint64(ln)<<hi|g.hi, 4+hi); err != nil {
			return err
		}
		return b.StoreUInt(g.lo, 64)
	}
	// Preserve partial writes on a short builder.
	if err := b.StoreUInt(uint64(ln), 4); err != nil {
		return err
	}
	if ln == 0 {
		return nil
	}
	if ln <= 8 {
		return b.StoreUInt(g.lo, ln*8)
	}
	if err := b.StoreUInt(g.hi, (ln-8)*8); err != nil {
		return err
	}
	return b.StoreUInt(g.lo, 64)
}

// greater reports g > o.
func (g gramsU128) greater(o gramsU128) bool {
	if g.hi != o.hi {
		return g.hi > o.hi
	}
	return g.lo > o.lo
}

// String prints the value in decimal for diagnostics. It allocates, which is
// fine: every caller is an error path.
func (g gramsU128) String() string {
	return new(big.Int).Or(
		new(big.Int).Lsh(new(big.Int).SetUint64(g.hi), 64),
		new(big.Int).SetUint64(g.lo),
	).String()
}

func (g gramsU128) add(o gramsU128) (gramsU128, error) {
	lo, carry := bits.Add64(g.lo, o.lo, 0)
	hi, overflow := bits.Add64(g.hi, o.hi, carry)
	if overflow != 0 {
		return gramsU128{}, fmt.Errorf("grams sum overflows 128 bits")
	}
	return gramsU128{hi: hi, lo: lo}, nil
}

// skipVarUInt advances past a VarUInteger sz without materialising its value.
// Reading a number only to discard it costs a big.Int; skipping costs nothing.
func skipVarUInt(s *cell.Slice, sz uint64) error {
	szLen := uint(bits.Len64(sz - 1))
	ln, err := s.LoadUInt(szLen)
	if err != nil {
		return err
	}
	return s.SkipBits(uint(ln) * 8)
}

// skipGrams advances past a Grams (VarUInteger 16) field.
func skipGrams(s *cell.Slice) error {
	return skipVarUInt(s, 16)
}

// addGramsSlices reads one Grams from each slice and appends their sum.
func addGramsSlices(b *cell.Builder, left, right *cell.Slice) error {
	lg, err := loadGramsU128(left)
	if err != nil {
		return fmt.Errorf("failed to load left grams: %w", err)
	}
	rg, err := loadGramsU128(right)
	if err != nil {
		return fmt.Errorf("failed to load right grams: %w", err)
	}
	sum, err := lg.add(rg)
	if err != nil {
		return err
	}
	return sum.storeTo(b)
}

// bothExtraDictsAbsent reports whether neither slice carries an extra-currency
// dictionary, without consuming either.
//
// This matters because the overwhelming majority of amounts carry no extra
// currencies at all, and LoadDict builds a Dictionary even for an absent one.
func bothExtraDictsAbsent(left, right *cell.Slice) (bool, error) {
	lHas, err := left.BitAt(0)
	if err != nil {
		return false, fmt.Errorf("failed to peek left extra currencies: %w", err)
	}
	rHas, err := right.BitAt(0)
	if err != nil {
		return false, fmt.Errorf("failed to peek right extra currencies: %w", err)
	}
	return lHas|rHas == 0, nil
}

// Boundary checks accept leading zeroes. The common case has no extra
// currencies. Leave the cursor untouched on other encodings so the general
// reader can account for references, trace hooks and partial errors.
func skipCurrencyWithoutExtras(s *cell.Slice, fees bool) bool {
	// A nonzero byte length needs at least 13 bits including the tag.
	if !fees && s.BitsLeft() < 13 {
		return s.PreloadUInt16Padded() < 1<<11 && s.SkipFirst(5, 0)
	}
	word := s.PreloadUInt64Padded()
	start := uint(0)
	if fees {
		start = 4 + uint(word>>60)*8
	}
	// If the second length lies beyond this word, the estimate is
	// already greater than 64 and is replaced below.
	end := start + 5 + uint(word<<(start&63)>>60)*8
	if end <= 64 {
		return word>>((64-end)&63)&1 == 0 && s.SkipFirst(end, 0)
	}
	if start > 60 {
		// The leading fees put the second length beyond the first word.
		other := *s
		if !other.SkipFirst(start, 0) {
			return false
		}
		end = start + 5 + uint(other.PreloadUInt16Padded()>>12)*8
	}
	if end > s.BitsLeft() {
		return false
	}
	b, _ := s.BitAt(end - 1)
	return b == 0 && s.SkipFirst(end, 0)
}

// Combination, unlike skipping, requires minimal Grams encodings and
// an exact extra. Otherwise let the general reader handle the field.
func smallCurrency(s *cell.Slice, fees bool) (fee, amount uint64, ok bool) {
	width := s.BitsLeft()
	if width > 64 || width < 5 {
		return
	}
	word, _ := s.PreloadUInt(width)
	if word&1 != 0 {
		return
	}
	head := uint(word>>((width-4)&63)) * 8
	if fees {
		if head+9 > width {
			return
		}
		width -= 4 + head
		fee = (word >> (width & 63)) & ((1 << (head & 63)) - 1)
		if (uint(bits.Len64(fee))+7)&^7 != head {
			return
		}
		if width == 5 {
			return fee, 0, word&31 == 0
		}
		head = (uint(word>>((width-4)&63)) & 15) * 8
	}
	if head+5 != width {
		return
	}
	amount = (word >> 1) & ((1 << (head & 63)) - 1)
	return fee, amount, (uint(bits.Len64(amount))+7)&^7 == head
}

// Fall back before either cursor changes for wide sums, extra currencies,
// partial fields, or an output that might fill the builder.
func combineSmallCurrency(dst *cell.Builder, left, right *cell.Slice, fees bool) bool {
	if left == right || left.BitsLeft() > 64 || right.BitsLeft() > 64 {
		return false
	}
	// Two zero amounts with empty extra-currency dictionaries.
	if !fees && left.BitsLeft() == 5 && right.BitsLeft() == 5 &&
		left.PreloadUInt16Padded()|right.PreloadUInt16Padded() == 0 {
		if dst.StoreUInt(0, 5) != nil {
			return false
		}
		left.SkipFirst(5, 0)
		right.SkipFirst(5, 0)
		return true
	}

	lf, lv, ok := smallCurrency(left, fees)
	if !ok {
		return false
	}
	rf, rv, ok := smallCurrency(right, fees)
	if !ok {
		return false
	}
	// Each input uses at most seven value bytes.
	amount := lv + rv
	n := uint(bits.Len64(amount)+7) / 8
	out := (uint64(n)<<(n*8) | amount) << 1
	width := n*8 + 5
	if fees {
		fee := lf + rf
		m := uint(bits.Len64(fee)+7) / 8
		out |= (uint64(m)<<(m*8) | fee) << width
		width += m*8 + 4
	}
	if width > 64 {
		return false
	}
	if err := dst.StoreUInt(out, width); err != nil {
		return false
	}
	left.SkipFirst(left.BitsLeft(), 0)
	right.SkipFirst(right.BitsLeft(), 0)
	return true
}
