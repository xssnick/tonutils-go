package tvm

import (
	"bytes"
	"fmt"
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	cellsliceop "github.com/xssnick/tonutils-go/tvm/op/cellslice"
	execop "github.com/xssnick/tonutils-go/tvm/op/exec"
	funcsop "github.com/xssnick/tonutils-go/tvm/op/funcs"
	stackop "github.com/xssnick/tonutils-go/tvm/op/stack"
	vmcore "github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

// The action phase reads cells the virtual machine never loaded: the nodes of
// the action list, the root of every out_msg, a referenced StateInit and a
// referenced body. The reference loads each of them through
// load_cell_slice_special (directly, or inside TL-B validate_ref), so a proof
// that leaves one out ends the emulation with VmVirtError. These tests pin
// both halves of that: the cells the reference loads abort, and the cells it
// stops short of do not.

var proofBoundaryActionVersions = []uint32{3, 9, 13, 17, 18, uint32(vmcore.MaxSupportedGlobalVersion)}

// proofBoundaryStoredMessage is an internal message a contract keeps in its
// data and sends as is: a referenced StateInit and a referenced body, neither
// of which the virtual machine has any reason to open.
type proofBoundaryStoredMessage struct {
	root      *cell.Cell
	stateInit *cell.Cell
	body      *cell.Cell
}

func proofBoundaryBuildStoredMessage(t testing.TB, extra *cell.Dictionary) proofBoundaryStoredMessage {
	t.Helper()

	init := &tlb.StateInit{
		Code: cell.BeginCell().MustStoreUInt(0xC0DE, 16).MustStoreRef(proofBoundaryLeaf(11)).EndCell(),
		Data: cell.BeginCell().MustStoreUInt(0xDA7A, 16).MustStoreRef(proofBoundaryLeaf(12)).EndCell(),
	}
	body := proofBoundaryHidden(21)
	root, err := transactionInternalMessageToCell(&tlb.InternalMessage{
		IHRDisabled:     true,
		SrcAddr:         address.NewAddressNone(),
		DstAddr:         tonopsTestAddr,
		Amount:          tlb.FromNanoTONU(1_000_000),
		ExtraCurrencies: extra,
		StateInit:       init,
		Body:            body,
	}, transactionOutboundLayout{stateInitInRef: true, bodyInRef: true})
	if err != nil {
		t.Fatalf("build stored message: %v", err)
	}
	layout, err := transactionOutboundMessageLayout(root)
	if err != nil {
		t.Fatalf("stored message layout: %v", err)
	}
	if !layout.stateInitInRef || !layout.bodyInRef {
		t.Fatalf("stored message layout = %+v, want both parts referenced", layout)
	}
	stateInit, err := tlb.ToCell(init)
	if err != nil {
		t.Fatalf("build StateInit: %v", err)
	}
	return proofBoundaryStoredMessage{root: root, stateInit: stateInit, body: body}
}

// proofBoundaryMalformedMessage is an out_msg whose info does not validate —
// an internal message cannot go to addr_none — in front of a referenced body.
// Scheme validation stops at the address and never loads the body.
func proofBoundaryMalformedMessage(body *cell.Cell) *cell.Cell {
	return cell.BeginCell().
		MustStoreUInt(0b0100, 4).              // int_msg_info, ihr_disabled
		MustStoreUInt(0b00, 2).                // src: addr_none
		MustStoreUInt(0b00, 2).                // dest: addr_none, not a MsgAddressInt
		MustStoreSlice(make([]byte, 32), 256). // whatever follows is never read
		MustStoreBoolBit(true).
		MustStoreRef(body).
		EndCell()
}

func proofBoundaryExtraCurrencies(t testing.TB, entries int) *cell.Dictionary {
	t.Helper()

	dict := cell.NewDict(32)
	for i := 0; i < entries; i++ {
		key := cell.BeginCell().MustStoreUInt(uint64(i)*2654435761%(1<<32), 32).EndCell()
		value := cell.BeginCell().MustStoreVarUInt(uint64(i)+1, 32).EndCell()
		if err := dict.Set(key, value); err != nil {
			t.Fatalf("set extra currency: %v", err)
		}
	}
	return dict
}

// proofBoundarySendStoredCode sends the first reference of the contract data
// with the given mode and replaces the data, without ever opening the message.
func proofBoundarySendStoredCode(t *testing.T, mode uint8, newData *cell.Cell) *cell.Cell {
	t.Helper()

	return codeFromBuilders(t,
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		execop.PUSHCTR(4).Serialize(),
		cellsliceop.CTOS().Serialize(),
		cellsliceop.PLDREFIDX(0).Serialize(),
		stackop.PUSHINT(new(big.Int).SetUint64(uint64(mode))).Serialize(),
		funcsop.SENDRAWMSG().Serialize(),
		stackop.PUSHREF(newData).Serialize(),
		execop.POPCTR(4).Serialize(),
	)
}

// proofBoundarySendStoredAccount is an account that sends the message kept in
// its data. Its storage_used is counted, so that a transaction which leaves
// the data in place recounts nothing: with the fixture default of zero every
// transaction walks the whole state, and that walk — not the action phase —
// would be what meets a pruned cell of the message.
func proofBoundarySendStoredAccount(t *testing.T, mode uint8, message *cell.Cell) *cell.Cell {
	t.Helper()

	data := cell.BeginCell().MustStoreUInt(0xDA7A, 16).MustStoreRef(message).EndCell()
	newData := cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()
	return proofBoundaryCountedAccount(t, proofBoundarySendStoredCode(t, mode, newData), data)
}

// proofBoundarySendStoredLargeAccount is the same account for a message too
// large for a state without a storage dictionary. Its storage_used is zero;
// see proofBoundarySettle.
func proofBoundarySendStoredLargeAccount(t *testing.T, mode uint8, message *cell.Cell) *cell.Cell {
	t.Helper()

	data := cell.BeginCell().MustStoreUInt(0xDA7A, 16).MustStoreRef(message).EndCell()
	newData := cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()
	return buildTransactionTestShardAccount(t, tonopsTestAddr, proofBoundarySendStoredCode(t, mode, newData), data,
		walletSendTestBalance, uint32(tonopsTestTime.Unix())).Account
}

// proofBoundarySettle returns the account as a transaction that fails its
// action phase leaves it: the same code and data, a storage_used that matches
// them and, for a large state, the hash of its storage dictionary. An account
// in that state recounts only when its storage references change.
func proofBoundarySettle(t *testing.T, account, inbound *cell.Cell, version uint32) *cell.Cell {
	t.Helper()

	first, err := proofBoundaryEmulate(t, account, inbound, version)
	if err != nil {
		t.Fatalf("v%d settle: %v", version, err)
	}
	settled := first.NextAccount.ShardAccount().Account

	before, err := PrepareAccount(&tlb.ShardAccount{Account: account, LastTransHash: make([]byte, 32)}, tonopsTestAddr)
	if err != nil {
		t.Fatalf("v%d settle: %v", version, err)
	}
	if got, want := first.NextAccount.State().StateInit, before.State().StateInit; got == nil || want == nil || got.Data.HashKey() != want.Data.HashKey() {
		t.Fatalf("v%d settle: the transaction replaced the data, so its action phase did not fail: %s", version, proofBoundaryActionPhase(t, first))
	}
	if first.NextAccount.State().StorageInfo.StorageUsed.CellsUsed.Sign() == 0 {
		t.Fatalf("v%d settle: storage_used is still zero", version)
	}
	return settled
}

// proofBoundaryCountedAccount builds a fixture account whose storage_used is
// that of its state, for a transaction whose action phase succeeds on the full
// state and so cannot be settled by running it first. The state has to be one
// that keeps no storage dictionary.
func proofBoundaryCountedAccount(t *testing.T, code, data *cell.Cell) *cell.Cell {
	t.Helper()

	fresh := buildTransactionTestShardAccount(t, tonopsTestAddr, code, data, walletSendTestBalance, uint32(tonopsTestTime.Unix()))
	prepared, err := PrepareAccount(fresh, tonopsTestAddr)
	if err != nil {
		t.Fatalf("prepare account: %v", err)
	}
	runtime, _, err := prepared.runtimeForExecution(false)
	if err != nil {
		t.Fatalf("account runtime: %v", err)
	}
	storage, err := transactionOldAccountStorageForStat(runtime, true)
	if err != nil {
		t.Fatalf("account storage: %v", err)
	}
	usage, _, err := transactionComputeAccountStorageStat(storage, 0)
	if err != nil {
		t.Fatalf("count account storage: %v", err)
	}
	if usage.cells == 0 || usage.cells > 25 {
		t.Fatalf("fixture state has %d cells, want a state that keeps no storage dictionary", usage.cells)
	}
	return buildTransactionTestShardAccountWithStorageInfo(t, tonopsTestAddr, code, data, walletSendTestBalance, tlb.StorageInfo{
		StorageUsed: tlb.StorageUsed{
			CellsUsed: new(big.Int).SetUint64(usage.cells),
			BitsUsed:  new(big.Int).SetUint64(usage.bits),
		},
		StorageExtra: tlb.StorageExtraNone{},
		LastPaid:     uint32(tonopsTestTime.Unix()),
	}).Account
}

func proofBoundaryActionPhase(t *testing.T, res *TransactionExecutionResult) string {
	t.Helper()

	tx, err := res.ParseTransaction()
	if err != nil {
		t.Fatalf("parse transaction: %v", err)
	}
	description, ok := tx.Description.(tlb.TransactionDescriptionOrdinary)
	if !ok || description.ActionPhase == nil {
		t.Fatalf("transaction has no action phase: %T", tx.Description)
	}
	phase := description.ActionPhase
	return fmt.Sprintf("success=%v valid=%v code=%d total=%d skipped=%d msgs=%d",
		phase.Success, phase.Valid, phase.ResultCode, phase.TotalActions, phase.SkippedActions, phase.MessagesCreated)
}

// requireSameOnProof runs one transaction on the full account and on the
// account seen through a proof without hidden, and requires the two to be the
// same transaction: the reference never loads hidden here, so an honest proof
// leaves it out and a validator has to agree with the collator anyway.
func proofBoundaryRequireSameOnProof(t *testing.T, label string, account, inbound *cell.Cell, version uint32, hidden ...*cell.Cell) *TransactionExecutionResult {
	t.Helper()

	full, err := proofBoundaryEmulate(t, account, inbound, version)
	if err != nil {
		t.Fatalf("%s: full state: %v", label, err)
	}
	proven, err := proofBoundaryEmulate(t, proofBoundaryVirtualize(t, account, hidden...), inbound, version)
	if err != nil {
		t.Fatalf("%s: the reference does not load the pruned cell, but the emulation failed: %v", label, err)
	}
	if !bytes.Equal(full.TransactionCell.Hash(), proven.TransactionCell.Hash()) {
		t.Fatalf("%s: transaction on the proof differs from the full state\nfull:  %s\nproof: %s",
			label, proofBoundaryActionPhase(t, full), proofBoundaryActionPhase(t, proven))
	}
	return full
}

func proofBoundaryRequireAbortOnProof(t *testing.T, label string, account, inbound *cell.Cell, version uint32, hidden ...*cell.Cell) *TransactionExecutionResult {
	t.Helper()

	full, err := proofBoundaryEmulate(t, account, inbound, version)
	if err != nil {
		t.Fatalf("%s: full state: %v", label, err)
	}
	res, err := proofBoundaryEmulate(t, proofBoundaryVirtualize(t, account, hidden...), inbound, version)
	if res != nil {
		t.Fatalf("%s: a transaction came out of a proof that lacks a cell the action phase loads: %s",
			label, proofBoundaryActionPhase(t, res))
	}
	assertProofBoundaryError(t, err)
	return full
}

// A message sent with mode 2 is skipped when it cannot be sent. A proof that
// prunes the message root, its StateInit or its body used to read as exactly
// such a message: the replay completed with the send dropped, a transaction a
// collator could have claimed. The reference raises VmVirtError at each of
// the three, for every mode and version.
func TestEmulateTransactionStoredMessageProofBoundaryIsFatal(t *testing.T) {
	message := proofBoundaryBuildStoredMessage(t, nil)
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)

	cuts := []struct {
		name   string
		hidden *cell.Cell
	}{
		{"message root", message.root},
		{"referenced StateInit", message.stateInit},
		{"referenced body", message.body},
	}
	for _, mode := range []uint8{0, 2} {
		account := proofBoundarySendStoredAccount(t, mode, message.root)
		for _, version := range proofBoundaryActionVersions {
			for _, cut := range cuts {
				label := fmt.Sprintf("v%d mode %d, %s pruned", version, mode, cut.name)
				full := proofBoundaryRequireAbortOnProof(t, label, account, inbound, version, cut.hidden)
				if full.ExitCode != 0 || len(full.OutMessages) != 1 {
					t.Fatalf("%s: full state sent %d messages, exit %d: %s", label, len(full.OutMessages), full.ExitCode, proofBoundaryActionPhase(t, full))
				}
			}
		}
	}
}

