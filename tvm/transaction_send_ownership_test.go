package tvm

import (
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestTransactionSendCarryBalancePackingRetry(t *testing.T) {
	prices, err := tlb.ToCell(&tlb.ConfigMsgForwardPrices{CellPrice: 4 << 16})
	if err != nil {
		t.Fatal(err)
	}
	cfg := transactionTestConfigWithParams(t, map[uint32]*cell.Cell{
		tlb.ConfigParamGlobalVersion:               transactionTestGlobalVersionCell(t, 18),
		tlb.ConfigParamMsgForwardPricesBasechain:   prices,
		tlb.ConfigParamMsgForwardPricesMasterchain: prices,
	})

	// Inserting the sender forces StateInit, then body, into references.
	// Each retry must start from the same amount and incoming balance.
	msg, layout, err := transactionInternalMessageToCellWithLayout(&tlb.InternalMessage{
		IHRDisabled: true,
		SrcAddr:     address.NewAddressNone(),
		DstAddr:     tonopsTestAddr,
		Amount:      tlb.FromNanoTONU(100),
		StateInit: &tlb.StateInit{
			Code: cell.BeginCell().MustStoreUInt(41, 8).EndCell(),
			Data: cell.BeginCell().MustStoreUInt(59, 9).EndCell(),
		},
		Body: cell.BeginCell().MustStoreSlice(make([]byte, 63), 500).EndCell(),
	}, transactionOutboundLayout{})
	if err != nil || layout != (transactionOutboundLayout{}) {
		t.Fatal("initial inline layout", layout, err)
	}

	for _, tc := range []struct {
		mode          uint8
		debit, amount int64
	}{
		{64 | 16, 300, 284},
		{64 | 16 | 1, 316, 300},
		{128 | 16, 1000, 984},
	} {
		acc := &transactionRuntimeAccount{addr: tonopsTestAddr}
		balance := &transactionCurrencyBalance{grams: big.NewInt(1000)}
		incoming := &transactionCurrencyBalance{grams: big.NewInt(200)}
		out, err := transactionProcessSendAction(transactionUsage{}, acc, tlb.ActionSendMsg{Mode: tc.mode, Msg: msg},
			1, 2, cfg, 18, balance, incoming, new(big.Int), new(big.Int))
		if err != nil || out.resultCode != 0 || out.packingFailed || !out.bounceOnFail || !out.clearMsgBalance {
			t.Fatalf("mode %d: out=%+v, err=%v", tc.mode, out, err)
		}
		if balance.grams.Int64() != 1000 || incoming.grams.Int64() != 200 {
			t.Fatalf("mode %d: mutated input balance", tc.mode)
		}
		balance.grams.SetInt64(0)
		incoming.grams.SetInt64(0)
		internal := out.msg.AsInternal()
		if out.debit.grams.Int64() != tc.debit || internal.Amount.NanoRef().Int64() != tc.amount ||
			out.totalFwdFees.Int64() != 16 || internal.FwdFee.NanoRef().Int64() != 16 || out.actionFine.Sign() != 0 {
			t.Fatalf("mode %d: debit=%s amount=%v fee=%s fwd=%v fine=%s", tc.mode, out.debit.grams, internal.Amount,
				out.totalFwdFees, internal.FwdFee, out.actionFine)
		}
	}
}

func TestTransactionParseSendActionExact(t *testing.T) {
	prev := cell.BeginCell().EndCell()
	msg := cell.BeginCell().MustStoreUInt(1, 1).EndCell()
	for i := range 256 {
		node := cell.BeginCell().MustStoreRef(prev).MustStoreUInt(0x0ec3c86d, 32).
			MustStoreUInt(uint64(i), 8).MustStoreRef(msg).EndCell()
		var list tlb.OutList
		if err := transactionParseAction(&list, node); err != nil {
			t.Fatal(err)
		}
		send, ok := list.Out.(tlb.ActionSendMsg)
		if !ok || send.Mode != uint8(i) || !transactionCellEqual(list.Prev, prev) || !transactionCellEqual(send.Msg, msg) {
			t.Fatalf("incorrect send action for mode %d: %+v", i, list)
		}
		for _, malformed := range []*cell.Cell{
			node.ToBuilder().MustStoreBoolBit(false).EndCell(),
			node.ToBuilder().MustStoreRef(msg).EndCell(),
		} {
			if err := transactionParseAction(&list, malformed); err == nil {
				t.Fatalf("trailing data accepted for mode %d", i)
			}
		}
	}
}
