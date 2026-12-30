package tvm

import (
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

func TestGovernanceStorageVersion18(t *testing.T) {
	addr := address.MustParseRawAddr("-1:181331200204551f76b0557812b4aea28b45fe02513c6c36695d515345e23d57")
	code := cell.BeginCell().MustStoreUInt(1, 8).EndCell()
	oldData := cell.BeginCell().MustStoreUInt(5, 8).EndCell()
	newData := cell.BeginCell().MustStoreRef(oldData).EndCell()
	extra := cell.NewDict(32)
	if err := extra.SetIntKey(big.NewInt(1), cell.BeginCell().MustStoreVarUInt(7, 32).EndCell()); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		version uint32
		special bool
		zero    bool
	}{
		{17, true, false}, {18, true, true}, {18, false, false},
	} {
		shard := buildTransactionTestStoredShardAccount(t, addr, tlb.AccountStatusActive, 1000, tlb.StorageInfo{
			StorageUsed:  tlb.StorageUsed{CellsUsed: big.NewInt(3), BitsUsed: big.NewInt(160)},
			StorageExtra: tlb.StorageExtraNone{},
		}, &tlb.StateInit{Code: code, Data: oldData}, nil)
		prepared, err := PrepareAccount(shard, addr)
		if err != nil {
			t.Fatal(err)
		}
		prepared.runtime.isSpecial = tt.special
		built, err := buildTransactionAccountCell(&prepared.runtime, tlb.AccountStatusActive, big.NewInt(1000), extra, 2, 0, nil, code, newData, nil, nil, false, transactionTestConfigWithGlobalVersion(t, tt.version), vm.LoadedCells{})
		if err != nil {
			t.Fatal(err)
		}
		var stored tlb.AccountState
		if err = tlb.LoadFromCell(&stored, built.cell.MustBeginParse()); err != nil {
			t.Fatal(err)
		}
		if (stored.StorageInfo.StorageUsed.CellsUsed.Sign() == 0) != tt.zero || (stored.StorageInfo.StorageUsed.BitsUsed.Sign() == 0) != tt.zero {
			t.Errorf("v%d special=%v stored usage %+v", tt.version, tt.special, stored.StorageInfo.StorageUsed)
		}
		if stored.ExtraCurrencies.IsEmpty() || stored.ExtraCurrencies.AsCell().HashKey() != extra.AsCell().HashKey() {
			t.Fatal("extra-currency balance changed")
		}
		if tt.zero && (built.storageStat != nil || built.storageCellForStat != nil || transactionStorageExtraDictHash(stored.StorageInfo.StorageExtra) != nil) {
			t.Fatal("governance account retained storage stat")
		}
	}
}

func TestGovernanceStorageFromMasterchainConfig(t *testing.T) {
	fundamental := cell.NewDict(256)
	if err := fundamental.SetIntKey(new(big.Int).SetBytes(tickTockTestAddr.Data()), cell.BeginCell().EndCell()); err != nil {
		t.Fatal(err)
	}
	param, err := tlb.ToCell(&tlb.FundamentalSmartContractAddresses{Addresses: fundamental})
	if err != nil {
		t.Fatal(err)
	}
	data := cell.BeginCell().MustStoreUInt(23, 8).EndCell()
	updatedData := cell.BeginCell().MustStoreRef(data).EndCell()
	code := transactionFuzzTickTockStateOnlyCode(t, updatedData, updatedData)
	account, err := buildTickTockShardAccountForTest(t, tickTockTestAddr, code, data, tickTockTestBalance)
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []uint32{17, 18} {
		cfg := transactionTestConfigWithParams(t, map[uint32]*cell.Cell{
			tlb.ConfigParamGlobalVersion:           transactionTestGlobalVersionCell(t, version),
			tlb.ConfigParamFundamentalSMCAddresses: param,
		})
		result, err := testEmulateTickTockTransaction(NewTVM(), account, false, testTxParams{
			Config: cfg, Now: uint32(tonopsTestTime.Unix()), RandSeed: tonopsTestSeed,
		})
		if err != nil {
			t.Fatal(err)
		}
		state := testResultAccountState(result)
		if state.StateInit.Data.HashKey() != updatedData.HashKey() {
			t.Fatalf("v%d tick did not commit the new governance state", version)
		}
		usage := state.StorageInfo.StorageUsed
		if (usage.CellsUsed.Sign() == 0) != (version >= 18) || (usage.BitsUsed.Sign() == 0) != (version >= 18) {
			t.Fatalf("v%d governance tick stored usage %+v", version, usage)
		}
	}
}