// Since version 18 an action with an invalid mode is rejected before its
// message is looked at, so the message is never loaded and may be absent from
// the proof. Below 18 the whole list is scheme-validated up front, whatever
// the modes are, and the same proof is incomplete.
func TestEmulateTransactionInvalidModeLoadsMessageOnlyBelowVersion18(t *testing.T) {
	message := proofBoundaryBuildStoredMessage(t, nil)
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)

	// bit 2 is not a send mode; with bit 1 the invalid action is skipped
	for _, mode := range []uint8{4, 6} {
		account := proofBoundarySendStoredAccount(t, mode, message.root)
		for _, version := range []uint32{13, 17, 18, uint32(vmcore.MaxSupportedGlobalVersion)} {
			label := fmt.Sprintf("v%d mode %d, message root pruned", version, mode)
			if version < 18 {
				proofBoundaryRequireAbortOnProof(t, label, account, inbound, version, message.root)
				continue
			}
			full := proofBoundaryRequireSameOnProof(t, label, account, inbound, version, message.root)
			if len(full.OutMessages) != 0 {
				t.Fatalf("%s: an action with an invalid mode sent a message", label)
			}
		}
	}
}

// Scheme validation stops at the first field that does not validate. A
// referenced body behind an invalid message info is never loaded, at any
// version, so pruning it must change nothing.
func TestEmulateTransactionMalformedMessageDoesNotLoadItsBody(t *testing.T) {
	body := proofBoundaryHidden(31)
	message := proofBoundaryMalformedMessage(body)
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)

	for _, mode := range []uint8{0, 2} {
		account := proofBoundarySendStoredAccount(t, mode, message)
		for _, version := range proofBoundaryActionVersions {
			label := fmt.Sprintf("v%d mode %d, body behind an invalid info pruned", version, mode)
			full := proofBoundaryRequireSameOnProof(t, label, account, inbound, version, body)
			if len(full.OutMessages) != 0 {
				t.Fatalf("%s: a malformed message was sent", label)
			}

			// the message root is loaded before anything in it is judged
			proofBoundaryRequireAbortOnProof(t, fmt.Sprintf("v%d mode %d, malformed message root pruned", version, mode),
				account, inbound, version, message)
		}
	}
}

// Below version 18 the extra-currency dictionary of a message is validated,
// node by node and under the 1024-cell budget of the action, before the
// StateInit and the body are loaded. A dictionary that exhausts the budget
// ends the validation there: the body is never loaded. Since version 18 the
// dictionary is opaque to that validation and the body is always loaded.
func TestEmulateTransactionExtraCurrencyBudgetDecidesWhatIsLoaded(t *testing.T) {
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)

	// A dictionary of n entries has 2n-1 nodes, and the budget left for a
	// message is 1022. 600 entries exhaust it inside the dictionary; 511 leave
	// one cell, which goes to the StateInit, and none for the body; 510 leave
	// enough for both.
	oversized := proofBoundaryBuildStoredMessage(t, proofBoundaryExtraCurrencies(t, 600))
	exact := proofBoundaryBuildStoredMessage(t, proofBoundaryExtraCurrencies(t, 511))
	fitting := proofBoundaryBuildStoredMessage(t, proofBoundaryExtraCurrencies(t, 510))
	small := proofBoundaryBuildStoredMessage(t, proofBoundaryExtraCurrencies(t, 3))

	for _, mode := range []uint8{0, 2} {
		for _, version := range []uint32{13, 17, 18, uint32(vmcore.MaxSupportedGlobalVersion)} {
			account := proofBoundarySendStoredLargeAccount(t, mode, oversized.root)
			label := fmt.Sprintf("v%d mode %d, oversized extra currencies", version, mode)
			if version < 18 {
				if mode&2 == 0 {
					account = proofBoundarySettle(t, account, inbound, version)
				}
				full := proofBoundaryRequireSameOnProof(t, label+", body pruned", account, inbound, version, oversized.body)
				if len(full.OutMessages) != 0 {
					t.Fatalf("%s: a message over the validation budget was sent", label)
				}
				proofBoundaryRequireSameOnProof(t, label+", StateInit pruned", account, inbound, version, oversized.stateInit)
			} else {
				proofBoundaryRequireAbortOnProof(t, label+", body pruned", account, inbound, version, oversized.body)
				proofBoundaryRequireAbortOnProof(t, label+", StateInit pruned", account, inbound, version, oversized.stateInit)
			}

			account = proofBoundarySendStoredLargeAccount(t, mode, exact.root)
			label = fmt.Sprintf("v%d mode %d, extra currencies that leave one cell", version, mode)
			if version < 18 {
				if mode&2 == 0 {
					account = proofBoundarySettle(t, account, inbound, version)
				}
				proofBoundaryRequireSameOnProof(t, label+", body pruned", account, inbound, version, exact.body)
			} else {
				proofBoundaryRequireAbortOnProof(t, label+", body pruned", account, inbound, version, exact.body)
			}
			proofBoundaryRequireAbortOnProof(t, label+", StateInit pruned", account, inbound, version, exact.stateInit)

			// within the budget the walk goes on to the StateInit and the body
			for _, message := range []proofBoundaryStoredMessage{fitting, small} {
				account = proofBoundarySendStoredLargeAccount(t, mode, message.root)
				label = fmt.Sprintf("v%d mode %d, extra currencies within the budget", version, mode)
				proofBoundaryRequireAbortOnProof(t, label+", body pruned", account, inbound, version, message.body)
				proofBoundaryRequireAbortOnProof(t, label+", StateInit pruned", account, inbound, version, message.stateInit)
			}
		}
	}
}

// Below version 18 the nodes of the extra-currency dictionary are loaded by
// the same scheme validation, each a boundary the reference fails on.
func TestTransactionOutListMessageBoundaryInExtraCurrencies(t *testing.T) {
	dict := proofBoundaryExtraCurrencies(t, 40)
	message := proofBoundaryBuildStoredMessage(t, dict)

	// a fork of the dictionary: a node with children, so the proof prunes it
	root := dict.AsCell()
	inner := root.MustPeekRef(0)
	if inner.RefsNum() == 0 {
		t.Fatal("fixture degenerated: the first child of the dictionary root is a leaf")
	}

	if err := transactionOutListMessageBoundary(message.root); err != nil {
		t.Fatalf("complete message: %v", err)
	}
	assertProofBoundaryError(t, transactionOutListMessageBoundary(proofBoundaryVirtualize(t, message.root, root)))
	assertProofBoundaryError(t, transactionOutListMessageBoundary(proofBoundaryVirtualize(t, message.root, inner)))

	// The walk reports boundaries and nothing else: what is wrong with a
	// message is for the structure checks to say.
	if err := transactionOutListMessageBoundary(proofBoundaryMalformedMessage(proofBoundaryHidden(41))); err != nil {
		t.Fatalf("malformed message: %v", err)
	}
	if err := transactionOutListMessageBoundary(nil); err != nil {
		t.Fatalf("missing message: %v", err)
	}
}

