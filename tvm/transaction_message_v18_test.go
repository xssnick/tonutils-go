package tvm

import (
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

func TestV18ExternalMessageStorageLimitAndStateInit(t *testing.T) {
	leaf := cell.BeginCell().MustStoreUInt(1, 8).EndCell()
	body := cell.BeginCell().MustStoreUInt(1, 1).MustStoreRef(leaf).MustStoreRef(leaf).EndCell()
	libraries := cell.NewDict(256)
	if err := libraries.SetIntKey(big.NewInt(1), cell.BeginCell().MustStoreBoolBit(true).MustStoreRef(leaf).EndCell()); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []bool{false, true} {
		for _, haveLibs := range []bool{false, true} {
			state := &tlb.StateInit{Code: leaf}
			if haveLibs {
				state.Lib = libraries
			}
			msg := &tlb.Message{MsgType: tlb.MsgTypeExternalIn, Msg: &tlb.ExternalMessage{DstAddr: tonopsTestAddr, StateInit: state, Body: body}}
			b := cell.BeginCell()
			if err := tlb.StoreMessageWithLayout(b, msg, tlb.MessageLayout{StateInitInRef: ref, BodyInRef: true}); err != nil {
				t.Fatal(err)
			}
			root := b.EndCell()
			p, err := PrepareMessage(root)
			if err != nil {
				t.Fatal(err)
			}
			if err = p.validateExternal(transactionTestConfigWithGlobalVersion(t, 17)); err != nil {
				t.Fatal(err)
			}
			if err = p.validateExternal(transactionTestConfigWithGlobalVersion(t, 18)); errors.Is(err, ErrExternalRejected) != haveLibs || (err != nil) != haveLibs {
				t.Fatalf("ref=%v libs=%v: %v", ref, haveLibs, err)
			}
			if !haveLibs {
				bits := uint64(root.BitsSize() + leaf.BitsSize() + body.BitsSize())
				cells, refs := uint64(3), uint64(root.RefsNum()+body.RefsNum())
				if ref {
					stateCell, err := tlb.ToCell(state)
					if err != nil {
						t.Fatal(err)
					}
					bits += uint64(stateCell.BitsSize())
					cells++
					refs += uint64(stateCell.RefsNum())
				}
				if got, want := p.externalMessageSizeLimit(), (bits/8+3*cells+3*refs+22)*4/3; got != want {
					t.Fatalf("ref=%v size limit %d want %d", ref, got, want)
				}
			}
		}
	}
}

func TestV18ActionMessageBudgetIncludesSkippedAttempts(t *testing.T) {
	body := cell.BeginCell().MustStoreRef(cell.BeginCell().MustStoreUInt(0x77, 8).EndCell()).EndCell()
	msg := buildTransactionOutboundInternalCellWithBody(t, 1, body)
	overspend := buildTransactionOutboundInternalCellWithBody(t, 9000, body)
	for _, tc := range []struct {
		name              string
		version           uint32
		bits, cells       uint32
		first             *cell.Cell
		second            *cell.Cell
		want              int32
		messages, skipped uint16
	}{
		{"v17 counts root", 17, 16, 2, msg, msg, 47, 0, 1},
		{"v18 roots are free", 18, 16, 2, msg, msg, 0, 2, 0},
		{"v18 visited cells", 18, 16, 1, overspend, msg, 40, 0, 1},
		{"v18 visited bits", 18, 8, 2, overspend, msg, 40, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := transactionTestConfigWithParams(t, map[uint32]*cell.Cell{tlb.ConfigParamGlobalVersion: transactionTestGlobalVersionCell(t, tc.version), tlb.ConfigParamSizeLimits: transactionTestSizeLimitsV3Cell(t, tc.bits, tc.cells)})
			out := applyTransactionActionsForTestWithParams(t, []any{tlb.ActionSendMsg{Mode: 3, Msg: tc.first}, tlb.ActionSendMsg{Mode: 1, Msg: tc.second}}, cfg, big.NewInt(1000), nil, transactionZeroCurrencyBalance())
			p := out.phase
			if p.ResultCode != tc.want || p.MessagesCreated != tc.messages || p.SkippedActions != tc.skipped || !p.Valid {
				t.Fatalf("phase %+v", p)
			}
		})
	}
}

