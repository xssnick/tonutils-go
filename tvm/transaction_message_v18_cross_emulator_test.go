//go:build cgo && tvm_cross_emulator

package tvm

import (
	"github.com/xssnick/tonutils-go/address"
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

// Compare full transaction and shard-account commitments against a reference
// emulator built with global version 18 transaction rules (TON 63fd327 onward).
func TestTVMCrossEmulatorV18MessageActions(t *testing.T) {
	data := cell.BeginCell().MustStoreUInt(3, 8).EndCell()
	body := cell.BeginCell().MustStoreRef(data).EndCell()
	regular := buildTransactionOutboundInternalCellWithBody(t, 1, body)
	overspend := buildTransactionOutboundInternalCellWithBody(t, 1_000_000_000_000_000, body)
	libs := cell.NewDict(256)
	if err := libs.SetIntKey(big.NewInt(1), cell.BeginCell().MustStoreBoolBit(false).MustStoreRef(data).EndCell()); err != nil {
		t.Fatal(err)
	}
	withLibraries := transactionStateInitLibraryTestMessage(cell.BeginCell().MustStoreUInt(1, 5).MustStoreRef(libs.AsCell()).EndCell(), false, true)
	now := uint32(tonopsTestTime.Unix())
	base := referenceTransactionConfigRootWithGlobalVersion(t, mustReferenceTransactionConfigRoot(t), 18)
	in := transactionPhaseInternalMessage(t, data, 1_000_000_000, false, 0)
	tests := []struct {
		name        string
		messages    []tlb.ActionSendMsg
		bits, cells uint32
		want        transactionActionPhaseExpectation
	}{
		{"free roots", []tlb.ActionSendMsg{{Mode: 1, Msg: regular}, {Mode: 1, Msg: regular}}, 16, 2, transactionActionPhaseExpectation{valid: true, success: true, messagesCreated: 2}},
		{"skipped funds count", []tlb.ActionSendMsg{{Mode: 3, Msg: overspend}, {Mode: 1, Msg: regular}}, 16, 1, transactionActionPhaseExpectation{valid: true, skippedActions: 1, resultCode: 40}},
		{"skipped outbound library", []tlb.ActionSendMsg{{Mode: 2, Msg: withLibraries}, {Mode: 1, Msg: regular}}, 16, 2, transactionActionPhaseExpectation{valid: true, success: true, messagesCreated: 1, skippedActions: 1}},
		{"outbound library", []tlb.ActionSendMsg{{Mode: 0, Msg: withLibraries}}, 16, 2, transactionActionPhaseExpectation{valid: true, resultCode: 34}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			acts := make([]any, len(tc.messages))
			for i, msg := range tc.messages {
				acts[i] = msg
			}
			config := referenceTransactionConfigRootWithOverrides(t, base, map[int32]*cell.Cell{int32(tlb.ConfigParamSizeLimits): transactionTestSizeLimitsV3Cell(t, tc.bits, tc.cells)})
			code := makeTransactionInternalActionsCode(t, buildTransactionActionList(t, acts...), data)
			shard := buildTransactionTestShardAccount(t, tonopsTestAddr, code, data, walletSendTestBalance, now)
			goRes, err := testEmulateTransaction(NewTVM(), shard, in, testTxParams{Address: tonopsTestAddr, Now: now, BlockLT: transactionTestLogicalTime, LogicalTime: transactionTestLogicalTime, RandSeed: tonopsTestSeed, ConfigRoot: config})
			if err != nil {
				t.Fatal(err)
			}
			ref, err := runReferenceOrdinaryTransactionWithConfigRoot(shard, in, now, uint64(transactionTestLogicalTime), tonopsTestSeed, config)
			if err != nil {
				t.Fatal(err)
			}
			assertOrdinaryTransactionActionPhase(t, "Go", goRes.TransactionCell, tc.want)
			assertOrdinaryTransactionActionPhase(t, "C++", ref.txCell, tc.want)
			if goRes.TransactionCell.HashKey() != ref.txCell.HashKey() || goRes.NextAccount.ShardAccountCell().HashKey() != ref.shardCell.HashKey() {
				t.Fatalf("transaction Go=%x C++=%x, shard account Go=%x C++=%x", goRes.TransactionCell.HashKey(), ref.txCell.HashKey(), goRes.NextAccount.ShardAccountCell().HashKey(), ref.shardCell.HashKey())
			}
		})
	}
}

func TestTVMCrossEmulatorV18ExternalStateInitLibraries(t *testing.T) {
	now := uint32(tonopsTestTime.Unix())
	base := mustReferenceTransactionConfigRoot(t)
	code := makeTransactionPrecompiledExternalCode(t, 0, true)
	data := cell.BeginCell().EndCell()
	libs := cell.NewDict(256)
	if err := libs.SetIntKey(big.NewInt(1), cell.BeginCell().MustStoreBoolBit(false).MustStoreRef(code).EndCell()); err != nil {
		t.Fatal(err)
	}
	init := &tlb.StateInit{Code: code, Data: data, Lib: libs}
	stateCell, err := tlb.ToCell(init)
	if err != nil {
		t.Fatal(err)
	}
	addr := address.NewAddress(0, 0, stateCell.Hash())
	shard := buildTransactionTestShardAccount(t, addr, code, data, walletSendTestBalance, now)
	for _, version := range []uint32{17, 18} {
		config := referenceTransactionConfigRootWithGlobalVersion(t, base, version)
		params := testTxParams{Address: addr, Now: now, BlockLT: transactionTestLogicalTime, LogicalTime: transactionTestLogicalTime, RandSeed: tonopsTestSeed, ConfigRoot: config}
		for _, hasLib := range []bool{false, true} {
			msg := &tlb.ExternalMessage{DstAddr: addr, Body: data}
			if hasLib {
				msg.StateInit = init
			}
			root, err := tlb.ToCell(msg)
			if err != nil {
				t.Fatal(err)
			}
			goRes, goErr := testEmulateTransaction(NewTVM(), shard, root, params)
			ref, refErr := runReferenceOrdinaryTransactionWithConfigRoot(shard, root, now, uint64(transactionTestLogicalTime), tonopsTestSeed, config)
			wantError := version >= 18 && hasLib
			if (goErr != nil) != wantError || (refErr != nil) != wantError {
				t.Fatalf("v%d StateInit libraries=%t Go=%v C++=%v", version, hasLib, goErr, refErr)
			}
			if !wantError && (goRes.TransactionCell.HashKey() != ref.txCell.HashKey() || goRes.NextAccount.ShardAccountCell().HashKey() != ref.shardCell.HashKey()) {
				t.Fatalf("v%d libraries=%t accepted external transaction or shard account commitment differs", version, hasLib)
			}
		}
	}
}