// The action list itself can be a cell of the predecessor state. Every node
// the list walk visits is loaded, so a pruned node ends the emulation; it used
// to read as "action list invalid" (code 32), a transaction with no actions.
func TestEmulateTransactionActionListProofBoundaryIsFatal(t *testing.T) {
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)
	first := tlb.ActionSendMsg{Mode: 0, Msg: buildTransactionOutboundInternalCell(t, 1_000_000)}
	second := tlb.ActionSendMsg{Mode: 0, Msg: buildTransactionOutboundInternalCell(t, 2_000_000)}
	list := buildTransactionActionList(t, first, second)
	tail := list.MustPeekRef(0)

	// c5 is set to a reference of the data without being opened
	newData := cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()
	code := codeFromBuilders(t,
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		execop.PUSHCTR(4).Serialize(),
		cellsliceop.CTOS().Serialize(),
		cellsliceop.PLDREFIDX(0).Serialize(),
		execop.POPCTR(5).Serialize(),
		stackop.PUSHREF(newData).Serialize(),
		execop.POPCTR(4).Serialize(),
	)
	data := cell.BeginCell().MustStoreUInt(0xDA7A, 16).MustStoreRef(list).EndCell()
	// With storage_used counted, a list that reads as invalid leaves the data
	// in place and nothing recounts the state: only the list walk is left to
	// notice the pruned node.
	account := proofBoundaryCountedAccount(t, code, data)

	for _, version := range proofBoundaryActionVersions {
		for _, cut := range []struct {
			name   string
			hidden *cell.Cell
		}{{"head", list}, {"second node", tail}} {
			label := fmt.Sprintf("v%d, action list %s pruned", version, cut.name)
			full := proofBoundaryRequireAbortOnProof(t, label, account, inbound, version, cut.hidden)
			if full.ExitCode != 0 || len(full.OutMessages) != 2 {
				t.Fatalf("%s: full state sent %d messages, exit %d", label, len(full.OutMessages), full.ExitCode)
			}
		}
	}
}

func TestTransactionLoadActionsProofBoundary(t *testing.T) {
	message := proofBoundaryBuildStoredMessage(t, nil)
	list := buildTransactionActionList(t,
		tlb.ActionSendMsg{Mode: 2, Msg: buildTransactionOutboundInternalCell(t, 1_000_000)},
		tlb.ActionSendMsg{Mode: 2, Msg: message.root},
	)
	holder := cell.BeginCell().MustStoreRef(list).EndCell()

	for _, version := range proofBoundaryActionVersions {
		loaded, err := transactionLoadActions(list, version, false)
		if err != nil || loaded.resultCode != 0 || len(loaded.actions) != 2 || loaded.skippedActions != 0 {
			t.Fatalf("v%d complete list: %+v, %v", version, loaded, err)
		}

		// a node of the list
		virtual := proofBoundaryVirtualize(t, holder, list.MustPeekRef(0)).MustPeekRef(0)
		loaded, err = transactionLoadActions(virtual, version, false)
		if loaded != nil {
			t.Fatalf("v%d: a list with a pruned node was loaded: %+v", version, loaded)
		}
		assertProofBoundaryError(t, err)

		// The cells of a message: below version 18 the list is validated as it
		// is loaded; since then each message is validated when its action runs,
		// and loading the list touches none of them.
		for _, hidden := range []*cell.Cell{message.root, message.stateInit, message.body} {
			virtual = proofBoundaryVirtualize(t, holder, hidden).MustPeekRef(0)
			loaded, err = transactionLoadActions(virtual, version, false)
			if version >= 18 {
				if err != nil || loaded.resultCode != 0 || len(loaded.actions) != 2 {
					t.Fatalf("v%d: loading the list read a message: %+v, %v", version, loaded, err)
				}
				continue
			}
			if loaded != nil {
				t.Fatalf("v%d: a list with a pruned message cell was loaded: %+v", version, loaded)
			}
			assertProofBoundaryError(t, err)
		}
	}
}

