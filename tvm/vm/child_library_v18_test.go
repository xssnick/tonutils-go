package vm

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/tuple"
)

func TestV18IsolatedRunPreservesLibraryHistoryAtGasBoundary(t *testing.T) {
	libs := distinctLibs(2)
	for _, version := range []int{17, 18} {
		parent := NewExecutionState(version, GasWithLimit(1), nil, tuple.Tuple{}, NewStack())
		parent.SetLibraries(makeLibraryRootMulti(t, libs...))
		parent.SetMaxLibraryLoads(1)
		if got, err := parent.LoadLibraryByHash(libs[0].Hash()); err != nil || got == nil {
			t.Fatalf("initial lookup: %v", err)
		}
		parent.Gas.ConsumeFree(2)
		err := parent.RunChildVM(ChildVMConfig{Code: cell.BeginCell().EndCell().MustBeginParse(), IsolateGas: true})
		if err == nil {
			t.Fatal("expected isolated gas settlement error")
		}
		got, err := parent.LoadLibraryByHash(libs[1].Hash())
		if err != nil || (got == nil) != (version == 18) {
			t.Fatalf("v%d retained history=%v err=%v", version, got == nil, err)
		}
	}
}
