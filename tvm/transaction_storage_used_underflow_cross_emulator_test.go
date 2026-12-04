//go:build cgo && tvm_cross_emulator

package tvm

import (
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestTVMCrossEmulatorTransactionStorageUsedRootShrink(t *testing.T) {
	if _, err := os.Stat("vm/cross-emulate-test/lib/libemulator.dylib"); err != nil {
		t.Skipf("reference emulator library is unavailable: %v", err)
	}

	now := uint32(tonopsTestTime.Unix())
	code := cell.BeginCell().MustStoreUInt(0xC0DE, 16).EndCell()
	data := cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()
	msg := mustTransactionMsgCell(t, &tlb.InternalMessage{
		IHRDisabled: true,
		SrcAddr:     internalEmulationSrcAddr,
		DstAddr:     tonopsTestAddr,
		Amount:      tlb.FromNanoTONU(0),
		Body:        cell.BeginCell().EndCell(),
	})
	baseConfigRoot := mustReferenceTransactionConfigRoot(t)
	configRoot := referenceTransactionConfigRootWithGlobalVersion(t, baseConfigRoot, 14)
	for _, tc := range []struct {
		name  string
		cells int64
	}{
		{"zero cells forces full recount", 0},
		{"nonzero cells preserve root-bit delta", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shard := buildTransactionTestShardAccountWithStorageInfo(t, tonopsTestAddr, code, data, 256, tlb.StorageInfo{
				StorageUsed: tlb.StorageUsed{
					CellsUsed: big.NewInt(tc.cells),
					BitsUsed:  big.NewInt(0),
				},
				StorageExtra: tlb.StorageExtraNone{},
				LastPaid:     now,
				DuePayment:   transactionCoinsPtr(big.NewInt(1)),
			})
			got, goErr := testEmulateTransaction(NewTVM(), shard, msg, testTxParams{
				Address: tonopsTestAddr, Now: now, BlockLT: transactionTestLogicalTime,
				LogicalTime: transactionTestLogicalTime, RandSeed: tonopsTestSeed, ConfigRoot: configRoot,
			})
			ref, refErr := runReferenceOrdinaryTransactionWithConfigRoot(shard, msg, now, uint64(transactionTestLogicalTime), tonopsTestSeed, configRoot)
			if tc.cells != 0 {
				if refErr == nil || !strings.Contains(refErr.Error(), "cannot serialize new transaction") {
					t.Fatalf("C++ error = %v, want wrapped storage-used serialization rejection", refErr)
				}
				if goErr == nil || !strings.Contains(goErr.Error(), "failed to serialize account state") {
					t.Fatalf("Go error = %v, want account-state serialization rejection", goErr)
				}
				return
			}
			if goErr != nil || refErr != nil {
				t.Fatalf("zero-cell recount failed: Go=%v C++=%v", goErr, refErr)
			}
			if got.TransactionCell.HashKey() != ref.txCell.HashKey() || got.NextAccount.ShardAccountCell().HashKey() != ref.shardCell.HashKey() {
				t.Fatal("transaction or shard-account commitment differs after recount")
			}
			usage := got.NextAccount.State().StorageInfo.StorageUsed
			if usage.CellsUsed.Uint64() != 3 || usage.BitsUsed.Sign() <= 0 {
				t.Fatalf("recounted storage usage %+v, want storage root, code and data", usage)
			}
		})
	}
}