// A pruned branch that is not a proof boundary is a special cell like any
// other, and keeps the verdict the scheme gives a special cell.
func TestTransactionActionPhaseReadsEmbeddedPrunedBranchAsContent(t *testing.T) {
	// the body of a Merkle proof as stored: its pruned branch is a real cell
	// of level 1, not a view
	hidden := proofBoundaryHidden(51)
	carrier := cell.BeginCell().MustStoreUInt(7, 8).MustStoreRef(hidden).EndCell()
	builder := cell.NewMerkleProofBuilder(carrier)
	if _, err := builder.Root().BeginParse(); err != nil {
		t.Fatal(err)
	}
	proof, err := builder.CreateProof()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := cell.UnwrapProof(proof, carrier.Hash())
	if err != nil {
		t.Fatal(err)
	}
	pruned := raw.MustPeekRef(0)
	if pruned.GetType() != cell.PrunedCellType || transactionProofBoundary(pruned) {
		t.Fatalf("fixture degenerated: type %v, boundary %v", pruned.GetType(), transactionProofBoundary(pruned))
	}

	// as a node of the action list: the list is invalid
	loaded, err := transactionLoadActions(pruned, uint32(vmcore.MaxSupportedGlobalVersion), false)
	if err != nil || loaded.resultCode != 32 {
		t.Fatalf("embedded pruned branch as the action list: %+v, %v", loaded, err)
	}

	// as a message root and as a referenced body: the message is invalid
	if _, err = transactionValidateRelaxedActionMessageCurrencies(pruned, false, nil); err == nil {
		t.Fatal("embedded pruned branch validated as a message")
	} else if _, virt := vmerr.AsVirtualization(err); virt {
		t.Fatalf("embedded pruned branch as a message root: %v", err)
	}
	withBody, err := transactionInternalMessageToCell(&tlb.InternalMessage{
		IHRDisabled: true,
		SrcAddr:     address.NewAddressNone(),
		DstAddr:     tonopsTestAddr,
		Amount:      tlb.FromNanoTONU(1),
		Body:        pruned,
	}, transactionOutboundLayout{bodyInRef: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = transactionValidateRelaxedActionMessageCurrencies(withBody, false, nil); err == nil {
		t.Fatal("embedded pruned branch validated as a referenced body")
	} else if _, virt := vmerr.AsVirtualization(err); virt {
		t.Fatalf("embedded pruned branch as a referenced body: %v", err)
	}
	if err = transactionOutListMessageBoundary(withBody); err != nil {
		t.Fatalf("embedded pruned branch as a referenced body, list validation: %v", err)
	}
}

// The storage stat of an account is recomputed by loading every cell of the
// new state the stat dictionary does not already know. A pruned cell among
// them used to be counted as a 288-bit leaf.
func TestTransactionAccountStorageStatProofBoundary(t *testing.T) {
	hidden := proofBoundaryHidden(61)
	data := cell.BeginCell().
		MustStoreUInt(0xDA7A, 16).
		MustStoreRef(proofBoundaryLeaf(61)).
		MustStoreRef(cell.BeginCell().MustStoreUInt(9, 8).MustStoreRef(hidden).EndCell()).
		EndCell()
	code := cell.BeginCell().MustStoreUInt(0xC0DE, 16).EndCell()
	storage := cell.BeginCell().MustStoreRef(code).MustStoreRef(data).EndCell()
	virtual := proofBoundaryVirtualize(t, storage, hidden)

	// the walk of a small account, which keeps no dictionary
	usage, exceeded, err := transactionCountAccountStorageUsage(storage, 26)
	if err != nil || exceeded || usage.cells != 7 {
		t.Fatalf("complete storage: %+v exceeded=%v err=%v", usage, exceeded, err)
	}
	_, _, err = transactionCountAccountStorageUsage(virtual, 26)
	assertProofBoundaryError(t, err)

	// the walk that builds the dictionary
	full, dict, err := transactionComputeAccountStorageStat(storage, 0)
	if err != nil || full != usage {
		t.Fatalf("complete storage stat: %+v, %v", full, err)
	}
	_, _, err = transactionComputeAccountStorageStat(virtual, 0)
	assertProofBoundaryError(t, err)

	// A cell whose last reference goes away is loaded as well, to release its
	// children.
	stat, err := transactionInitAccountStorageStat(dict, virtual, tlb.StorageUsed{
		CellsUsed: new(big.Int).SetUint64(full.cells),
		BitsUsed:  new(big.Int).SetUint64(full.bits),
	}, dict.Hash(), true)
	if err != nil || stat == nil {
		t.Fatalf("init storage stat: %v", err)
	}
	emptied := cell.BeginCell().MustStoreRef(code).MustStoreRef(cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()).EndCell()
	_, _, err = stat.replaceStorage(emptied)
	assertProofBoundaryError(t, err)

	// A cell the dictionary already knows is not loaded: the same update over
	// a proof that prunes only what stays is the update of the full state.
	stat, err = transactionInitAccountStorageStat(dict, virtual, tlb.StorageUsed{
		CellsUsed: new(big.Int).SetUint64(full.cells),
		BitsUsed:  new(big.Int).SetUint64(full.bits),
	}, dict.Hash(), true)
	if err != nil || stat == nil {
		t.Fatalf("init storage stat: %v", err)
	}
	virtualData := virtual.MustPeekRef(1)
	recoded := cell.BeginCell().MustStoreRef(cell.BeginCell().MustStoreUInt(0xC0DF, 16).EndCell()).MustStoreRef(virtualData).EndCell()
	kept, _, err := stat.replaceStorage(recoded)
	if err != nil {
		t.Fatalf("update that keeps the pruned subtree: %v", err)
	}
	if kept != full {
		t.Fatalf("update that keeps the pruned subtree = %+v, want %+v", kept, full)
	}
}

// End to end: a transaction that keeps its data but has no storage stat to go
// by recomputes it from the whole state, pruned cell included; one whose
// storage references did not change recomputes nothing and loads nothing.
func TestEmulateTransactionStorageStatProofBoundary(t *testing.T) {
	hidden := proofBoundaryHidden(71)
	data := cell.BeginCell().
		MustStoreUInt(0xDA7A, 16).
		MustStoreRef(cell.BeginCell().MustStoreUInt(9, 8).MustStoreRef(hidden).EndCell()).
		EndCell()
	// the contract takes the message and touches nothing
	code := codeFromBuilders(t,
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
	)
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)

	for _, version := range []uint32{9, 13, 17, 18, uint32(vmcore.MaxSupportedGlobalVersion)} {
		// storage_used of this account is zero, which forces the recount
		fresh := buildTransactionTestShardAccount(t, tonopsTestAddr, code, data, walletSendTestBalance, uint32(tonopsTestTime.Unix())).Account
		full := proofBoundaryRequireAbortOnProof(t, fmt.Sprintf("v%d, storage recount over pruned data", version), fresh, inbound, version, hidden)
		if full.ExitCode != 0 {
			t.Fatalf("v%d: full state exit %d", version, full.ExitCode)
		}

		// the account that transaction leaves behind has its storage counted
		settled := full.NextAccount.ShardAccount().Account
		proofBoundaryRequireSameOnProof(t, fmt.Sprintf("v%d, unchanged storage over pruned data", version), settled, inbound, version, hidden)
	}
}

// proofBoundaryDictNodes lists the nodes of a dictionary in the order scheme
// validation and a dictionary filter load them: a node, then its left subtree,
// then its right one. The dictionaries of these tests keep at most one
// reference in a leaf, so a node with two is a fork.
func proofBoundaryDictNodes(root *cell.Cell) []*cell.Cell {
	nodes := []*cell.Cell{root}
	if root.RefsNum() == 2 {
		nodes = append(nodes, proofBoundaryDictNodes(root.MustPeekRef(0))...)
		nodes = append(nodes, proofBoundaryDictNodes(root.MustPeekRef(1))...)
	}
	return nodes
}

// proofBoundaryDictForks returns the forks of a dictionary below its root.
func proofBoundaryDictForks(root *cell.Cell) []*cell.Cell {
	var forks []*cell.Cell
	for _, node := range proofBoundaryDictNodes(root)[1:] {
		if node.RefsNum() == 2 {
			forks = append(forks, node)
		}
	}
	return forks
}

// proofBoundaryLibraries builds a StateInit library dictionary of n entries,
// each keyed by the hash of its library. Every node has a reference, so a
// proof can prune any of them.
func proofBoundaryLibraries(t testing.TB, n int) *cell.Dictionary {
	t.Helper()

	dict := cell.NewDict(256)
	for i := 0; i < n; i++ {
		lib := cell.BeginCell().MustStoreUInt(0x11B, 12).MustStoreUInt(uint64(i), 32).EndCell()
		value := cell.BeginCell().MustStoreBoolBit(i%2 == 0).MustStoreRef(lib).EndCell()
		if err := dict.Set(cell.BeginCell().MustStoreSlice(lib.Hash(), 256).EndCell(), value); err != nil {
			t.Fatalf("set library: %v", err)
		}
	}
	return dict
}

// proofBoundaryLibraryMessage is an internal message whose StateInit carries
// the library dictionary, inline or in a reference.
func proofBoundaryLibraryMessage(t testing.TB, libs *cell.Dictionary, stateInitInRef bool) *cell.Cell {
	t.Helper()

	root, err := transactionInternalMessageToCell(&tlb.InternalMessage{
		IHRDisabled: true,
		SrcAddr:     address.NewAddressNone(),
		DstAddr:     tonopsTestAddr,
		Amount:      tlb.FromNanoTONU(1_000_000),
		StateInit: &tlb.StateInit{
			Code: cell.BeginCell().MustStoreUInt(0xC0DE, 16).EndCell(),
			Data: cell.BeginCell().MustStoreUInt(0xDA7A, 16).EndCell(),
			Lib:  libs,
		},
		Body: cell.BeginCell().MustStoreUInt(7, 8).EndCell(),
	}, transactionOutboundLayout{stateInitInRef: stateInitInRef})
	if err != nil {
		t.Fatalf("build message with libraries: %v", err)
	}
	layout, err := transactionOutboundMessageLayout(root)
	if err != nil {
		t.Fatalf("message layout: %v", err)
	}
	if layout.stateInitInRef != stateInitInRef {
		t.Fatalf("message layout = %+v, want StateInit in a reference: %v", layout, stateInitInRef)
	}
	return root
}

// proofBoundaryCountedAccountWith is proofBoundaryCountedAccount for an account
// that also holds extra currencies or libraries.
func proofBoundaryCountedAccountWith(t *testing.T, code, data *cell.Cell, extra, libs *cell.Dictionary) *cell.Cell {
	t.Helper()

	build := func(used tlb.StorageUsed) *cell.Cell {
		storageInfo, err := tlb.ToCell(&tlb.StorageInfo{
			StorageUsed:  used,
			StorageExtra: tlb.StorageExtraNone{},
			LastPaid:     uint32(tonopsTestTime.Unix()),
		})
		if err != nil {
			t.Fatalf("build storage info: %v", err)
		}
		stateInit, err := tlb.ToCell(&tlb.StateInit{Code: code, Data: data, Lib: libs})
		if err != nil {
			t.Fatalf("build account state: %v", err)
		}
		return cell.BeginCell().
			MustStoreBoolBit(true).
			MustStoreAddr(tonopsTestAddr).
			MustStoreBuilder(storageInfo.ToBuilder()).
			MustStoreUInt(0, 64).
			MustStoreBigCoins(new(big.Int).SetUint64(walletSendTestBalance)).
			MustStoreDict(extra).
			MustStoreBoolBit(true).
			MustStoreBuilder(stateInit.ToBuilder()).
			EndCell()
	}

	fresh := build(tlb.StorageUsed{CellsUsed: big.NewInt(0), BitsUsed: big.NewInt(0)})
	prepared, err := PrepareAccount(&tlb.ShardAccount{Account: fresh, LastTransHash: make([]byte, 32)}, tonopsTestAddr)
	if err != nil {
		t.Fatalf("prepare account: %v", err)
	}
	runtime, _, err := prepared.runtimeForExecution(false)
	if err != nil {
		t.Fatalf("account runtime: %v", err)
	}
	storage, err := transactionOldAccountStorageForStat(runtime, true)
	if err != nil {
		t.Fatalf("account storage: %v", err)
	}
	usage, _, err := transactionComputeAccountStorageStat(storage, 0)
	if err != nil {
		t.Fatalf("count account storage: %v", err)
	}
	if usage.cells == 0 || usage.cells > 25 {
		t.Fatalf("fixture state has %d cells, want a state that keeps no storage dictionary", usage.cells)
	}
	return build(tlb.StorageUsed{
		CellsUsed: new(big.Int).SetUint64(usage.cells),
		BitsUsed:  new(big.Int).SetUint64(usage.bits),
	})
}

// Below version 18 the libraries of an out_msg StateInit are validated as a
// typed dictionary when the message is sent, every node loaded on the way. A
// proof that prunes one used to read as invalid libraries: result code 34, or
// with mode 2 a send that is silently dropped, where the full state sends the
// message. Since version 18 a message with libraries is rejected on the
// presence bit alone, and the dictionary may be absent from the proof.
func TestEmulateTransactionStoredMessageLibraryDictionaryProofBoundary(t *testing.T) {
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)
	libs := proofBoundaryLibraries(t, 4)

	cuts := map[string]*cell.Cell{"dictionary root": libs.AsCell()}
	for i, fork := range proofBoundaryDictForks(libs.AsCell()) {
		cuts[fmt.Sprintf("inner fork %d", i)] = fork
	}
	if len(cuts) < 2 {
		t.Fatal("fixture degenerated: the library dictionary has no inner fork")
	}

	for _, stateInitInRef := range []bool{false, true} {
		message := proofBoundaryLibraryMessage(t, libs, stateInitInRef)
		for _, mode := range []uint8{0, 2} {
			account := proofBoundarySendStoredAccount(t, mode, message)
			for _, version := range []uint32{4, 9, 13, 17, 18, uint32(vmcore.MaxSupportedGlobalVersion)} {
				for name, hidden := range cuts {
					label := fmt.Sprintf("v%d mode %d, StateInit in ref %v, library %s pruned", version, mode, stateInitInRef, name)
					if version >= 18 {
						full := proofBoundaryRequireSameOnProof(t, label, account, inbound, version, hidden)
						if len(full.OutMessages) != 0 {
							t.Fatalf("%s: a message with libraries was sent", label)
						}
						continue
					}
					full := proofBoundaryRequireAbortOnProof(t, label, account, inbound, version, hidden)
					if full.ExitCode != 0 || len(full.OutMessages) != 1 {
						t.Fatalf("%s: full state sent %d messages, exit %d: %s", label, len(full.OutMessages), full.ExitCode, proofBoundaryActionPhase(t, full))
					}
				}
			}
		}
	}
}

