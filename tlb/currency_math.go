package tlb

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// ErrCurrencyCollectionUnderflow is returned by CurrencyCollection.Sub when the
// subtrahend is greater than the minuend, either in grams or in any extra currency
// (including extra currency ids that are missing on the minuend side).
var ErrCurrencyCollectionUnderflow = errors.New("currency collection underflow")

// Add returns c + other without mutating either operand.
func (c CurrencyCollection) Add(other CurrencyCollection) (CurrencyCollection, error) {
	grams := new(big.Int).Add(c.Coins.nanoValue(), other.Coins.nanoValue())

	extra, err := addExtraCurrencyDicts(c.ExtraCurrencies, other.ExtraCurrencies)
	if err != nil {
		return CurrencyCollection{}, fmt.Errorf("failed to add extra currencies: %w", err)
	}

	return CurrencyCollection{
		Coins:           Coins{decimals: 9, val: grams},
		ExtraCurrencies: extra,
	}, nil
}

// Sub returns c - other without mutating either operand. Missing currencies,
// negative results and insufficient balances wrap ErrCurrencyCollectionUnderflow.
func (c CurrencyCollection) Sub(other CurrencyCollection) (CurrencyCollection, error) {
	grams := new(big.Int).Sub(c.Coins.nanoValue(), other.Coins.nanoValue())
	if grams.Sign() < 0 {
		return CurrencyCollection{}, fmt.Errorf("%w: grams %s < %s",
			ErrCurrencyCollectionUnderflow, c.Coins.nanoValue().String(), other.Coins.nanoValue().String())
	}

	extra, ok, err := subExtraCurrencyDicts(c.ExtraCurrencies, other.ExtraCurrencies)
	if err != nil {
		return CurrencyCollection{}, fmt.Errorf("failed to subtract extra currencies: %w", err)
	}
	if !ok {
		return CurrencyCollection{}, fmt.Errorf("%w: extra currencies", ErrCurrencyCollectionUnderflow)
	}

	return CurrencyCollection{
		Coins:           Coins{decimals: 9, val: grams},
		ExtraCurrencies: extra,
	}, nil
}

// Equals compares grams numerically and extra currencies by dictionary root.
// Nil and empty extra-currency dictionaries are equivalent.
func (c CurrencyCollection) Equals(other CurrencyCollection) bool {
	if c.Coins.nanoValue().Cmp(other.Coins.nanoValue()) != 0 {
		return false
	}

	left, right := extraDictRoot(c.ExtraCurrencies), extraDictRoot(other.ExtraCurrencies)
	if (left == nil) != (right == nil) {
		return false
	}
	if left == nil {
		return true
	}
	return left.HashKeyAt(0) == right.HashKeyAt(0)
}

// GreaterOrEqual reports whether every currency in c covers other.
func (c CurrencyCollection) GreaterOrEqual(other CurrencyCollection) (bool, error) {
	if c.Coins.nanoValue().Cmp(other.Coins.nanoValue()) < 0 {
		return false, nil
	}
	_, ok, err := subExtraCurrencyDicts(c.ExtraCurrencies, other.ExtraCurrencies)
	if err != nil {
		return false, fmt.Errorf("failed to compare extra currencies: %w", err)
	}
	return ok, nil
}

func extraDictRoot(d *cell.Dictionary) *cell.Cell {
	if d == nil || d.IsEmpty() {
		return nil
	}
	return d.AsCell()
}

type extraCurrencyEntry struct {
	key   uint32
	value *cell.Cell // raw leaf payload, VarUIntegerPos 32
}

