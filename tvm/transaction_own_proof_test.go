package tvm

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
	cellsliceop "github.com/xssnick/tonutils-go/tvm/op/cellslice"
	execop "github.com/xssnick/tonutils-go/tvm/op/exec"
	stackop "github.com/xssnick/tonutils-go/tvm/op/stack"
	vmcore "github.com/xssnick/tonutils-go/tvm/vm"
)

// requireReplayOnOwnProof runs one transaction while recording a usage proof
// and runs it again on that proof. Unlike the boundary tests, which cut chosen
// cells by hand, it catches every cell the emulator reads without a trace.
func requireReplayOnOwnProof(t *testing.T, account, inbound *cell.Cell, version uint32) *TransactionExecutionResult {
	t.Helper()

	builder := cell.NewMerkleProofBuilder(account)
	full, err := proofBoundaryEmulate(t, builder.Root(), inbound, version)
	if err != nil {
		t.Fatalf("full state: %v", err)
	}
	proof, err := builder.CreateProof()
	if err != nil {
		t.Fatalf("create proof: %v", err)
	}
	virtual, err := cell.UnwrapProofVirtualized(proof, account.Hash())
	if err != nil {
		t.Fatalf("unwrap proof: %v", err)
	}
	proven, err := proofBoundaryEmulate(t, virtual, inbound, version)
	if err != nil {
		t.Fatalf("replay on own proof: %v", err)
	}
	if !bytes.Equal(full.TransactionCell.Hash(), proven.TransactionCell.Hash()) {
		t.Fatalf("replay on own proof differs\nfull:  %s\nproof: %s",
			proofBoundaryActionPhase(t, full), proofBoundaryActionPhase(t, proven))
	}
	return full
}

func TestTransactionReplaysOnOwnProof(t *testing.T) {
	leaf := cell.BeginCell().MustStoreSlice(bytes.Repeat([]byte{7}, 100), 800).EndCell()
	message := func(stateInit *cell.Cell) *cell.Cell {
		return cell.BeginCell().
			MustStoreUInt(0b0100, 4). // int_msg_info, ihr_disabled
			MustStoreUInt(0b00, 2).   // src: addr_none
			MustStoreAddr(tonopsTestAddr).
			MustStoreCoins(5).
			MustStoreBoolBit(false).                   // no extra currencies
			MustStoreCoins(0).MustStoreCoins(0).       // extra_flags, fwd_fee
			MustStoreUInt(0, 64).MustStoreUInt(0, 32). // created_lt, created_at
			MustStoreUInt(0b11, 2).                    // StateInit in a reference
			MustStoreRef(stateInit).
			MustStoreBoolBit(false). // inline empty body
			EndCell()
	}

	validInit := cell.BeginCell().MustStoreUInt(0b00010, 5).MustStoreRef(leaf).EndCell()
	trailingInit := cell.BeginCell().MustStoreUInt(0, 5).MustStoreUInt(1, 7).MustStoreRef(leaf).EndCell()

	// The operand is loaded for its kind only, the contract never opens it.
	kindOnly := func(op *cell.Builder, extraDrops int) *cell.Cell {
		data := cell.BeginCell().MustStoreUInt(0xDA7A, 16).
			MustStoreRef(cell.BeginCell().MustStoreUInt(9, 64).MustStoreRef(leaf).EndCell()).EndCell()
		newData := cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()

		var ops []*cell.Builder
		for range 5 {
			ops = append(ops, stackop.DROP().Serialize())
		}
		ops = append(ops, execop.PUSHCTR(4).Serialize(), cellsliceop.CTOS().Serialize(), cellsliceop.PLDREFIDX(0).Serialize(), op)
		for range extraDrops {
			ops = append(ops, stackop.DROP().Serialize())
		}
		ops = append(ops, stackop.PUSHREF(newData).Serialize(), execop.POPCTR(4).Serialize())
		return proofBoundaryCountedAccount(t, codeFromBuilders(t, ops...), data)
	}

	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)
	for _, tc := range []struct {
		name    string
		account *cell.Cell
	}{
		{"valid StateInit", proofBoundarySendStoredAccount(t, 0, message(validInit))},
		{"malformed StateInit", proofBoundarySendStoredAccount(t, 0, message(trailingInit))},
		{"malformed StateInit, ignored", proofBoundarySendStoredAccount(t, 2, message(trailingInit))},
		{"XLOAD", kindOnly(cellsliceop.XLOAD().Serialize(), 1)},
		{"XLOADQ", kindOnly(cellsliceop.XLOADQ().Serialize(), 2)},
	} {
		for _, version := range []uint32{9, 13, 17, 18, uint32(vmcore.MaxSupportedGlobalVersion)} {
			t.Run(fmt.Sprintf("%s/v%d", tc.name, version), func(t *testing.T) {
				requireReplayOnOwnProof(t, tc.account, inbound, version)
			})
		}
	}
}