// The library walk has 1024 cells, one of which goes to the root of a
// referenced StateInit. It does not load a node once they are spent, so the
// first node past the budget may be absent from an honest proof, and the last
// one within it may not.
func TestTransactionMessageLibraryWalkBudgetDecidesWhatIsLoaded(t *testing.T) {
	libs := proofBoundaryLibraries(t, 520)
	nodes := proofBoundaryDictNodes(libs.AsCell())
	if len(nodes) != 2*520-1 {
		t.Fatalf("library dictionary has %d nodes, want %d", len(nodes), 2*520-1)
	}

	for _, stateInitInRef := range []bool{false, true} {
		budget := 1024
		if stateInitInRef {
			budget = 1023
		}
		message := proofBoundaryLibraryMessage(t, libs, stateInitInRef)

		validate := func(root *cell.Cell) error {
			var parsed tlb.Message
			if err := transactionParseCell(&parsed, root); err != nil {
				t.Fatalf("parse message: %v", err)
			}
			return transactionValidateMessageStateInitLibs(&parsed, stateInitInRef)
		}

		err := validate(message)
		if err == nil {
			t.Fatalf("StateInit in ref %v: a dictionary of %d nodes passed a budget of %d", stateInitInRef, len(nodes), budget)
		}
		if _, virt := vmerr.AsVirtualization(err); virt {
			t.Fatalf("StateInit in ref %v: full dictionary: %v", stateInitInRef, err)
		}

		// the last node the budget pays for is loaded
		assertProofBoundaryError(t, validate(proofBoundaryVirtualize(t, message, nodes[budget-1])))

		// the next one is not
		err = validate(proofBoundaryVirtualize(t, message, nodes[budget]))
		if err == nil {
			t.Fatalf("StateInit in ref %v: oversized dictionary passed with node %d pruned", stateInitInRef, budget+1)
		}
		if _, virt := vmerr.AsVirtualization(err); virt {
			t.Fatalf("StateInit in ref %v: node %d is past the budget of %d, but the walk loaded it", stateInitInRef, budget+1, budget)
		}
	}
}

// The same through the emulator: an oversized library dictionary makes the
// send invalid on the full state, and a proof without the first node past the
// budget must give that very transaction.
func TestEmulateTransactionLibraryWalkBudgetDecidesWhatIsLoaded(t *testing.T) {
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)
	libs := proofBoundaryLibraries(t, 520)
	nodes := proofBoundaryDictNodes(libs.AsCell())

	for _, stateInitInRef := range []bool{false, true} {
		budget := 1024
		if stateInitInRef {
			budget = 1023
		}
		message := proofBoundaryLibraryMessage(t, libs, stateInitInRef)
		for _, mode := range []uint8{0, 2} {
			for _, version := range []uint32{13, 17} {
				account := proofBoundarySendStoredLargeAccount(t, mode, message)
				if mode&2 == 0 {
					account = proofBoundarySettle(t, account, inbound, version)
				}
				label := fmt.Sprintf("v%d mode %d, StateInit in ref %v, oversized libraries", version, mode, stateInitInRef)

				full := proofBoundaryRequireSameOnProof(t, fmt.Sprintf("%s, node %d pruned", label, budget+1), account, inbound, version, nodes[budget])
				if len(full.OutMessages) != 0 {
					t.Fatalf("%s: a message with libraries over the validation budget was sent", label)
				}
				proofBoundaryRequireAbortOnProof(t, fmt.Sprintf("%s, node %d pruned", label, budget), account, inbound, version, nodes[budget-1])
			}
		}
	}
}

func proofBoundaryCurrencies(t testing.TB, amount uint64, ids ...uint32) *cell.Dictionary {
	t.Helper()

	dict := cell.NewDict(32)
	for _, id := range ids {
		key := cell.BeginCell().MustStoreUInt(uint64(id), 32).EndCell()
		if err := dict.Set(key, cell.BeginCell().MustStoreVarUInt(amount, 32).EndCell()); err != nil {
			t.Fatalf("set extra currency: %v", err)
		}
	}
	return dict
}

func proofBoundaryCurrencyMessage(t testing.TB, extra *cell.Dictionary) *cell.Cell {
	t.Helper()

	root, err := transactionInternalMessageToCell(&tlb.InternalMessage{
		IHRDisabled:     true,
		SrcAddr:         address.NewAddressNone(),
		DstAddr:         tonopsTestAddr,
		Amount:          tlb.FromNanoTONU(1_000_000),
		ExtraCurrencies: extra,
		Body:            cell.BeginCell().MustStoreUInt(7, 8).EndCell(),
	}, transactionOutboundLayout{})
	if err != nil {
		t.Fatalf("build message with extra currencies: %v", err)
	}
	return root
}

func proofBoundaryEmulateWithConfig(t *testing.T, account, msgCell *cell.Cell, cfg *PreparedBlockchainConfig) (*TransactionExecutionResult, error) {
	t.Helper()

	return testEmulateTransaction(NewTVM(), &tlb.ShardAccount{
		Account:       account,
		LastTransHash: make([]byte, 32),
	}, msgCell, testTxParams{
		Address:     tonopsTestAddr,
		Now:         uint32(tonopsTestTime.Unix()),
		BlockLT:     transactionTestLogicalTime,
		LogicalTime: transactionTestLogicalTime,
		RandSeed:    append([]byte(nil), tonopsTestSeed...),
		Config:      cfg,
	})
}

// Since version 18 the extra currencies of an out_msg are opaque to scheme
// validation and are walked by a dictionary filter when the message is sent.
// The filter loads every node it visits. A proof that prunes one used to read
// as an invalid dictionary: result code 44, or with mode 2 a send that is
// silently dropped, where the full state sends the message.
func TestEmulateTransactionStoredMessageExtraCurrencyDictionaryProofBoundary(t *testing.T) {
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)
	held := proofBoundaryCurrencies(t, 100_000, 7, 9, 0x80000001)

	// {7, 9}: a fork over two leaves; {7, 9, 0x80000001}: that fork is the
	// left child of the root.
	pair := proofBoundaryCurrencies(t, 3, 7, 9)
	triple := proofBoundaryCurrencies(t, 3, 7, 9, 0x80000001)
	tripleFork := triple.AsCell().MustPeekRef(0)
	if tripleFork.RefsNum() != 2 {
		t.Fatal("fixture degenerated: the left child of the dictionary root is not a fork")
	}

	for _, tc := range []struct {
		name   string
		sent   *cell.Dictionary
		limit  uint64
		hidden *cell.Cell
	}{
		{"dictionary root", pair, 2, pair.AsCell()},
		{"dictionary root of three", triple, 3, triple.AsCell()},
		{"inner fork", triple, 3, tripleFork},
	} {
		message := proofBoundaryCurrencyMessage(t, tc.sent)
		for _, mode := range []uint8{0, 1, 2, 3} {
			data := cell.BeginCell().MustStoreUInt(0xDA7A, 16).MustStoreRef(message).EndCell()
			newData := cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()
			account := proofBoundaryCountedAccountWith(t, proofBoundarySendStoredCode(t, mode, newData), data, held, nil)
			for _, version := range []uint32{13, 17, 18, uint32(vmcore.MaxSupportedGlobalVersion)} {
				cfg := transactionTestConfigWithGlobalVersion(t, version)
				cfg.sizeLimits.maxMsgExtraCurrencies = tc.limit
				label := fmt.Sprintf("v%d mode %d, extra-currency %s pruned", version, mode, tc.name)

				full, err := proofBoundaryEmulateWithConfig(t, account, inbound, cfg)
				if err != nil {
					t.Fatalf("%s: full state: %v", label, err)
				}
				if full.ExitCode != 0 || len(full.OutMessages) != 1 {
					t.Fatalf("%s: full state sent %d messages, exit %d: %s", label, len(full.OutMessages), full.ExitCode, proofBoundaryActionPhase(t, full))
				}

				res, err := proofBoundaryEmulateWithConfig(t, proofBoundaryVirtualize(t, account, tc.hidden), inbound, cfg)
				if res != nil {
					t.Fatalf("%s: a transaction came out of a proof that lacks a dictionary node the send loads: %s", label, proofBoundaryActionPhase(t, res))
				}
				assertProofBoundaryError(t, err)
			}
		}
	}
}

// The filter stops at the first entry over the limit, so the nodes behind it
// are never loaded and an honest proof leaves them out: the transaction on
// such a proof is the one of the full state, result code 44 or a skipped send.
func TestEmulateTransactionExtraCurrencyFilterStopsAtTheLimit(t *testing.T) {
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)
	held := proofBoundaryCurrencies(t, 100_000, 7, 9, 11, 0x80000001, 0x80000003)

	// Three entries on the left of the root, a fork over two on its right. A
	// limit of two ends the filter at the third entry.
	sent := proofBoundaryCurrencies(t, 3, 7, 9, 11, 0x80000001, 0x80000003)
	visited, unvisited := sent.AsCell().MustPeekRef(0), sent.AsCell().MustPeekRef(1)
	if visited.RefsNum() != 2 || unvisited.RefsNum() != 2 {
		t.Fatal("fixture degenerated: the children of the dictionary root are not forks")
	}
	message := proofBoundaryCurrencyMessage(t, sent)

	for _, mode := range []uint8{0, 2} {
		data := cell.BeginCell().MustStoreUInt(0xDA7A, 16).MustStoreRef(message).EndCell()
		newData := cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()
		account := proofBoundaryCountedAccountWith(t, proofBoundarySendStoredCode(t, mode, newData), data, held, nil)
		for _, version := range []uint32{18, uint32(vmcore.MaxSupportedGlobalVersion)} {
			label := fmt.Sprintf("v%d mode %d, extra currencies over the limit", version, mode)
			full := proofBoundaryRequireSameOnProof(t, label+", unvisited fork pruned", account, inbound, version, unvisited)
			if len(full.OutMessages) != 0 {
				t.Fatalf("%s: a message with too many extra currencies was sent", label)
			}
			proofBoundaryRequireAbortOnProof(t, label+", visited fork pruned", account, inbound, version, visited)
		}
	}
}