// Preserve the raw payload of untouched currencies, including any trailing data.
func forEachExtraCurrency(d *cell.Dictionary, visit func(uint32, *cell.Cell)) error {
	var entryErr error
	err := d.ForEachRaw(func(key []byte, value cell.Slice) error {
		if entryErr != nil {
			return nil
		}
		// Sub accepts caller-built dictionaries. A 31-bit key also occupies
		// four bytes, so check the bit count before reading the first 32 bits.
		if bits := d.GetKeySize(); bits < 32 {
			entryErr = fmt.Errorf("failed to load extra currency id: %w", cell.ErrNotEnoughData(int(bits), 32))
			return nil
		}

		payload, err := value.ToCell()
		if err != nil {
			entryErr = fmt.Errorf("failed to capture extra currency value: %w", err)
			return nil
		}
		visit(binary.BigEndian.Uint32(key), payload)
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to load extra currency dict: %w", err)
	}
	return entryErr
}

// loadExtraCurrencyAmount parses a canonical positive VarUInteger 32 payload.
func loadExtraCurrencyAmount(payload *cell.Cell) (*big.Int, error) {
	s, err := payload.BeginParse()
	if err != nil {
		return nil, err
	}
	return loadExtraCurrencyAmountSlice(s)
}

// loadExtraCurrencyAmountSlice parses a canonical positive VarUInteger 32
// prefix of the slice. Trailing data is left in the slice for the caller to
// judge: arithmetic accepts it like C++ as_integer_skip, while dictionary
// validation must reject it like C++ validate_skip + empty_ext.
func loadExtraCurrencyAmountSlice(s *cell.Slice) (*big.Int, error) {
	ln, err := s.LoadUInt(5) // len:(#< 32)
	if err != nil {
		return nil, fmt.Errorf("failed to load extra currency value length: %w", err)
	}
	if ln == 0 || ln >= 32 {
		return nil, fmt.Errorf("invalid extra currency value length %d, must be in [1..31]", ln)
	}

	data, err := s.LoadSlice(uint(ln) * 8)
	if err != nil {
		return nil, fmt.Errorf("failed to load extra currency value: %w", err)
	}
	if data[0] == 0 {
		return nil, fmt.Errorf("non-canonical extra currency value with leading zero byte")
	}
	return new(big.Int).SetBytes(data), nil
}

func storeExtraCurrencyAmount(amount *big.Int) (*cell.Cell, error) {
	if amount == nil || amount.Sign() <= 0 {
		// Zero entries must be removed instead of stored.
		return nil, fmt.Errorf("extra currency value must be strictly positive")
	}
	b := cell.BeginCell()
	if err := b.StoreBigVarUInt(amount, 32); err != nil {
		return nil, fmt.Errorf("failed to store extra currency value: %w", err)
	}
	return b.EndCell(), nil
}

// addExtraCurrencyDicts structurally reuses unique dictionary subtrees and
// only decodes and rebuilds colliding currency values.
func addExtraCurrencyDicts(a, b *cell.Dictionary) (*cell.Dictionary, error) {
	if b == nil || b.IsEmpty() {
		return a, nil
	}
	if a == nil || a.IsEmpty() {
		return b, nil
	}

	result := a.Copy()
	if err := result.CombineWith(b, addExtraCurrencyValues); err != nil {
		return nil, err
	}
	return result, nil
}

func addExtraCurrencyValues(left, right *cell.Slice, dst *cell.Builder) error {
	x, err := loadExtraCurrencyAmountSlice(left)
	if err != nil {
		return fmt.Errorf("failed to load left extra currency value: %w", err)
	}
	y, err := loadExtraCurrencyAmountSlice(right)
	if err != nil {
		return fmt.Errorf("failed to load right extra currency value: %w", err)
	}
	if err = dst.StoreBigVarUInt(x.Add(x, y), 32); err != nil {
		return fmt.Errorf("failed to store extra currency value: %w", err)
	}
	return nil
}

// subExtraCurrencyDicts reuses the minuend when b is empty and drops exact-zero
// results. It returns ok=false when b contains a missing or insufficient value.
func subExtraCurrencyDicts(a, b *cell.Dictionary) (*cell.Dictionary, bool, error) {
	if b == nil || b.IsEmpty() {
		return a, true, nil
	}
	if a == nil || a.IsEmpty() {
		return nil, false, nil
	}

	var left []extraCurrencyEntry
	err := forEachExtraCurrency(a, func(key uint32, value *cell.Cell) {
		left = append(left, extraCurrencyEntry{key: key, value: value})
	})
	if err != nil {
		return nil, false, err
	}

	rightByKey := make(map[uint32]*cell.Cell)
	err = forEachExtraCurrency(b, func(key uint32, value *cell.Cell) {
		rightByKey[key] = value
	})
	if err != nil {
		return nil, false, err
	}

	result := cell.NewDict(32)
	empty := true

	for _, e := range left {
		otherValue, collides := rightByKey[e.key]
		if !collides {
			if err = result.SetIntKey(new(big.Int).SetUint64(uint64(e.key)), e.value); err != nil {
				return nil, false, err
			}
			empty = false
			continue
		}
		delete(rightByKey, e.key)

		x, err := loadExtraCurrencyAmount(e.value)
		if err != nil {
			return nil, false, fmt.Errorf("extra currency %d: %w", e.key, err)
		}
		y, err := loadExtraCurrencyAmount(otherValue)
		if err != nil {
			return nil, false, fmt.Errorf("extra currency %d: %w", e.key, err)
		}

		diff := new(big.Int).Sub(x, y)
		switch diff.Sign() {
		case -1:
			return nil, false, nil // underflow
		case 0:
			continue // exact zero results are dropped, never stored
		}

		payload, err := storeExtraCurrencyAmount(diff)
		if err != nil {
			return nil, false, fmt.Errorf("extra currency %d: %w", e.key, err)
		}
		if err = result.SetIntKey(new(big.Int).SetUint64(uint64(e.key)), payload); err != nil {
			return nil, false, err
		}
		empty = false
	}

	if len(rightByKey) != 0 {
		// keys present in b but missing in a
		return nil, false, nil
	}

	if empty {
		return nil, true, nil
	}
	return result, true, nil
}
