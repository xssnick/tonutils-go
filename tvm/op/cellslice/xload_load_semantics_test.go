package cellslice

import (
	"errors"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

// XLOAD loads its operand the way the reference does through
// load_cell_slice_special: the load is charged, the cell is read, a proof
// boundary aborts, and only then is the special kind looked at. XLOADQ is
// quiet about exactly two outcomes — a special cell that is not a library and
// a library that does not resolve — and about nothing that happens before.

func xloadLazyRef(t *testing.T, target *cell.Cell, loader cell.LazyCellLoader) *cell.Cell {
	t.Helper()

	parent := cell.BeginCell().MustStoreRef(target).EndCell()
	lazy, err := cell.CreateWithLazyRefsUnsafe(
		0x0100, nil, parent.Hash(), []uint16{parent.Depth()},
		[]cell.LazyRef{{Hashes: target.Hash(), Depths: []uint16{target.Depth()}}},
		loader,
	)
	if err != nil {
		t.Fatalf("build lazy parent: %v", err)
	}
	ref := lazy.MustPeekRef(0)
	if !ref.IsLazy() {
		t.Fatal("fixture reference is not lazy")
	}
	return ref
}

// A cell the storage cannot produce is not a special cell XLOADQ may report
// as false: the reference no longer turns a failed load into a flag, and here
// a failed load is a fault of the node, never an outcome of the contract.
func TestXLOADQDoesNotQuietAFailedLoad(t *testing.T) {
	storageFault := errors.New("storage fault")
	target := cell.BeginCell().MustStoreUInt(0xAB, 8).EndCell()

	for _, tc := range []struct {
		name string
		op   vm.OP
	}{
		{name: "XLOAD", op: XLOAD()},
		{name: "XLOADQ", op: XLOADQ()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newCellSliceState()
			pushCellSliceCell(t, st, xloadLazyRef(t, target, func(cell.Hash) (*cell.Cell, error) {
				return nil, storageFault
			}))

			err := tc.op.Interpret(st)
			if !errors.Is(err, storageFault) {
				t.Fatalf("%s on a cell that fails to load returned %v, want the load failure", tc.name, err)
			}
			if _, coded := vmerr.ErrorCode(err); coded {
				t.Fatalf("%s turned a failed load into a VM exception: %v", tc.name, err)
			}
			if st.Stack.Len() != 0 {
				t.Fatalf("%s pushed %d values for a cell that failed to load", tc.name, st.Stack.Len())
			}
		})
	}

	// Control: the same lazy reference loads and resolves when storage answers.
	st := newCellSliceState()
	pushCellSliceCell(t, st, xloadLazyRef(t, target, func(cell.Hash) (*cell.Cell, error) {
		return target, nil
	}))
	if err := XLOADQ().Interpret(st); err != nil {
		t.Fatalf("XLOADQ on a loadable lazy cell: %v", err)
	}
	if !popCellSliceBool(t, st) {
		t.Fatal("XLOADQ on a loadable lazy cell reported failure")
	}
	if !sameCellHash(popCellSliceCell(t, st), target) {
		t.Fatal("XLOADQ on a loadable lazy cell returned another cell")
	}
}

// The two quiet outcomes stay quiet, and stay loud under XLOAD.
func TestXLOADQStaysQuietAboutSpecialCells(t *testing.T) {
	for _, tc := range []struct {
		name string
		cell *cell.Cell
	}{
		{name: "pruned branch that is not virtualized", cell: mustPrunedCell(t)},
		{name: "library that does not resolve", cell: mustLibraryCell(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newCellSliceState()
			pushCellSliceCell(t, st, tc.cell)
			if err := XLOADQ().Interpret(st); err != nil {
				t.Fatalf("XLOADQ: %v", err)
			}
			if popCellSliceBool(t, st) {
				t.Fatal("XLOADQ reported success")
			}
			if st.Stack.Len() != 0 {
				t.Fatalf("XLOADQ left %d extra values", st.Stack.Len())
			}

			st = newCellSliceState()
			pushCellSliceCell(t, st, tc.cell)
			assertCellSliceVMErrorCode(t, XLOAD().Interpret(st), vmerr.CodeCellUnderflow)
		})
	}
}

// The load is registered before the cell is examined, so the price of the
// load decides between running out of gas and reaching the boundary — for
// both forms alike.
func TestXLOADChargesTheLoadBeforeTheBoundary(t *testing.T) {
	_, pruned := mustVirtualizedProofBodyAndPrunedRef(t)

	for _, tc := range []struct {
		name string
		op   vm.OP
	}{
		{name: "XLOAD", op: XLOAD()},
		{name: "XLOADQ", op: XLOADQ()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// enough for the load: the boundary is reached, the gas is gone
			st := &vm.State{
				Stack:         vm.NewStack(),
				Gas:           vm.GasWithLimit(vm.CellLoadGasPrice),
				GlobalVersion: vm.MaxSupportedGlobalVersion,
			}
			st.InitForExecution()
			pushCellSliceCell(t, st, pruned)
			err := tc.op.Interpret(st)
			if _, ok := vmerr.AsVirtualization(err); !ok {
				t.Fatalf("%s with gas for the load returned %v, want the virtualization abort", tc.name, err)
			}
			if st.Gas.Remaining != 0 {
				t.Fatalf("%s left %d gas after loading the boundary, want 0", tc.name, st.Gas.Remaining)
			}

			// one unit short: out of gas, and the boundary is never reached
			st = &vm.State{
				Stack:         vm.NewStack(),
				Gas:           vm.GasWithLimit(vm.CellLoadGasPrice - 1),
				GlobalVersion: vm.MaxSupportedGlobalVersion,
			}
			st.InitForExecution()
			pushCellSliceCell(t, st, pruned)
			err = tc.op.Interpret(st)
			if _, ok := vmerr.AsVirtualization(err); ok {
				t.Fatalf("%s without gas for the load reached the boundary", tc.name)
			}
			assertCellSliceVMErrorCode(t, err, vmerr.CodeOutOfGas)
			if st.Stack.Len() != 0 {
				t.Fatalf("%s pushed %d values while running out of gas", tc.name, st.Stack.Len())
			}
		})
	}
}