// proofBoundaryEmbeddedPrunedBranch is a pruned branch stored as content: the
// body of a Merkle proof read as is, not a view through one.
func proofBoundaryEmbeddedPrunedBranch(t testing.TB, tag uint64) *cell.Cell {
	t.Helper()

	carrier := cell.BeginCell().MustStoreUInt(7, 8).MustStoreRef(proofBoundaryHidden(tag)).EndCell()
	builder := cell.NewMerkleProofBuilder(carrier)
	if _, err := builder.Root().BeginParse(); err != nil {
		t.Fatal(err)
	}
	proof, err := builder.CreateProof()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := cell.UnwrapProof(proof, carrier.Hash())
	if err != nil {
		t.Fatal(err)
	}
	pruned := raw.MustPeekRef(0)
	if pruned.GetType() != cell.PrunedCellType || transactionProofBoundary(pruned) {
		t.Fatalf("fixture degenerated: type %v, boundary %v", pruned.GetType(), transactionProofBoundary(pruned))
	}
	return pruned
}

// A dictionary node that is special in the tree itself is an invalid
// dictionary, with the result code the action gives one, and never the
// virtualization error: the reference catches that failure.
func TestTransactionActionDictionarySpecialNodeIsNotAProofBoundary(t *testing.T) {
	pruned := proofBoundaryEmbeddedPrunedBranch(t, 81)
	version := uint32(vmcore.MaxSupportedGlobalVersion)
	cfg := transactionTestConfigWithGlobalVersion(t, version)

	// the extra currencies of an out_msg
	message := proofBoundaryCurrencyMessage(t, pruned.AsDict(32))
	for _, mode := range []uint8{0, 2} {
		res, err := transactionProcessSendAction(transactionUsage{},
			&transactionRuntimeAccount{addr: tonopsTestAddr},
			tlb.ActionSendMsg{Mode: mode, Msg: message},
			uint64(transactionTestLogicalTime),
			uint32(tonopsTestTime.Unix()),
			cfg,
			version,
			&transactionCurrencyBalance{grams: big.NewInt(1_000_000_000)},
			transactionZeroCurrencyBalance(),
			big.NewInt(0),
			big.NewInt(0),
		)
		if err != nil {
			t.Fatalf("mode %d: special dictionary root in the message value: %v", mode, err)
		}
		if mode&2 != 0 {
			if !res.skipped || res.resultCode != 0 {
				t.Fatalf("mode %d: special dictionary root in the message value: %s", mode, proofBoundarySendResult(res))
			}
			continue
		}
		if res.resultCode != 44 {
			t.Fatalf("mode %d: special dictionary root in the message value: %s", mode, proofBoundarySendResult(res))
		}
	}

	// the library dictionary of the account
	hash := make([]byte, 32)
	hash[0] = 0x80
	for _, act := range []tlb.ActionChangeLibrary{
		{Mode: 0, LibRef: tlb.LibRefHash{LibHash: hash}},
		{Mode: 2, LibRef: tlb.LibRefRef{Library: cell.BeginCell().MustStoreUInt(0x11B, 12).EndCell()}},
	} {
		res, err := transactionProcessChangeLibraryAction(act, pruned.AsDict(256), cfg, 14, false)
		if err != nil {
			t.Fatalf("change_library mode %d over a special dictionary root: %v", act.Mode, err)
		}
		if res.resultCode != 42 {
			t.Fatalf("change_library mode %d over a special dictionary root: code %d, want 42", act.Mode, res.resultCode)
		}
	}

	// the extra currencies of a reserve action, below version 18
	list := cell.BeginCell().
		MustStoreRef(cell.BeginCell().EndCell()).
		MustStoreUInt(0x36e6b809, 32).
		MustStoreUInt(0, 8).
		MustStoreBigCoins(big.NewInt(1000)).
		MustStoreBoolBit(true).
		MustStoreRef(pruned).
		EndCell()
	loaded, err := transactionLoadActions(list, 17, false)
	if err != nil {
		t.Fatalf("reserve over a special dictionary root: %v", err)
	}
	if loaded.resultCode != 34 {
		t.Fatalf("reserve over a special dictionary root: code %d, want 34", loaded.resultCode)
	}
}

// proofBoundaryLibraryWithPrefix finds a library whose hash starts with the
// given bits, so that the shape of a dictionary keyed by library hashes is
// known.
func proofBoundaryLibraryWithPrefix(t testing.TB, prefix string, salt uint64) *cell.Cell {
	t.Helper()

	for i := uint64(0); i < 1<<12; i++ {
		lib := cell.BeginCell().MustStoreUInt(0x11B, 12).MustStoreUInt(salt, 16).MustStoreUInt(i, 32).EndCell()
		hash := lib.Hash()
		match := true
		for bit, want := range prefix {
			got := hash[bit/8]>>(7-uint(bit%8))&1 == 1
			match = match && got == (want == '1')
		}
		if match {
			return lib
		}
	}
	t.Fatalf("no library with hash prefix %s", prefix)
	return nil
}

// proofBoundaryChangeLibraryFixture is a library dictionary of a known shape:
//
//	root ─┬─ 0 ─┬─ 00: leaf
//	      │     └─ 01 ─┬─ 010: leaf
//	      │            └─ 011: leaf
//	      └─ 1: leaf
type proofBoundaryChangeLibraryFixture struct {
	dict                     *cell.Dictionary
	lib00, lib010, lib011    *cell.Cell
	lib1                     *cell.Cell
	fork0, fork01            *cell.Cell
	leaf00, leaf1            *cell.Cell
	absent00, new011, other1 *cell.Cell
}

func proofBoundaryBuildChangeLibraryFixture(t testing.TB) proofBoundaryChangeLibraryFixture {
	t.Helper()

	f := proofBoundaryChangeLibraryFixture{
		dict:   cell.NewDict(256),
		lib00:  proofBoundaryLibraryWithPrefix(t, "00", 1),
		lib010: proofBoundaryLibraryWithPrefix(t, "010", 2),
		lib011: proofBoundaryLibraryWithPrefix(t, "011", 3),
		lib1:   proofBoundaryLibraryWithPrefix(t, "1", 4),
		// libraries that are not in the dictionary
		absent00: proofBoundaryLibraryWithPrefix(t, "00", 5),
		new011:   proofBoundaryLibraryWithPrefix(t, "011", 6),
		other1:   proofBoundaryLibraryWithPrefix(t, "1", 7),
	}
	for _, lib := range []*cell.Cell{f.lib00, f.lib010, f.lib011, f.lib1} {
		value := cell.BeginCell().MustStoreBoolBit(false).MustStoreRef(lib).EndCell()
		if err := f.dict.Set(cell.BeginCell().MustStoreSlice(lib.Hash(), 256).EndCell(), value); err != nil {
			t.Fatalf("set library: %v", err)
		}
	}

	root := f.dict.AsCell()
	f.fork0, f.leaf1 = root.MustPeekRef(0), root.MustPeekRef(1)
	if f.fork0.RefsNum() != 2 || f.leaf1.RefsNum() != 1 {
		t.Fatal("fixture degenerated: the root does not fork into a subtree and a leaf")
	}
	f.leaf00, f.fork01 = f.fork0.MustPeekRef(0), f.fork0.MustPeekRef(1)
	if f.leaf00.RefsNum() != 1 || f.fork01.RefsNum() != 2 {
		t.Fatal("fixture degenerated: the left subtree does not fork into a leaf and a fork")
	}
	return f
}

