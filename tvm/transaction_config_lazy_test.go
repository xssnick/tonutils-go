package tvm

import (
	"math/big"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

// A node serving a config out of its storage hands over a lazily parsed root, so a
// config param sitting below the materialized part is still a pruned placeholder when
// the strict loaders inspect it. Everything that reads the declared size of such a cell
// instead of parsing it sees the placeholder, not the record.
func lazyReparse(t *testing.T, c *cell.Cell) *cell.Cell {
	t.Helper()

	roots, _, err := cell.FromBOCMultiRootReader(cell.NewBOCNoCopyReader(c.ToBOC()), cell.BOCParseOptions{Lazy: true})
	if err != nil {
		t.Fatalf("failed to reparse config root lazily: %v", err)
	}
	if len(roots) != 1 {
		t.Fatalf("lazy reparse produced %d roots, want 1", len(roots))
	}
	return roots[0]
}

func TestTransactionLoadGasPricesStrictAcceptsLazyConfigRoot(t *testing.T) {
	prices := tlb.ConfigGasLimitsPrices{
		HasFlatPricing:          true,
		FlatGasLimit:            1000,
		FlatGasPrice:            1000000,
		HasSeparateSpecialLimit: true,
		GasPrice:                65536000,
		GasLimit:                1000000,
		SpecialGasLimit:         1000000,
		GasCredit:               10000,
		BlockGasLimit:           10000000,
		FreezeDueLimit:          100000000,
		DeleteDueLimit:          1000000000,
	}

	root := buildTransactionConfigRoot(t, map[uint32]*cell.Cell{
		tlb.ConfigParamGasPricesBasechain: transactionFeesGasPricesCell(t, prices),
	})

	for _, tc := range []struct {
		name string
		root *cell.Cell
	}{
		{name: "materialized", root: root},
		{name: "lazy", root: lazyReparse(t, root)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := transactionLoadGasPricesStrict(tlb.BlockchainConfig{Root: tc.root}, false)
			if err != nil {
				t.Fatalf("strict gas prices load failed: %v", err)
			}
			if *got != prices {
				t.Fatalf("gas prices = %+v, want %+v", *got, prices)
			}
		})
	}
}

func TestTransactionLoadGasPricesStrictRejectsTrailingData(t *testing.T) {
	prices := tlb.ConfigGasLimitsPrices{
		GasPrice:       65536000,
		GasLimit:       1000000,
		GasCredit:      10000,
		BlockGasLimit:  10000000,
		FreezeDueLimit: 100000000,
		DeleteDueLimit: 1000000000,
	}
	priceCell := transactionFeesGasPricesCell(t, prices)

	padded := cell.BeginCell().MustStoreBuilder(priceCell.ToBuilder()).MustStoreUInt(0, 1).EndCell()

	root := buildTransactionConfigRoot(t, map[uint32]*cell.Cell{
		tlb.ConfigParamGasPricesBasechain: padded,
	})

	for _, tc := range []struct {
		name string
		root *cell.Cell
	}{
		{name: "materialized", root: root},
		{name: "lazy", root: lazyReparse(t, root)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := transactionLoadGasPricesStrict(tlb.BlockchainConfig{Root: tc.root}, false); err == nil {
				t.Fatal("strict gas prices load accepted a param with trailing data")
			}
		})
	}
}

func TestPrepareBlockchainConfigLoadsLazyFundamentalAccounts(t *testing.T) {
	params := transactionReportStrictConfigParams(t)
	fundamental := cell.NewDict(256)
	if err := fundamental.SetIntKey(big.NewInt(0), cell.BeginCell().EndCell()); err != nil {
		t.Fatal(err)
	}
	param, err := tlb.ToCell(&tlb.FundamentalSmartContractAddresses{Addresses: fundamental})
	if err != nil {
		t.Fatal(err)
	}
	params[tlb.ConfigParamFundamentalSMCAddresses] = param

	config, err := PrepareBlockchainConfig(lazyReparse(t, buildTransactionConfigRoot(t, params)))
	if err != nil {
		t.Fatal(err)
	}
	if !config.IsSpecialAccount([32]byte{}) {
		t.Fatal("fundamental account behind a lazy config branch was not loaded")
	}
}

