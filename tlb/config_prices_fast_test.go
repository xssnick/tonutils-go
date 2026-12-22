package tlb

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestCompletePriceTables(t *testing.T) {
	// Keep the reflection decoder as an oracle, including partially written
	// fields, error status and the position after a short input.
	type slowStorage ConfigStoragePrices
	type slowForward ConfigMsgForwardPrices
	storage := ConfigStoragePrices{ValidSince: 0xfedcba98, BitPrice: 1, CellPrice: 1 << 35, MCBitPrice: ^uint64(0), MCCellPrice: 1 << 63}
	forward := ConfigMsgForwardPrices{LumpPrice: 1 << 48, BitPrice: ^uint64(0), CellPrice: 1 << 63, IHRFactor: 0xabcdef01, FirstFrac: 0x92ff, NextFrac: 0x1289}
	for _, table := range []any{storage, forward} {
		root, err := ToCell(table)
		if err != nil {
			t.Fatal(err)
		}
		sl := root.MustBeginParse()
		all := sl.MustPreloadSlice(sl.BitsLeft())
		for _, offset := range []uint{0, 3} {
			for bits := uint(0); bits <= sl.BitsLeft(); bits++ {
				b := cell.BeginCell().MustStoreUInt(0, offset).MustStoreSlice(all, bits)
				if bits == sl.BitsLeft() {
					b.MustStoreUInt(5, 3)
				}
				a := b.ToSlice()
				_ = a.SkipBits(offset)
				other := a.Copy()
				var same bool
				var e1, e2 error
				switch table.(type) {
				case ConfigStoragePrices:
					var x ConfigStoragePrices
					var y slowStorage
					e1 = LoadFromCell(&x, a)
					e2 = LoadFromCell(&y, other)
					same = x == ConfigStoragePrices(y)
				case ConfigMsgForwardPrices:
					var x ConfigMsgForwardPrices
					var y slowForward
					e1 = LoadFromCell(&x, a)
					e2 = LoadFromCell(&y, other)
					same = x == ConfigMsgForwardPrices(y)
				}
				if !same || (e1 == nil) != (e2 == nil) || !a.BitsEqual(other) || bits == sl.BitsLeft() && e1 != nil {
					t.Fatalf("%T offset=%d length=%d: %v vs %v", table, offset, bits, e1, e2)
				}
			}
		}
	}
}

func TestConfigPriceTags(t *testing.T) {
	for _, table := range []any{
		ConfigStoragePrices{ValidSince: 123, MCCellPrice: 999},
		ConfigMsgForwardPrices{LumpPrice: 123, NextFrac: 999},
	} {
		root, err := ToCell(table)
		if err != nil {
			t.Fatal(err)
		}

		body := root.MustBeginParse()
		_ = body.SkipBits(8)
		bad := cell.BeginCell().MustStoreUInt(0, 8).MustStoreSlice(body.MustPreloadSlice(body.BitsLeft()), body.BitsLeft()).ToSlice()
		var out any
		switch table.(type) {
		case ConfigStoragePrices:
			out = new(ConfigStoragePrices)
		case ConfigMsgForwardPrices:
			out = new(ConfigMsgForwardPrices)
		}
		if err := LoadFromCell(out, bad); err == nil || !bad.BitsEqual(body) {
			t.Fatalf("%T: invalid magic, err=%v, remaining=%d", table, err, bad.BitsLeft())
		}
		if err := LoadFromCell(out, body, true); err != nil || body.BitsLeft() != 0 {
			t.Fatalf("%T: skipped magic, err=%v, remaining=%d", table, err, body.BitsLeft())
		}
		roundTrip, err := ToCell(out)
		if err != nil || roundTrip.HashKey() != root.HashKey() {
			t.Fatalf("%T: round trip failed: %v", table, err)
		}
	}
}