// change_library walks the library dictionary of the account with a delete, a
// lookup or a set. Each loads the nodes on the path of the key, and a delete
// also the sibling it merges into the parent: a proof boundary among those
// ends the emulation, where it used to be result code 42. Any other node may
// be absent from the proof, and the action must then give what it gives on
// the full state.
func TestTransactionChangeLibraryDictionaryProofBoundary(t *testing.T) {
	f := proofBoundaryBuildChangeLibraryFixture(t)
	cfg := transactionTestConfigWithGlobalVersion(t, 14)
	holder := cell.BeginCell().MustStoreRef(f.dict.AsCell()).EndCell()

	remove := func(lib *cell.Cell) tlb.ActionChangeLibrary {
		return tlb.ActionChangeLibrary{Mode: 0, LibRef: tlb.LibRefHash{LibHash: lib.Hash()}}
	}
	add := func(lib *cell.Cell) tlb.ActionChangeLibrary {
		return tlb.ActionChangeLibrary{Mode: 2, LibRef: tlb.LibRefRef{Library: lib}}
	}

	for _, tc := range []struct {
		name   string
		act    tlb.ActionChangeLibrary
		hidden *cell.Cell
		loaded bool
	}{
		// delete
		{"remove a leaf below a pruned fork", remove(f.lib010), f.fork01, true},
		{"remove a leaf below a pruned subtree", remove(f.lib00), f.fork0, true},
		{"remove a leaf whose sibling subtree is pruned and merged", remove(f.lib1), f.fork0, true},
		{"remove a leaf whose sibling fork is pruned and merged", remove(f.lib00), f.fork01, true},
		{"remove the pruned leaf itself", remove(f.lib1), f.leaf1, true},
		{"remove a leaf beside a pruned leaf of the parent fork", remove(f.lib00), f.leaf1, false},
		{"remove a leaf two forks below a pruned sibling", remove(f.lib010), f.leaf00, false},
		{"remove a leaf, the other side of the root pruned", remove(f.lib011), f.leaf1, false},
		{"remove an absent library, the path ends before the pruned fork", remove(f.absent00), f.fork01, false},
		{"remove an absent library, the other side of the root pruned", remove(f.other1), f.fork0, false},
		// lookup and set
		{"add a library below a pruned fork", add(f.new011), f.fork01, true},
		{"add a library below a pruned subtree", add(f.absent00), f.fork0, true},
		{"publish the pruned leaf itself", add(f.lib1), f.leaf1, true},
		{"add a library beside a pruned subtree", add(f.other1), f.fork0, false},
		{"add a library, the path ends before the pruned fork", add(f.absent00), f.fork01, false},
		{"publish a library beside a pruned subtree", add(f.lib1), f.fork0, false},
		{"publish a library beside a pruned leaf", add(f.lib010), f.leaf00, false},
	} {
		full, err := transactionProcessChangeLibraryAction(tc.act, f.dict, cfg, 14, false)
		if err != nil || full.resultCode != 0 {
			t.Fatalf("%s: full state: %+v, %v", tc.name, full, err)
		}

		virtual := proofBoundaryVirtualize(t, holder, tc.hidden).MustPeekRef(0).AsDict(256)
		got, err := transactionProcessChangeLibraryAction(tc.act, virtual, cfg, 14, false)
		if tc.loaded {
			if got != nil {
				t.Fatalf("%s: the action loads the pruned node, but returned code %d", tc.name, got.resultCode)
			}
			assertProofBoundaryError(t, err)
			continue
		}
		if err != nil {
			t.Fatalf("%s: the action never loads the pruned node, but failed: %v", tc.name, err)
		}
		if got.resultCode != 0 || !bytes.Equal(got.nextLibraries.AsCell().Hash(), full.nextLibraries.AsCell().Hash()) {
			t.Fatalf("%s: outcome on the proof differs from the full state: code %d", tc.name, got.resultCode)
		}
	}

	// Since version 15 an ordinary account gets result code 46 before the
	// dictionary is looked at.
	virtual := proofBoundaryVirtualize(t, holder, f.dict.AsCell()).MustPeekRef(0).AsDict(256)
	got, err := transactionProcessChangeLibraryAction(remove(f.lib1), virtual, transactionTestConfigWithGlobalVersion(t, 15), 15, false)
	if err != nil || got.resultCode != 46 {
		t.Fatalf("v15 over a pruned dictionary: %+v, %v", got, err)
	}
}

// The same through the emulator: the contract removes one of its libraries by
// hash and replaces its data. On the full state the action phase succeeds.
func TestEmulateTransactionChangeLibraryDictionaryProofBoundary(t *testing.T) {
	f := proofBoundaryBuildChangeLibraryFixture(t)
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)

	for _, tc := range []struct {
		name   string
		lib    *cell.Cell
		hidden *cell.Cell
	}{
		{"a leaf below a pruned fork", f.lib010, f.fork01},
		{"a leaf whose merged sibling is pruned", f.lib1, f.fork0},
	} {
		newData := cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()
		code := codeFromBuilders(t,
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			stackop.PUSHINT(new(big.Int).SetBytes(tc.lib.Hash())).Serialize(),
			stackop.PUSHINT(big.NewInt(0)).Serialize(),
			funcsop.CHANGELIB().Serialize(),
			stackop.PUSHREF(newData).Serialize(),
			execop.POPCTR(4).Serialize(),
		)
		account := proofBoundaryCountedAccountWith(t, code, cell.BeginCell().MustStoreUInt(0xDA7A, 16).EndCell(), nil, f.dict)

		for _, version := range []uint32{9, 13, 14} {
			label := fmt.Sprintf("v%d, remove %s", version, tc.name)
			full := proofBoundaryRequireAbortOnProof(t, label, account, inbound, version, tc.hidden)
			tx, err := full.ParseTransaction()
			if err != nil {
				t.Fatal(err)
			}
			description, ok := tx.Description.(tlb.TransactionDescriptionOrdinary)
			if !ok || description.ActionPhase == nil || !description.ActionPhase.Success {
				t.Fatalf("%s: full state action phase: %s", label, proofBoundaryActionPhase(t, full))
			}
		}

		// an ordinary account cannot change its libraries since version 15,
		// and the dictionary is not read
		for _, version := range []uint32{15, 17} {
			proofBoundaryRequireSameOnProof(t, fmt.Sprintf("v%d, remove %s", version, tc.name), account, inbound, version, tc.hidden)
		}
	}
}

// An action phase that fails after a change of libraries still checks the new
// libraries against the state limits, and that reads every cell of them: the
// change outlives the failure (Transaction::prepare_action_phase calls
// enforce_state_limits on its error path). A proof boundary among those cells
// ends the emulation whichever action it was that failed.
func TestEmulateTransactionFailedActionAfterChangeLibraryProofBoundary(t *testing.T) {
	const aboveBalance = 1 << 62

	hidden := proofBoundaryHidden(0x11B)
	removed := cell.BeginCell().MustStoreUInt(0x11B0, 16).EndCell()
	kept := cell.BeginCell().MustStoreUInt(0x11B1, 16).MustStoreRef(hidden).EndCell()
	libs := cell.NewDict(256)
	for _, lib := range []*cell.Cell{removed, kept} {
		value := cell.BeginCell().MustStoreBoolBit(false).MustStoreRef(lib).EndCell()
		if err := libs.Set(cell.BeginCell().MustStoreSlice(lib.Hash(), 256).EndCell(), value); err != nil {
			t.Fatal(err)
		}
	}

	message, err := tlb.ToCell(&tlb.InternalMessage{
		IHRDisabled: true,
		DstAddr:     tonopsTestAddr,
		Amount:      tlb.FromNanoTONU(aboveBalance),
		Body:        cell.BeginCell().EndCell(),
	})
	if err != nil {
		t.Fatal(err)
	}
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)

	for _, tc := range []struct {
		name string
		code int32
		ops  []*cell.Builder
	}{
		{"send above the balance", 37, []*cell.Builder{
			stackop.PUSHREF(message).Serialize(),
			stackop.PUSHINT(big.NewInt(0)).Serialize(),
			funcsop.SENDRAWMSG().Serialize(),
		}},
		{"reserve above the balance", 37, []*cell.Builder{
			stackop.PUSHINT(big.NewInt(aboveBalance)).Serialize(),
			stackop.PUSHINT(big.NewInt(0)).Serialize(),
			funcsop.RAWRESERVE().Serialize(),
		}},
		{"publish a library the account does not have", 41, []*cell.Builder{
			stackop.PUSHINT(big.NewInt(0x11B2)).Serialize(),
			stackop.PUSHINT(big.NewInt(2)).Serialize(),
			funcsop.CHANGELIB().Serialize(),
		}},
	} {
		ops := []*cell.Builder{
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			stackop.PUSHINT(new(big.Int).SetBytes(removed.Hash())).Serialize(),
			stackop.PUSHINT(big.NewInt(0)).Serialize(),
			funcsop.CHANGELIB().Serialize(),
		}
		code := codeFromBuilders(t, append(ops, tc.ops...)...)
		account := proofBoundaryCountedAccountWith(t, code, cell.BeginCell().MustStoreUInt(0xDA7A, 16).EndCell(), nil, libs)

		for _, version := range []uint32{3, 9, 13, 14} {
			label := fmt.Sprintf("v%d, %s", version, tc.name)
			full := proofBoundaryRequireAbortOnProof(t, label, account, inbound, version, hidden)
			tx, err := full.ParseTransaction()
			if err != nil {
				t.Fatal(err)
			}
			description, ok := tx.Description.(tlb.TransactionDescriptionOrdinary)
			if !ok || description.ActionPhase == nil || description.ActionPhase.ResultCode != tc.code || description.ActionPhase.SpecActions != 1 {
				t.Fatalf("%s: full state action phase: %s", label, proofBoundaryActionPhase(t, full))
			}
		}
	}
}

func proofBoundaryReserveList(extra *cell.Dictionary) *cell.Cell {
	return cell.BeginCell().
		MustStoreRef(cell.BeginCell().EndCell()).
		MustStoreUInt(0x36e6b809, 32).
		MustStoreUInt(0, 8).
		MustStoreBigCoins(big.NewInt(1000)).
		MustStoreDict(extra).
		EndCell()
}

// Below version 18 a reserve action is scheme-validated with the rest of the
// list, and that walks its extra currencies as a typed dictionary. A proof
// boundary among the nodes used to read as a malformed action, result code 34.
// Since version 18 the list is not validated up front and the dictionary of a
// reserve is never loaded.
func TestTransactionLoadActionsReserveExtraCurrencyProofBoundary(t *testing.T) {
	// 11, 12 and 13: a leaf and a fork over two leaves under the root
	extra := proofBoundaryCurrencies(t, 4, 11, 12, 13)
	fork := extra.AsCell().MustPeekRef(1)
	if fork.RefsNum() != 2 {
		t.Fatal("fixture degenerated: the right child of the dictionary root is not a fork")
	}
	list := proofBoundaryReserveList(extra)
	holder := cell.BeginCell().MustStoreRef(list).EndCell()

	for _, version := range []uint32{3, 9, 10, 13, 17, 18, uint32(vmcore.MaxSupportedGlobalVersion)} {
		full, err := transactionLoadActions(list, version, false)
		if err != nil || full.resultCode != 0 || len(full.actions) != 1 {
			t.Fatalf("v%d complete list: %+v, %v", version, full, err)
		}
		for name, hidden := range map[string]*cell.Cell{"root": extra.AsCell(), "inner fork": fork} {
			virtual := proofBoundaryVirtualize(t, holder, hidden).MustPeekRef(0)
			loaded, err := transactionLoadActions(virtual, version, false)
			if version >= 18 {
				if err != nil || loaded.resultCode != 0 || len(loaded.actions) != 1 {
					t.Fatalf("v%d, dictionary %s pruned: loading the list read the reserve: %+v, %v", version, name, loaded, err)
				}
				continue
			}
			if loaded != nil {
				t.Fatalf("v%d, dictionary %s pruned: the list was loaded: %+v", version, name, loaded)
			}
			assertProofBoundaryError(t, err)
		}
	}
}

