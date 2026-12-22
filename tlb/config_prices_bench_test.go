package tlb

import "testing"

func BenchmarkLoadConfigPrices(b *testing.B) {
	for _, tc := range []struct {
		name   string
		prices any
	}{
		{"Storage", &ConfigStoragePrices{ValidSince: 1, BitPrice: 2, CellPrice: 3, MCBitPrice: 4, MCCellPrice: 5}},
		{"Forward", &ConfigMsgForwardPrices{LumpPrice: 1, BitPrice: 2, CellPrice: 3, IHRFactor: 4, FirstFrac: 5, NextFrac: 6}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			root, err := ToCell(tc.prices)
			if err != nil {
				b.Fatal(err)
			}
			src := root.MustBeginParse()
			for b.Loop() {
				if err := LoadFromCell(tc.prices, src.Copy()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