func TestV18ActionPhaseDefersMessageValidation(t *testing.T) {
	msg := cell.BeginCell().EndCell()
	code := cell.BeginCell().MustStoreUInt(7, 8).EndCell()
	for _, version := range []uint32{17, 18} {
		for _, mode := range []uint8{0, 2, 16} {
			out := applyTransactionActionsForTestWithParams(t, []any{tlb.ActionSetCode{NewCode: code}, tlb.ActionSendMsg{Mode: mode, Msg: msg}}, transactionTestConfigWithGlobalVersion(t, version), big.NewInt(1000), nil, transactionZeroCurrencyBalance())
			if mode == 2 {
				if !out.phase.Success || out.phase.SkippedActions != 1 || out.phase.SpecActions != 1 {
					t.Fatalf("v%d skipped: %+v", version, out.phase)
				}
			} else if out.phase.ResultCode != 34 || out.phase.Valid != (version >= 18) || (out.phase.SpecActions == 1) != (version >= 18) || out.bounce != (mode == 16) {
				t.Fatalf("v%d mode%d phase %+v bounce %v", version, mode, out.phase, out.bounce)
			}
		}
	}
}

func TestV18NormalizeExtraCurrenciesCountsZeroEntries(t *testing.T) {
	dict := cell.NewDict(32)
	for _, key := range []int64{1, 2} {
		if err := dict.SetIntKey(big.NewInt(key), cell.BeginCell().MustStoreVarUInt(uint64(key-1), 32).EndCell()); err != nil {
			t.Fatal(err)
		}
	}
	msg := &tlb.InternalMessage{ExtraCurrencies: dict}
	if _, err := transactionNormalizeSendCurrencies(msg, 1); err == nil {
		t.Fatal("accepted two entries under a one-entry limit")
	}
	extra, err := transactionNormalizeSendCurrencies(msg, 2)
	if err != nil || len(extra) != 1 || extra[2].Uint64() != 1 {
		t.Fatalf("normalized extras %v error %v", extra, err)
	}
	cfg := transactionTestConfigWithGlobalVersion(t, 18)
	cfg.sizeLimits.maxMsgExtraCurrencies = 1
	out := applyTransactionActionsForTestWithParams(t, []any{tlb.ActionSendMsg{Mode: 1, Msg: buildTransactionOutboundInternalCellWithExtra(t, 0, dict)}}, cfg, big.NewInt(1000), dict, transactionZeroCurrencyBalance())
	if !out.phase.Valid || out.phase.ResultCode != 44 {
		t.Fatalf("phase %+v", out.phase)
	}
}

func TestV18FormerGovernanceAccountRecountsUnchangedState(t *testing.T) {
	code := cell.BeginCell().MustStoreUInt(7, 8).EndCell()
	data := cell.BeginCell().MustStoreUInt(5, 8).EndCell()
	shard := buildTransactionTestStoredShardAccount(t, tonopsTestAddr, tlb.AccountStatusActive, 1000, tlb.StorageInfo{StorageUsed: tlb.StorageUsed{CellsUsed: big.NewInt(0), BitsUsed: big.NewInt(0)}, StorageExtra: tlb.StorageExtraNone{}}, &tlb.StateInit{Code: code, Data: data}, nil)
	p, err := PrepareAccount(shard, tonopsTestAddr)
	if err != nil {
		t.Fatal(err)
	}
	built, err := buildTransactionAccountCell(&p.runtime, tlb.AccountStatusActive, big.NewInt(1000), nil, 2, 0, nil, code, data, nil, nil, false, transactionTestConfigWithGlobalVersion(t, 18), vm.LoadedCells{})
	if err != nil {
		t.Fatal(err)
	}
	usage := built.state.StorageInfo.StorageUsed
	if usage.CellsUsed.Uint64() != 3 || usage.BitsUsed.Uint64() != uint64(built.storageCell.BitsSize()+16) {
		t.Fatalf("restored usage %+v", usage)
	}
}

