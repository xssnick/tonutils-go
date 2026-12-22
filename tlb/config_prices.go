package tlb

import (
	"errors"
	"math/big"

	"github.com/xssnick/tonutils-go/internal/bigint"
	"github.com/xssnick/tonutils-go/internal/fee"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

type ConfigStoragePrices struct {
	_           Magic  `tlb:"#cc"`
	ValidSince  uint32 `tlb:"## 32"`
	BitPrice    uint64 `tlb:"## 64"`
	CellPrice   uint64 `tlb:"## 64"`
	MCBitPrice  uint64 `tlb:"## 64"`
	MCCellPrice uint64 `tlb:"## 64"`
}

func (c *ConfigStoragePrices) loadComplete(sl *cell.Slice) bool {
	const size = 8 + 32 + 4*64
	if sl.BitsLeft() < size || sl.MustPreloadUInt(8) != 0xcc {
		return false
	}
	_ = sl.SkipBits(8)
	c.ValidSince = uint32(sl.MustLoadUInt(32))
	c.BitPrice = sl.MustLoadUInt(64)
	c.CellPrice = sl.MustLoadUInt(64)
	c.MCBitPrice = sl.MustLoadUInt(64)
	c.MCCellPrice = sl.MustLoadUInt(64)
	return true
}

func (c ConfigStoragePrices) ComputeStorageFee(isMasterchain bool, delta, bits, cells uint64) *big.Int {
	bitPrice, cellPrice := c.storagePricesFor(isMasterchain)

	if total, fits := configStorageFeeRaw(cells, cellPrice, bits, bitPrice, delta); fits {
		return total.CeilShr(16).Big()
	}

	// (cells*cellPrice + bits*bitPrice)*delta spans up to 193 bits, so a price
	// table with fields near 2^64 can leave the fixed-width range. No real
	// config comes close, but the operands are chain data rather than ours:
	// widen instead of truncating.
	return configPricesCeilShiftRight(configStorageFeeRawBig(cells, cellPrice, bits, bitPrice, delta), 16)
}

func (c ConfigStoragePrices) storagePricesFor(isMasterchain bool) (bitPrice, cellPrice uint64) {
	if isMasterchain {
		return c.MCBitPrice, c.MCCellPrice
	}
	return c.BitPrice, c.CellPrice
}

// configStorageFeeRaw returns (cells*cellPrice + bits*bitPrice) * delta and
// reports whether it fits in 128 bits.
func configStorageFeeRaw(cells, cellPrice, bits, bitPrice, delta uint64) (fee.U128, bool) {
	total, fits := fee.Mul64(cells, cellPrice).Add(fee.Mul64(bits, bitPrice))
	if !fits {
		return fee.U128{}, false
	}

	return total.Mul64(delta)
}

func configStorageFeeRawBig(cells, cellPrice, bits, bitPrice, delta uint64) *big.Int {
	total := new(big.Int).Mul(new(big.Int).SetUint64(cells), new(big.Int).SetUint64(cellPrice))
	total.Add(total, new(big.Int).Mul(new(big.Int).SetUint64(bits), new(big.Int).SetUint64(bitPrice)))
	return total.Mul(total, new(big.Int).SetUint64(delta))
}

type ConfigMsgForwardPrices struct {
	_         Magic  `tlb:"#ea"`
	LumpPrice uint64 `tlb:"## 64"`
	BitPrice  uint64 `tlb:"## 64"`
	CellPrice uint64 `tlb:"## 64"`
	IHRFactor uint32 `tlb:"## 32"`
	FirstFrac uint16 `tlb:"## 16"`
	NextFrac  uint16 `tlb:"## 16"`
}

func (c *ConfigMsgForwardPrices) loadComplete(sl *cell.Slice) bool {
	const size = 8 + 3*64 + 32 + 2*16
	if sl.BitsLeft() < size || sl.MustPreloadUInt(8) != 0xea {
		return false
	}
	_ = sl.SkipBits(8)
	c.LumpPrice = sl.MustLoadUInt(64)
	c.BitPrice = sl.MustLoadUInt(64)
	c.CellPrice = sl.MustLoadUInt(64)
	c.IHRFactor = uint32(sl.MustLoadUInt(32))
	c.FirstFrac = uint16(sl.MustLoadUInt(16))
	c.NextFrac = uint16(sl.MustLoadUInt(16))
	return true
}

func (c ConfigMsgForwardPrices) ComputeForwardFee(cells, bits uint64) *big.Int {
	if total, fits := fee.Mul64(c.BitPrice, bits).Add(fee.Mul64(c.CellPrice, cells)); fits {
		return total.CeilShr(16).Add64(c.LumpPrice).Big()
	}

	// Two full-width products need 129 bits in the worst case. Only a price
	// table with fields near 2^64 gets there; keep arbitrary precision for it.
	total := new(big.Int).Mul(new(big.Int).SetUint64(c.BitPrice), new(big.Int).SetUint64(bits))
	total.Add(total, new(big.Int).Mul(new(big.Int).SetUint64(c.CellPrice), new(big.Int).SetUint64(cells)))
	total = configPricesCeilShiftRight(total, 16)
	return total.Add(total, new(big.Int).SetUint64(c.LumpPrice))
}

type ConfigGasLimitsPrices struct {
	HasFlatPricing          bool
	FlatGasLimit            uint64
	FlatGasPrice            uint64
	HasSeparateSpecialLimit bool
	GasPrice                uint64
	GasLimit                uint64
	SpecialGasLimit         uint64
	GasCredit               uint64
	BlockGasLimit           uint64
	FreezeDueLimit          uint64
	DeleteDueLimit          uint64
}

func (c *ConfigGasLimitsPrices) LoadFromCell(loader *cell.Slice) error {
	if loader == nil {
		return errors.New("gas prices slice is nil")
	}

	work := loader.Copy()

	out := ConfigGasLimitsPrices{}

	tag, err := work.PreloadUInt(8)
	if err != nil {
		return err
	}
	if tag == 0xD1 {
		out.HasFlatPricing = true

		if _, err = work.LoadUInt(8); err != nil {
			return err
		}
		if out.FlatGasLimit, err = work.LoadUInt(64); err != nil {
			return err
		}
		if out.FlatGasPrice, err = work.LoadUInt(64); err != nil {
			return err
		}
	}

	mainTag, err := work.LoadUInt(8)
	if err != nil {
		return err
	}
	// The flat-pricing prefix is only defined around the extended record:
	// a flat prefix followed by the plain record is not a valid config.
	if out.HasFlatPricing && mainTag != 0xDE {
		return errors.New("invalid gas prices tag")
	}

	switch mainTag {
	case 0xDD:
		if out.GasPrice, err = work.LoadUInt(64); err != nil {
			return err
		}
		if out.GasLimit, err = work.LoadUInt(64); err != nil {
			return err
		}

		out.SpecialGasLimit = out.GasLimit

		if out.GasCredit, err = work.LoadUInt(64); err != nil {
			return err
		}

	case 0xDE:
		out.HasSeparateSpecialLimit = true

		if out.GasPrice, err = work.LoadUInt(64); err != nil {
			return err
		}
		if out.GasLimit, err = work.LoadUInt(64); err != nil {
			return err
		}
		if out.SpecialGasLimit, err = work.LoadUInt(64); err != nil {
			return err
		}
		if out.GasCredit, err = work.LoadUInt(64); err != nil {
			return err
		}

	default:
		return errors.New("invalid gas prices tag")
	}

	if out.BlockGasLimit, err = work.LoadUInt(64); err != nil {
		return err
	}
	if out.FreezeDueLimit, err = work.LoadUInt(64); err != nil {
		return err
	}
	if out.DeleteDueLimit, err = work.LoadUInt(64); err != nil {
		return err
	}

	// Parsing runs on a copy so a failed record leaves the caller's slice untouched,
	// but on success the loader must be advanced like every other TLB type, otherwise
	// callers cannot tell whether the record was fully consumed.
	if err = loader.SkipBits(loader.BitsLeft() - work.BitsLeft()); err != nil {
		return err
	}

	*c = out
	return nil
}

func (c ConfigGasLimitsPrices) ToCell() (*cell.Cell, error) {
	builder := cell.BeginCell()

	if c.HasFlatPricing {
		builder.MustStoreUInt(0xD1, 8).
			MustStoreUInt(c.FlatGasLimit, 64).
			MustStoreUInt(c.FlatGasPrice, 64)
	}

	if c.HasSeparateSpecialLimit {
		builder.MustStoreUInt(0xDE, 8).
			MustStoreUInt(c.GasPrice, 64).
			MustStoreUInt(c.GasLimit, 64).
			MustStoreUInt(c.SpecialGasLimit, 64).
			MustStoreUInt(c.GasCredit, 64)
	} else {
		builder.MustStoreUInt(0xDD, 8).
			MustStoreUInt(c.GasPrice, 64).
			MustStoreUInt(c.GasLimit, 64).
			MustStoreUInt(c.GasCredit, 64)
	}

	return builder.
		MustStoreUInt(c.BlockGasLimit, 64).
		MustStoreUInt(c.FreezeDueLimit, 64).
		MustStoreUInt(c.DeleteDueLimit, 64).
		EndCell(), nil
}

func (c ConfigGasLimitsPrices) ComputeGasPrice(gasUsed uint64) *big.Int {
	if gasUsed <= c.FlatGasLimit {
		return bigint.FromUint64(c.FlatGasPrice)
	}

	// A single product of two uint64 always fits, so this needs no wide path.
	return fee.Mul64(c.GasPrice, gasUsed-c.FlatGasLimit).CeilShr(16).Add64(c.FlatGasPrice).Big()
}

func configPricesCeilShiftRight(x *big.Int, bits uint) *big.Int {
	if x.Sign() == 0 {
		return big.NewInt(0)
	}

	add := new(big.Int).Lsh(big.NewInt(1), bits)
	add.Sub(add, big.NewInt(1))

	y := new(big.Int).Add(x, add)
	return y.Rsh(y, bits)
}
