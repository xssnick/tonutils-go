package tlb

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestMessagesListToSliceOrderAndErrors(t *testing.T) {
	var list MessagesList
	for _, d := range []*cell.Dictionary{nil, cell.NewDict(15)} {
		list.List = d
		if got, err := list.ToSlice(); err != nil || got != nil {
			t.Fatalf("empty list: got %v, err %v", got, err)
		}
	}

	for _, id := range []uint64{32767, 3} {
		msg, err := ToCell(ExternalMessageOut{
			SrcAddr: address.NewAddress(0, 0, make([]byte, 32)),
			DstAddr: address.NewAddressNone(), CreatedLT: id, Body: cell.BeginCell().EndCell(),
		})
		if err != nil {
			t.Fatal(err)
		}
		// The legacy decoder reads the first reference and ignores extra data.
		value := cell.BeginCell().MustStoreBoolBit(true).MustStoreRef(msg).MustStoreRef(msg)
		if err = list.List.SetBuilderByUintKey(id, value); err != nil {
			t.Fatal(err)
		}
	}
	got, err := list.ToSlice()
	if err != nil || len(got) != 2 || got[0].AsExternalOut().CreatedLT != 3 || got[1].AsExternalOut().CreatedLT != 32767 {
		t.Fatalf("unexpected messages: %v, err %v", got, err)
	}

	if err = list.List.SetBuilderByUintKey(9, cell.BeginCell()); err != nil {
		t.Fatal(err)
	}
	got, err = list.ToSlice()
	if got != nil || !errors.Is(err, cell.ErrNoMoreRefs) || !strings.Contains(err.Error(), "message 1:") {
		t.Fatalf("bad message ref: got %v, err %v", got, err)
	}

	bad := cell.BeginCell().MustStoreRef(cell.BeginCell().EndCell())
	if err = list.List.SetBuilderByUintKey(9, bad); err != nil {
		t.Fatal(err)
	}
	got, err = list.ToSlice()
	if got != nil || !cell.IsNotEnoughDataError(err) || !strings.Contains(err.Error(), "parse message 1:") {
		t.Fatalf("bad message: got %v, err %v", got, err)
	}

	// The broken right branch takes precedence over the bad message on the left.
	left := cell.NewDict(14)
	if err = left.SetBuilderByUintKey(0, bad); err != nil {
		t.Fatal(err)
	}
	list.List = cell.BeginCell().MustStoreUInt(0, 2).MustStoreRef(left.AsCell()).EndCell().AsDict(15)
	if got, err = list.ToSlice(); got != nil || !errors.Is(err, cell.ErrNoMoreRefs) {
		t.Fatalf("bad dictionary: got %v, err %v", got, err)
	}
}

func TestInternalMessage_ToCell(t *testing.T) { // need to deploy contract on test-net - > than change config to test-net.
	src := address.MustParseAddr("EQAOp1zuKuX4zY6L9rEdSLam7J3gogIHhfRu_gH70u2MQnmd") // new address from test net
	dst := address.MustParseAddr("EQA_B407fiLIlE5VYZCaI2rki0in6kLyjdhhwitvZNfpe7eY") // new address from test net
	amount := MustFromTON("0.05")

	intMsg := InternalMessage{
		IHRDisabled: false,
		Bounce:      true,
		Bounced:     false,
		SrcAddr:     src,
		DstAddr:     dst,
		Amount:      amount,
		StateInit: &StateInit{
			Data: cell.BeginCell().EndCell(),
			Code: cell.BeginCell().EndCell(),
		},
		Body: cell.BeginCell().EndCell(),
	}

	c, err := ToCell(intMsg)
	if err != nil {
		t.Fatal("to cell err", err)
	}

	var intMsg2 InternalMessage
	err = LoadFromCell(&intMsg2, c.MustBeginParse())
	if err != nil {
		t.Fatal("from cell err", err)
	}

	if intMsg.SrcAddr.String() != intMsg2.SrcAddr.String() {
		t.Fatal("not eq src")
	}

	if intMsg.DstAddr.String() != intMsg2.DstAddr.String() {
		t.Fatal("not eq dst")
	}

	if intMsg.Amount.Nano().Uint64() != intMsg2.Amount.Nano().Uint64() {
		t.Fatal("not eq ton", intMsg.Amount.Nano(), intMsg2.Amount.Nano())
	}
}

