package vm

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/tuple"
)

func TestCallCodeNestedReentry(t *testing.T) {
	cursor := func(x uint64) *cell.Slice {
		return cell.BeginCell().MustStoreUInt(x, 16).EndCell().MustBeginParse()
	}
	s := NewExecutionState(MaxSupportedGlobalVersion, GasWithLimit(10000), nil, tuple.Tuple{}, NewStack())
	caller, callee, leaf := cursor(0xabcd), cursor(0x1234), cursor(0x5678)
	s.PrepareExecution(caller)
	defer s.Cells.FinishExecution()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func(want uint64) {
		t.Helper()
		if got := s.CurrentCode.MustLoadUInt(8); got != want {
			t.Fatalf("got %x, want %x", got, want)
		}
	}
	read(0xab)
	must(s.CallCode(callee))
	read(0x12)
	must(s.CallCode(leaf))
	saved := s.Reg.C[0]
	read(0x56)
	must(s.Return())
	read(0x34)
	must(s.Return())
	read(0xcd)
	for range 2 {
		must(s.Jump(saved))
		read(0x34)
		must(s.Return())
		read(0xcd)
	}
	if caller.BitsLeft() != 8 || callee.BitsLeft() != 16 || leaf.BitsLeft() != 16 {
		t.Fatal("a call modified an externally owned cursor")
	}
	snap := NewCodeContinuation(callee, 0)
	must(callee.SkipBits(8))
	must(s.Jump(snap))
	read(0x12)
}
