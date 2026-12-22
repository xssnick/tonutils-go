package vm

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// The trace of a cell taken from the stack carries the gas listener next to the
// proof recorder. Recording the load must not charge for it a second time.
func TestResolveLibraryCellRecordsLoadWithoutChargingTwice(t *testing.T) {
	recorded := 0
	recorder := cell.NewTrace(cell.TraceHooks{OnLoad: func(*cell.Cell) { recorded++ }})

	state := &State{GlobalVersion: MaxSupportedGlobalVersion, Gas: GasWithLimit(10_000)}
	state.InitForExecution()

	cl := cell.BeginCell().MustStoreUInt(0xABCD, 16).EndCell()
	cl = cl.WithTrace(cell.CombineTraces(recorder, state.Cells.Trace()))

	for i, price := range []int64{CellLoadGasPrice, CellReloadGasPrice} {
		before := state.Gas.Used()
		if _, err := state.ResolveLibraryCell(cl); err != nil {
			t.Fatal(err)
		}
		if used := state.Gas.Used() - before; used != price {
			t.Fatalf("load %d charged %d gas, want %d", i, used, price)
		}
		if recorded != i+1 {
			t.Fatalf("load %d: proof recorder saw %d loads", i, recorded)
		}
	}
}