func TestPrepareBlockchainConfigLoadsLazyWorkchains(t *testing.T) {
	params := transactionReportStrictConfigParams(t)
	params[tlb.ConfigParamWorkchains] = buildTransactionResult39WorkchainsConfig(t)

	config, err := PrepareBlockchainConfig(lazyReparse(t, buildTransactionConfigRoot(t, params)))
	if err != nil {
		t.Fatal(err)
	}
	descr, found, checksEnabled := config.workchainDescr(0)
	if !checksEnabled || !found {
		t.Fatal("basechain behind a lazy config branch was not loaded")
	}
	if !descr.AcceptMessages() || !descr.ValidAddressLength(256) {
		t.Fatalf("unexpected basechain descriptor: %+v", descr)
	}
}

func TestPreparedConfigStoragePricesPreserveC7Cursor(t *testing.T) {
	dict := cell.NewDict(32)
	for _, since := range []uint32{1 << 31, 1} {
		price, err := tlb.ToCell(&tlb.ConfigStoragePrices{ValidSince: since, CellPrice: uint64(since)})
		if err != nil {
			t.Fatal(err)
		}
		if err = dict.SetIntKey(big.NewInt(int64(since)), price); err != nil {
			t.Fatal(err)
		}
	}

	root := buildTransactionConfigRoot(t, map[uint32]*cell.Cell{tlb.ConfigParamStoragePrices: dict.AsCell()})
	var cfg PreparedBlockchainConfig
	if err := cfg.prepareStoragePrices(tlb.BlockchainConfig{Root: lazyReparse(t, root)}, true); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ now, since uint32 }{{1, 1}, {0, 1 << 31}, {1 << 31, 1 << 31}, {2, 1}} {
		s := cfg.currentStoragePricesSlice(tc.now)
		if s == nil {
			t.Fatalf("no c7 storage prices at %d", tc.now)
		}
		var got tlb.ConfigStoragePrices
		if err := tlb.LoadFromCell(&got, s); err != nil || got.ValidSince != tc.since || got.CellPrice != uint64(tc.since) || s.BitsLeft() != 0 {
			t.Fatalf("at %d: price=%+v, want since=%d, err=%v", tc.now, got, tc.since, err)
		}
	}
}

func TestPreparedConfigWorkchainWalkErrors(t *testing.T) {
	workchains := buildTransactionResult39WorkchainsConfig(t).MustBeginParse().MustLoadDict(32)
	entry, err := workchains.LoadValueByUintKey(0)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := entry.MustToCell()
	bad := cell.BeginCell().EndCell()
	prepare := func(dict *cell.Dictionary, strict bool) (*PreparedBlockchainConfig, error) {
		t.Helper()
		root := buildTransactionConfigRoot(t, map[uint32]*cell.Cell{
			tlb.ConfigParamWorkchains: cell.BeginCell().MustStoreDict(dict).EndCell(),
		})
		var cfg PreparedBlockchainConfig
		err := cfg.prepareWorkchains(tlb.BlockchainConfig{Root: lazyReparse(t, root)}, strict)
		return &cfg, err
	}

	// A malformed descriptor is skipped individually in lenient mode.
	dict := cell.NewDict(32)
	if err = dict.SetIntKey(big.NewInt(0), bad); err != nil {
		t.Fatal(err)
	}
	if err = dict.SetIntKey(big.NewInt(-1), descriptor); err != nil {
		t.Fatal(err)
	}
	if _, err = prepare(dict, true); err == nil || !strings.Contains(err.Error(), "workchain 0 descriptor") {
		t.Fatalf("strict descriptor error: %v", err)
	}
	cfg, err := prepare(dict, false)
	if err != nil || !cfg.hasWorkchains || len(cfg.workchains) != 1 || cfg.workchains[-1] == nil {
		t.Fatalf("lenient workchains=%v, err=%v", cfg.workchains, err)
	}

	// A malformed right branch invalidates the whole walk, including an
	// already decoded left entry. It also outranks an earlier entry error.
	for _, first := range []*cell.Cell{descriptor, bad} {
		left := cell.NewDict(31)
		if err = left.SetIntKey(big.NewInt(0), first); err != nil {
			t.Fatal(err)
		}
		root := cell.BeginCell().MustStoreUInt(0, 2).MustStoreRef(left.AsCell()).MustStoreRef(bad).EndCell()
		if _, err = prepare(root.AsDict(32), true); err == nil || !strings.Contains(err.Error(), "workchains config dict") {
			t.Fatalf("strict walk error: %v", err)
		}
		cfg, err = prepare(root.AsDict(32), false)
		if err != nil || !cfg.hasWorkchains || len(cfg.workchains) != 0 {
			t.Fatalf("partial workchains=%v, err=%v", cfg.workchains, err)
		}
	}
}