func TestV18WireSizeErrorAfterImportValidation(t *testing.T) {
	now := uint32(tonopsTestTime.Unix())
	code := makeTransactionPrecompiledExternalCode(t, 0, true)
	data := cell.BeginCell().EndCell()
	root, err := tlb.ToCell(&tlb.ExternalMessage{DstAddr: tonopsTestAddr, Body: data})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := PrepareMessage(root)
	if err != nil {
		t.Fatal(err)
	}
	prices, err := tlb.ToCell(&tlb.ConfigMsgForwardPrices{LumpPrice: 17})
	if err != nil {
		t.Fatal(err)
	}
	cfg := transactionTestConfigWithParams(t, map[uint32]*cell.Cell{tlb.ConfigParamGlobalVersion: transactionTestGlobalVersionCell(t, 18), tlb.ConfigParamMsgForwardPricesBasechain: prices, tlb.ConfigParamMsgForwardPricesMasterchain: prices})
	block, err := cfg.NewBlockContext(BlockOptions{Now: now, BlockLT: transactionTestLogicalTime, RandSeed: tonopsTestSeed})
	if err != nil {
		t.Fatal(err)
	}
	machine := NewTVM()
	for _, tc := range []struct {
		balance             uint64
		size                uint64
		wantSize, wantFunds bool
	}{
		{16, msg.externalMessageSizeLimit() + 1, false, true},
		{1_000_000_000, msg.externalMessageSizeLimit() + 1, true, false},
		{1_000_000_000, msg.externalMessageSizeLimit(), false, false},
		{1_000_000_000, 0, false, false},
	} {
		acc, err := PrepareAccount(buildTransactionTestShardAccount(t, tonopsTestAddr, code, data, tc.balance, now), tonopsTestAddr)
		if err != nil {
			t.Fatal(err)
		}
		opts := TransactionOptions{ExternalMessageSerializedSize: tc.size}
		_, acceptErr := machine.CheckExternalMessageAccepted(block, acc, msg, opts)
		_, execErr := machine.EmulateTransaction(block, acc, msg, opts)
		for _, err := range []error{acceptErr, execErr} {
			var tooLarge *ExternalMessageTooLargeError
			if errors.As(err, &tooLarge) != tc.wantSize || errors.Is(err, ErrExternalRejected) != tc.wantFunds || (err != nil && strings.Contains(err.Error(), "import fees")) != tc.wantFunds || (err != nil) != (tc.wantSize || tc.wantFunds) {
				t.Fatalf("size=%d balance=%d error=%v", tc.size, tc.balance, err)
			}
			if tooLarge != nil && (tooLarge.Size != tc.size || tooLarge.Limit != msg.externalMessageSizeLimit()) {
				t.Fatalf("size error: %+v", tooLarge)
			}
		}
	}
}

func TestV18SendPreservesUntouchedCurrencyDictionary(t *testing.T) {
	// hml_long and hml_same both encode this key. An unchanged filter retains
	// the contract's hml_long leaf even though a newly built trie uses hml_same.
	root := cell.BeginCell().MustStoreUInt(2, 2).MustStoreUInt(32, 6).MustStoreUInt(0, 32).MustStoreVarUInt(1, 32).EndCell()
	extra := root.AsDict(32)
	msg := buildTransactionOutboundInternalCellWithExtra(t, 1, extra)
	out := applyTransactionActionsForTestWithParams(t, []any{tlb.ActionSendMsg{Mode: 1, Msg: msg}}, transactionTestConfigWithGlobalVersion(t, 18), big.NewInt(1000), extra, transactionZeroCurrencyBalance())
	if !out.phase.Success || len(out.outMsgs) != 1 {
		t.Fatalf("phase %+v", out.phase)
	}
	got := out.outMsgs[0].Msg.AsInternal().ExtraCurrencies.AsCell()
	if got.HashKey() != root.HashKey() {
		t.Fatalf("currency leaf changed from %x to %x", root.HashKey(), got.HashKey())
	}
}
