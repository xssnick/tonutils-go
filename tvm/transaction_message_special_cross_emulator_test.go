//go:build cgo && tvm_cross_emulator

package tvm

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

// The reference transaction parser loads a referenced message body as an
// ordinary CellSlice before starting TVM. Special bodies therefore reject the
// whole transaction even when the contract never reads its body argument.
func TestTVMCrossEmulatorTransactionReferencedSpecialBody(t *testing.T) {
	if _, err := os.Stat("vm/cross-emulate-test/lib/libemulator.dylib"); err != nil {
		t.Skipf("reference emulator library is unavailable: %v", err)
	}

	now := uint32(tonopsTestTime.Unix())
	data := cell.BeginCell().MustStoreUInt(0xAA, 8).EndCell()
	code := makeTransactionInternalSuccessCode(t, data)
	shard := buildTransactionTestShardAccount(t, tonopsTestAddr, code, data, walletSendTestBalance, now)

	body := transactionSpecialMessageBodies(t)["pruned"]
	msgCell := transactionMessageWithReferencedBody(t, body)
	if _, err := runReferenceOrdinaryTransaction(shard, msgCell, now, uint64(transactionTestLogicalTime), tonopsTestSeed); err == nil {
		t.Fatal("reference accepted a referenced pruned message body")
	} else if !strings.Contains(err.Error(), "bag of cells has a root with non-zero level") {
		t.Fatalf("reference error = %v, want non-zero-level root rejection", err)
	}
	if _, err := PrepareMessage(msgCell); err == nil {
		t.Fatal("Go accepted a referenced pruned message body")
	} else if !strings.Contains(err.Error(), "referenced message body is special") {
		t.Fatalf("Go error = %v, want referenced special-body rejection", err)
	}
}

// StateInitWithLibs validation walks HashmapE 256 SimpleLib as a strict plain
// dictionary. A fork payload accepted by the host's intentionally lenient
// HashmapAug-oriented LoadAll helper must still reject the inbound message.
func TestTVMCrossEmulatorTransactionMalformedStateInitLibraryFork(t *testing.T) {
	if _, err := os.Stat("vm/cross-emulate-test/lib/libemulator.dylib"); err != nil {
		t.Skipf("reference emulator library is unavailable: %v", err)
	}

	now := uint32(tonopsTestTime.Unix())
	data := cell.BeginCell().MustStoreUInt(0xAA, 8).EndCell()
	code := makeTransactionInternalSuccessCode(t, data)
	shard := buildTransactionTestShardAccount(t, tonopsTestAddr, code, data, walletSendTestBalance, now)

	for _, malformed := range []struct {
		name     string
		extraBit bool
		extraRef bool
	}{
		{name: "fork-payload-bit", extraBit: true},
		{name: "third-fork-ref", extraRef: true},
	} {
		for _, stateInitInRef := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/state-init-ref-%t", malformed.name, stateInitInRef), func(t *testing.T) {
				msgCell := transactionMessageWithStateInitLibrariesFork(t, stateInitInRef, malformed.extraBit, malformed.extraRef)
				if _, err := runReferenceOrdinaryTransaction(shard, msgCell, now, uint64(transactionTestLogicalTime), tonopsTestSeed); err == nil {
					t.Fatal("reference accepted malformed StateInit library dictionary")
				}
				if _, err := PrepareMessage(msgCell); err == nil {
					t.Fatal("Go accepted malformed StateInit library dictionary")
				}
			})
		}
	}

	t.Run("present-empty-root", func(t *testing.T) {
		stateInit := cell.BeginCell().
			MustStoreUInt(0, 4).
			MustStoreBoolBit(true).
			MustStoreRef(cell.BeginCell().EndCell()).
			EndCell()
		msgCell := transactionTestMessageWithReferencedStateInit(stateInit, false)

		if _, err := runReferenceOrdinaryTransaction(shard, msgCell, now, uint64(transactionTestLogicalTime), tonopsTestSeed); err == nil {
			t.Fatal("reference accepted a present empty StateInit library root")
		}
		if _, err := PrepareMessage(msgCell); err == nil {
			t.Fatal("Go accepted a present empty StateInit library root")
		}
	})
}

// A contract can put any cell into the action list by writing c5, a Merkle
// proof whose bits read as a message included. The reference never takes a
// special cell for a message root.
func TestTVMCrossEmulatorTransactionMerkleProofAsMessageRoot(t *testing.T) {
	if _, err := os.Stat("vm/cross-emulate-test/lib/libemulator.dylib"); err != nil {
		t.Skipf("reference emulator library is unavailable: %v", err)
	}

	now := uint32(tonopsTestTime.Unix())
	baseConfigRoot := mustReferenceTransactionConfigRoot(t)
	message := transactionMerkleProofReadingAsMessage(t)
	origData := cell.BeginCell().MustStoreUInt(0xAAAA, 16).EndCell()
	newData := cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()
	inbound := mustTransactionMsgCell(t, &tlb.InternalMessage{
		IHRDisabled: true,
		Bounce:      true,
		SrcAddr:     internalEmulationSrcAddr,
		DstAddr:     tonopsTestAddr,
		Amount:      tlb.FromNanoTONU(1_000_000_000),
		Body:        cell.BeginCell().MustStoreUInt(0xCAFE, 16).EndCell(),
	})

	for _, version := range []uint32{3, 7, 8, 9, 12, 13, 17, 18} {
		configRoot := referenceTransactionConfigRootWithGlobalVersion(t, baseConfigRoot, version)
		for _, mode := range []uint8{0, 2} {
			t.Run(fmt.Sprintf("global_v%d/mode_%d", version, mode), func(t *testing.T) {
				code := makeTransactionInternalActionsCode(t, transactionSendActionNode(mode, message), newData)
				shard := buildTransactionTestShardAccount(t, tonopsTestAddr, code, origData, walletSendTestBalance, now)

				goRes, err := testEmulateTransaction(NewTVM(), shard, inbound, testTxParams{
					Address:     tonopsTestAddr,
					Now:         now,
					BlockLT:     transactionTestLogicalTime,
					LogicalTime: transactionTestLogicalTime,
					RandSeed:    append([]byte(nil), tonopsTestSeed...),
					ConfigRoot:  configRoot,
				})
				if err != nil {
					t.Fatalf("go transaction emulation failed: %v", err)
				}
				refRes, err := runReferenceOrdinaryTransactionWithConfigRoot(shard, inbound, now, uint64(transactionTestLogicalTime), tonopsTestSeed, configRoot)
				if err != nil {
					t.Fatalf("reference transaction emulation failed: %v", err)
				}

				if !bytes.Equal(goRes.TransactionCell.Hash(), refRes.txCell.Hash()) {
					t.Fatalf("transaction mismatch:\ngo=%s\nreference=%s",
						transactionCrossTxSummary(t, goRes.TransactionCell), transactionCrossTxSummary(t, refRes.txCell))
				}
				if !bytes.Equal(goRes.NextAccount.ShardAccountCell().Hash(), refRes.shardCell.Hash()) {
					t.Fatalf("shard account mismatch:\ngo=%s\nreference=%s",
						transactionCrossShardAccountSummary(t, goRes.NextAccount.ShardAccountCell()), transactionCrossShardAccountSummary(t, refRes.shardCell))
				}
			})
		}
	}
}