func TestCornerMessage(t *testing.T) {
	msgBoc, _ := hex.DecodeString("b5ee9c724101020100860001b36800bf4c6bdca25797e55d700c1a5448e2af5d1ac16f9a9628719a4e1eb2b44d85e33fd104a366f6fb17799871f82e00e4f2eb8ae6aaf6d3e0b3fb346cd0208e23725e14094ba15d20071f12260000446ee17a9b0cc8c028d8c001004d8002b374733831aac3455708e8f1d2c7f129540b982d3a5de8325bf781083a8a3d2a04a7f943813277f3ea")

	c, err := cell.FromBOC(msgBoc)
	if err != nil {
		t.Fatal(err)
	}

	var m InternalMessage
	err = LoadFromCell(&m, c.MustBeginParse())
	if err != nil {
		t.Fatal(err)
	}

	c2, err := ToCell(m)
	if err != nil {
		t.Fatal(err)
	}

	println(hex.EncodeToString(c.Hash()), hex.EncodeToString(c2.Hash()))
	if !bytes.Equal(c.Hash(), c2.Hash()) {
		t.Fatal("hash not match", hex.EncodeToString(c.Hash()), hex.EncodeToString(c2.Hash()))
	}
}

func TestMessage_LoadFromCell(t *testing.T) {
	t.Run("internal msg case", func(t *testing.T) {
		var msg Message
		tIntMsg := &InternalMessage{
			IHRDisabled: false,
			Bounce:      true,
			Bounced:     false,
			SrcAddr:     nil,
			DstAddr:     nil,
			CreatedLT:   0,
			CreatedAt:   0,
			StateInit:   nil,
			Body:        cell.BeginCell().MustStoreUInt(777, 27).EndCell(),
		}
		_cell, err := ToCell(tIntMsg)
		if err != nil {
			t.Fatal(err)
		}
		err = msg.LoadFromCell(_cell.MustBeginParse())
		if err != nil {
			t.Fatal(err)
		}
		if msg.MsgType != "INTERNAL" {
			t.Errorf("wrong msg type, want INTERNAL, got %s", msg.MsgType)
		}
	})

	t.Run("external in msg case", func(t *testing.T) {
		var msg Message
		tExMsg := &ExternalMessage{
			SrcAddr:   nil,
			DstAddr:   nil,
			ImportFee: Coins{},
			StateInit: nil,
			Body:      cell.BeginCell().MustStoreUInt(777, 27).EndCell(),
		}
		_cell, err := ToCell(tExMsg)
		if err != nil {
			t.Fatal(err)
		}
		err = msg.LoadFromCell(_cell.MustBeginParse())
		if err != nil {
			t.Fatal(err)
		}
		if msg.MsgType != "EXTERNAL_IN" {
			t.Errorf("wrong msg type, want EXTERNAL_IN, got %s", msg.MsgType)
		}
	})

	t.Run("external out msg case", func(t *testing.T) {
		var msg Message
		tExMsg := &ExternalMessageOut{
			SrcAddr:   nil,
			DstAddr:   nil,
			CreatedLT: 0,
			CreatedAt: 0,
			StateInit: nil,
			Body:      cell.BeginCell().MustStoreUInt(777, 27).EndCell(),
		}
		_cell, err := ToCell(tExMsg)
		if err != nil {
			t.Fatal(err)
		}

		err = msg.LoadFromCell(_cell.MustBeginParse())
		if err != nil {
			t.Fatal(err)
		}
		if msg.MsgType != "EXTERNAL_OUT" {
			t.Errorf("wrong msg type, want EXTERNAL_OUT, got %s", msg.MsgType)
		}
	})
}