// The reserve dictionary is validated under what the node root leaves of the
// action's 1024 cells. A dictionary of 512 entries has 1023 nodes and fits; one
// more entry makes the action invalid. The walk stops at the budget: the last
// node within it is loaded, the first one past it is not.
func TestTransactionLoadActionsReserveExtraCurrencyBudget(t *testing.T) {
	const budget = 1023

	for _, tc := range []struct {
		entries int
		code    int32
	}{{3, 0}, {511, 0}, {512, 0}, {513, 34}, {600, 34}} {
		list := proofBoundaryReserveList(proofBoundaryExtraCurrencies(t, tc.entries))
		for _, version := range []uint32{3, 9, 10, 13, 17} {
			loaded, err := transactionLoadActions(list, version, false)
			if err != nil {
				t.Fatalf("v%d, %d entries: %v", version, tc.entries, err)
			}
			if loaded.resultCode != tc.code || loaded.totalActions != 1 {
				t.Fatalf("v%d, %d entries (%d nodes): code %d, want %d", version, tc.entries, 2*tc.entries-1, loaded.resultCode, tc.code)
			}
		}

		// since version 18 the dictionary is not validated with the list
		loaded, err := transactionLoadActions(list, 18, false)
		if err != nil || loaded.resultCode != 0 || len(loaded.actions) != 1 {
			t.Fatalf("v18, %d entries: %+v, %v", tc.entries, loaded, err)
		}
	}

	// A leaf of this dictionary has no reference and stays in a proof as it
	// is, so the two nodes at the budget have to be forks to be pruned.
	var list *cell.Cell
	var nodes []*cell.Cell
	for entries := 513; entries < 700 && list == nil; entries++ {
		extra := proofBoundaryExtraCurrencies(t, entries)
		nodes = proofBoundaryDictNodes(extra.AsCell())
		if nodes[budget-1].RefsNum() == 2 && nodes[budget].RefsNum() == 2 {
			list = proofBoundaryReserveList(extra)
		}
	}
	if list == nil {
		t.Fatal("no dictionary with forks on both sides of the budget")
	}
	holder := cell.BeginCell().MustStoreRef(list).EndCell()

	for _, version := range []uint32{9, 13, 17} {
		loaded, err := transactionLoadActions(proofBoundaryVirtualize(t, holder, nodes[budget-1]).MustPeekRef(0), version, false)
		if loaded != nil {
			t.Fatalf("v%d: node %d is within the budget, but the list was loaded without it: %+v", version, budget, loaded)
		}
		assertProofBoundaryError(t, err)

		loaded, err = transactionLoadActions(proofBoundaryVirtualize(t, holder, nodes[budget]).MustPeekRef(0), version, false)
		if err != nil {
			t.Fatalf("v%d: node %d is past the budget, but the walk loaded it: %v", version, budget+1, err)
		}
		if loaded.resultCode != 34 || loaded.totalActions != 1 {
			t.Fatalf("v%d: oversized reserve dictionary with node %d pruned: %+v", version, budget+1, loaded)
		}
	}
}

// The same through the emulator: the contract installs an action list kept in
// its data, a reserve with extra currencies the account holds.
func TestEmulateTransactionReserveExtraCurrencyProofBoundary(t *testing.T) {
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)
	extra := proofBoundaryCurrencies(t, 4, 11, 12, 13)
	list := proofBoundaryReserveList(extra)
	held := proofBoundaryCurrencies(t, 1000, 11, 12, 13)

	// c5 is set to the data without being opened
	code := codeFromBuilders(t,
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		execop.PUSHCTR(4).Serialize(),
		execop.POPCTR(5).Serialize(),
	)
	account := proofBoundaryCountedAccountWith(t, code, list, held, nil)

	for _, version := range []uint32{9, 10, 13, 17} {
		proofBoundaryRequireAbortOnProof(t, fmt.Sprintf("v%d, reserve dictionary root pruned", version), account, inbound, version, extra.AsCell())
	}
	for _, version := range []uint32{18, uint32(vmcore.MaxSupportedGlobalVersion)} {
		proofBoundaryRequireSameOnProof(t, fmt.Sprintf("v%d, reserve dictionary root pruned", version), account, inbound, version, extra.AsCell())
	}
}

// proofBoundaryRawMessage builds an internal out_msg field by field, for a
// value and a library dictionary the message serializer does not produce.
func proofBoundaryRawMessage(canonicalValue bool, libraries *cell.Cell, stateInitInRef bool) *cell.Cell {
	b := cell.BeginCell().
		MustStoreUInt(0b0100, 4). // int_msg_info, ihr_disabled
		MustStoreUInt(0b00, 2).   // src: addr_none
		MustStoreAddr(tonopsTestAddr)
	if canonicalValue {
		b.MustStoreUInt(1, 4).MustStoreUInt(5, 8)
	} else {
		// two bytes for a value that takes one
		b.MustStoreUInt(2, 4).MustStoreUInt(5, 16)
	}
	b.MustStoreBoolBit(false). // no extra currencies
					MustStoreUInt(0, 4).     // extra_flags
					MustStoreUInt(0, 4).     // fwd_fee
					MustStoreUInt(0, 64+32). // created_lt, created_at
					MustStoreBoolBit(true)   // init: just

	// no prefix length, no special, no code, no data
	stateInit := cell.BeginCell().MustStoreUInt(0, 4)
	if libraries != nil {
		stateInit.MustStoreBoolBit(true).MustStoreRef(libraries)
	} else {
		stateInit.MustStoreBoolBit(false)
	}
	if stateInitInRef {
		b.MustStoreBoolBit(true).MustStoreRef(stateInit.EndCell())
	} else {
		b.MustStoreBoolBit(false).MustStoreBuilder(stateInit)
	}
	// body: inline, empty
	return b.MustStoreBoolBit(false).EndCell()
}

// Below version 18 the reference validates the libraries of an out_msg before
// it looks at its value. The two verdicts differ: invalid libraries are
// skipped with mode 2 since version 13, a value that is not canonical never
// is. And the library dictionary is loaded whatever the value turns out to be,
// so a proof without it is incomplete even for a message that is rejected for
// its value.
func TestTransactionSendActionJudgesLibrariesBeforeValue(t *testing.T) {
	lib := cell.BeginCell().MustStoreUInt(0x11B, 12).EndCell()
	key := cell.BeginCell().MustStoreSlice(lib.Hash(), 256).EndCell()
	valid := cell.NewDict(256)
	if err := valid.Set(key, cell.BeginCell().MustStoreBoolBit(true).MustStoreRef(lib).EndCell()); err != nil {
		t.Fatal(err)
	}
	// a leaf that is not a SimpleLib: two bits and no reference
	invalid := cell.NewDict(256)
	if err := invalid.Set(key, cell.BeginCell().MustStoreUInt(3, 2).EndCell()); err != nil {
		t.Fatal(err)
	}

	send := func(version uint32, mode uint8, message *cell.Cell) (*transactionSendActionResult, error) {
		return transactionProcessSendAction(transactionUsage{},
			&transactionRuntimeAccount{addr: tonopsTestAddr},
			tlb.ActionSendMsg{Mode: mode, Msg: message},
			uint64(transactionTestLogicalTime),
			uint32(tonopsTestTime.Unix()),
			transactionTestConfigWithGlobalVersion(t, version),
			version,
			&transactionCurrencyBalance{grams: big.NewInt(1_000_000_000)},
			transactionZeroCurrencyBalance(),
			big.NewInt(0),
			big.NewInt(0),
		)
	}

	for _, stateInitInRef := range []bool{false, true} {
		for _, version := range []uint32{7, 9, 12, 13, 17} {
			for _, mode := range []uint8{0, 2} {
				label := fmt.Sprintf("v%d mode %d, StateInit in ref %v", version, mode, stateInitInRef)

				// both wrong: the libraries decide
				res, err := send(version, mode, proofBoundaryRawMessage(false, invalid.AsCell(), stateInitInRef))
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				if skip := version >= 13 && mode&2 != 0; res.skipped != skip || (!skip && res.resultCode != 34) {
					t.Fatalf("%s, invalid libraries and value: %s", label, proofBoundarySendResult(res))
				}

				// only the value wrong: never skipped
				res, err = send(version, mode, proofBoundaryRawMessage(false, valid.AsCell(), stateInitInRef))
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				if res.skipped || res.resultCode != 34 {
					t.Fatalf("%s, valid libraries and invalid value: %s", label, proofBoundarySendResult(res))
				}

				// the libraries are walked before the value is judged
				message := proofBoundaryRawMessage(false, valid.AsCell(), stateInitInRef)
				res, err = send(version, mode, proofBoundaryVirtualize(t, message, valid.AsCell()))
				if res != nil {
					t.Fatalf("%s, library dictionary pruned: %s", label, proofBoundarySendResult(res))
				}
				assertProofBoundaryError(t, err)
			}
		}
	}
}
