package funcs

import (
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestSendRawMsgMoreEdges(t *testing.T) {
	t.Run("mode range checks run before cell handling", func(t *testing.T) {
		st := newFuncTestState(t, nil)
		if err := st.Stack.PushCell(cell.BeginCell().EndCell()); err != nil {
			t.Fatalf("PushCell failed: %v", err)
		}
		if err := st.Stack.PushInt(big.NewInt(256)); err != nil {
			t.Fatalf("PushInt failed: %v", err)
		}
		if err := SENDRAWMSG().Interpret(st); err == nil {
			t.Fatal("SENDRAWMSG should reject modes above 255")
		}
	})

	t.Run("missing message cells propagate stack errors", func(t *testing.T) {
		st := newFuncTestState(t, nil)
		if err := st.Stack.PushInt(big.NewInt(0)); err != nil {
			t.Fatalf("PushInt failed: %v", err)
		}
		if err := SENDRAWMSG().Interpret(st); err == nil {
			t.Fatal("SENDRAWMSG should fail when the message cell is missing")
		}
	})
}

func TestSendRawMsgActionEncoding(t *testing.T) {
	st := newFuncTestState(t, nil)
	st.Reg.D[1] = cell.BeginCell().EndCell()
	for _, mode := range []uint8{0, 1, 3, 64, 128, 255} {
		prev := st.Reg.D[1]
		msg := cell.BeginCell().MustStoreUInt(uint64(mode), 8).MustStoreRef(prev).EndCell()
		want, err := tlb.ToCell(tlb.OutList{Prev: prev, Out: tlb.ActionSendMsg{Mode: mode, Msg: msg}})
		if err != nil {
			t.Fatal(err)
		}

		if err := st.Stack.PushCell(msg); err != nil {
			t.Fatal(err)
		}
		if err := st.Stack.PushSmallInt(int64(mode)); err != nil {
			t.Fatal(err)
		}
		if err := SENDRAWMSG().Interpret(st); err != nil {
			t.Fatal(err)
		}

		got := st.Reg.D[1]
		if got.HashKey() != want.HashKey() || st.Stack.Len() != 0 {
			t.Fatalf("mode %d: action does not match TL-B", mode)
		}
		s := got.MustBeginParse()
		for _, ref := range []*cell.Cell{prev, msg} {
			if gotRef, err := s.LoadRefCell(); err != nil || gotRef != ref {
				t.Fatalf("mode %d: action reference mismatch: %v", mode, err)
			}
		}
	}
}