func TestMessageRelaxedDoesNotParseStateInitRef(t *testing.T) {
	code := cell.BeginCell().MustStoreUInt(0xAA, 8).EndCell()
	data := cell.BeginCell().MustStoreUInt(0xBB, 8).EndCell()
	stateInit, err := ToCell(StateInit{
		Code: code,
		Data: data,
	})
	if err != nil {
		t.Fatal(err)
	}

	stateInitLoads := 0
	tracedStateInit := stateInit.WithTrace(cell.NewTrace(cell.TraceHooks{
		OnLoad: func(*cell.Cell) {
			stateInitLoads++
		},
	}))
	body := cell.BeginCell().MustStoreUInt(0xCC, 8).EndCell()
	msgCell := cell.BeginCell().
		MustStoreBoolBit(false).
		MustStoreBoolBit(true).
		MustStoreBoolBit(true).
		MustStoreBoolBit(false).
		MustStoreAddr(nil).
		MustStoreAddr(nil).
		MustStoreBigCoins(big.NewInt(1)).
		MustStoreDict(nil).
		MustStoreBigCoins(big.NewInt(0)).
		MustStoreBigCoins(big.NewInt(0)).
		MustStoreUInt(1, 64).
		MustStoreUInt(2, 32).
		MustStoreBoolBit(true).
		MustStoreBoolBit(true).
		MustStoreRef(tracedStateInit).
		MustStoreBoolBit(true).
		MustStoreRef(body).
		EndCell()

	var msg MessageRelaxed
	if err = Parse(&msg, msgCell); err != nil {
		t.Fatal(err)
	}
	if msg.MsgType != MsgTypeInternal {
		t.Fatalf("wrong message type, got %s", msg.MsgType)
	}
	if !msg.Init.Exists || !msg.Init.InRef {
		t.Fatalf("state init layout not detected as ref: %+v", msg.Init)
	}
	if !bytes.Equal(msg.Init.Ref.Hash(), stateInit.Hash()) {
		t.Fatal("state init ref hash mismatch")
	}
	if !msg.Body.InRef {
		t.Fatal("body layout not detected as ref")
	}
	if stateInitLoads != 0 {
		t.Fatalf("relaxed message parser loaded state init ref %d times", stateInitLoads)
	}

	if _, err = tracedStateInit.BeginParse(); err != nil {
		t.Fatal(err)
	}
	if stateInitLoads != 1 {
		t.Fatalf("state init trace is not wired, loads=%d", stateInitLoads)
	}
}

func TestMessage_NormalizedHash(t *testing.T) {
	data, _ := base64.StdEncoding.DecodeString("te6ccgEBAgEAqgAB4YgA2ZpktQsYby0n9cV5VWOFINBjScIU2HdondFsK3lDpEAFG8W4Jpf7AeOqfzL9vZ79mX3eM6UEBxZvN6+QmpYwXBq32QOBIrP4lF5ijGgQmZbC6KDeiiptxmTNwl5f59OAGU1NGLsixYlYAAAA2AAcAQBoYgBZQOG7qXmeA/2Tw1pLX2IkcQ5h5fxWzzcBskMJbVVRsKNaTpAAAAAAAAAAAAAAAAAAAA==")
	c, _ := cell.FromBOC(data)

	var msg ExternalMessageIn
	if err := LoadFromCell(&msg, c.MustBeginParse()); err != nil {
		t.Fatal(err)
	}

	if hex.EncodeToString(msg.NormalizedHash()) != "23ff6f150d573f64d5599a57813f991882b7b4d5ae0550ebd08ea658431e62f6" {
		t.Fatal("hash not match")
	}
}
