package vm

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/tuple"
)

// tracedCaptureContinuation has an own cell reference in its code, captured
// stack and saved c7, all bound to trace.
func tracedCaptureContinuation(t *testing.T, trace *cell.Trace) *OrdinaryContinuation {
	t.Helper()

	sliceWithRef := func(tag uint64) *cell.Slice {
		leaf := cell.BeginCell().MustStoreUInt(tag, 8).EndCell()
		return cell.BeginCell().MustStoreRef(leaf).EndCell().MustBeginParse().SetTrace(trace)
	}

	captured := NewStack()
	captured.SetTrace(trace)
	if err := captured.PushOwnedSlice(sliceWithRef(1)); err != nil {
		t.Fatal(err)
	}

	cont := &OrdinaryContinuation{
		Data: ControlData{Stack: captured, NumArgs: 0, CP: 0},
		Code: sliceWithRef(2),
	}
	cont.Data.Save.C7 = tuple.NewTupleOwnedBound([]any{sliceWithRef(3)}, trace)
	return cont
}

// loadTracedCaptures enters cont in state and loads the three cells it refers to.
func loadTracedCaptures(t *testing.T, state *State, cont Continuation) {
	t.Helper()

	if err := state.JumpArgs(cont, 0); err != nil {
		t.Fatalf("enter continuation: %v", err)
	}
	captured, err := state.Stack.PopSlice()
	if err != nil {
		t.Fatalf("pop captured slice: %v", err)
	}
	saved, err := state.GetGlobal(0)
	if err != nil {
		t.Fatalf("read saved c7: %v", err)
	}

	for _, sl := range []*cell.Slice{state.CurrentCode, captured, saved.(*cell.Slice)} {
		if _, err = state.Cells.LoadRef(sl); err != nil {
			t.Fatalf("load reference: %v", err)
		}
	}
}

func TestRunChildVMReturnedContinuationChargesParent(t *testing.T) {
	parent := NewExecutionState(MaxSupportedGlobalVersion, GasWithLimit(100_000), nil, tuple.Tuple{}, NewStack())
	parent.InitForExecution()

	var childState *State
	var original *OrdinaryContinuation
	parent.SetChildRunner(func(child *State) (int64, error) {
		childState = child
		original = tracedCaptureContinuation(t, child.Cells.Trace())
		return 0, child.Stack.PushOwnedContinuation(original)
	})

	if err := parent.RunChildVM(ChildVMConfig{
		Code:         cell.BeginCell().EndCell().MustBeginParse(),
		Stack:        NewStack(),
		Gas:          GasWithLimit(10_000),
		ReturnValues: 1,
	}); err != nil {
		t.Fatalf("run child VM: %v", err)
	}

	if exitCode := mustPopInt64(t, parent.Stack); exitCode != 0 {
		t.Fatalf("child exit code = %d, want 0", exitCode)
	}
	returned, err := parent.Stack.PopContinuation()
	if err != nil {
		t.Fatalf("pop returned continuation: %v", err)
	}
	if returned != Continuation(original) {
		t.Fatal("returned continuation was rebuilt")
	}

	childGas, parentGas := childState.Gas.Used(), parent.Gas.Used()
	loadTracedCaptures(t, parent, returned)
	if childState.Gas.Used() != childGas {
		t.Fatalf("completed child gas = %d, want %d", childState.Gas.Used(), childGas)
	}
	if got := parent.Gas.Used() - parentGas; got != 3*CellLoadGasPrice {
		t.Fatalf("parent load gas = %d, want %d", got, 3*CellLoadGasPrice)
	}
}

func TestRunChildVMIncomingContinuationChargesChild(t *testing.T) {
	for _, isolate := range []bool{false, true} {
		name := "SharedCells"
		if isolate {
			name = "IsolatedCells"
		}

		t.Run(name, func(t *testing.T) {
			parent := NewExecutionState(MaxSupportedGlobalVersion, GasWithLimit(100_000), nil, tuple.Tuple{}, NewStack())
			parent.InitForExecution()

			cont := tracedCaptureContinuation(t, parent.Cells.Trace())
			loadTracedCaptures(t, parent, cont)

			input := NewStack()
			if err := input.PushOwnedContinuation(cont); err != nil {
				t.Fatal(err)
			}

			// Only an isolated child pays the full price for a cell its parent
			// has already loaded.
			want := int64(3 * CellReloadGasPrice)
			if isolate {
				want = 3 * CellLoadGasPrice
			}

			parentGas := parent.Gas.Used()
			parent.SetChildRunner(func(child *State) (int64, error) {
				incoming, err := child.Stack.PopContinuation()
				if err != nil {
					return 0, err
				}
				if incoming != Continuation(cont) {
					t.Fatal("incoming continuation was rebuilt")
				}

				childGas := child.Gas.Used()
				loadTracedCaptures(t, child, incoming)
				if got := child.Gas.Used() - childGas; got != want {
					t.Fatalf("child load gas = %d, want %d", got, want)
				}
				if parent.Gas.Used() != parentGas {
					t.Fatalf("child loads charged the waiting parent: before=%d after=%d", parentGas, parent.Gas.Used())
				}
				return 0, nil
			})

			if err := parent.RunChildVM(ChildVMConfig{
				Code: cell.BeginCell().EndCell().MustBeginParse(), Stack: input,
				Gas: GasWithLimit(10_000), IsolateGas: isolate, ReturnValues: 0,
			}); err != nil {
				t.Fatalf("run child VM: %v", err)
			}
			if got := parent.Gas.Used() - parentGas; got != want {
				t.Fatalf("parent gas = %d, want child gas charged once (%d)", got, want)
			}
		})
	}
}

func TestRunChildVMSharesTupleGraph(t *testing.T) {
	parent := NewExecutionState(MaxSupportedGlobalVersion, GasWithLimit(100_000), nil, tuple.Tuple{}, NewStack())
	parent.InitForExecution()

	leaf := cell.BeginCell().MustStoreRef(cell.BeginCell().MustStoreUInt(1, 8).EndCell()).EndCell().MustBeginParse().SetTrace(parent.Cells.Trace())
	graph := tuple.NewTupleOwnedBound([]any{leaf}, parent.Cells.Trace())
	input := NewStack()
	if err := input.PushOwnedValue(graph); err != nil {
		t.Fatal(err)
	}

	parent.SetChildRunner(func(child *State) (int64, error) {
		if child.Reg.C7 != graph {
			t.Fatal("child c7 was rebuilt")
		}
		global, err := child.GetGlobal(0)
		if err != nil {
			return 0, err
		}
		// A read hands out a private cursor, so the shared leaf must not move.
		if _, err = child.Cells.LoadRef(global.(*cell.Slice)); err != nil {
			return 0, err
		}
		return 0, nil
	})

	if err := parent.RunChildVM(ChildVMConfig{
		Code: cell.BeginCell().EndCell().MustBeginParse(), Stack: input, C7: graph,
		Gas: GasWithLimit(10_000), ReturnValues: 1,
	}); err != nil {
		t.Fatalf("run child VM: %v", err)
	}

	if exitCode := mustPopInt64(t, parent.Stack); exitCode != 0 {
		t.Fatalf("child exit code = %d, want 0", exitCode)
	}
	returned, err := parent.Stack.PopTuple()
	if err != nil {
		t.Fatal(err)
	}
	if returned != graph {
		t.Fatal("returned tuple was rebuilt")
	}
	if leaf.RefsNum() != 1 {
		t.Fatal("child read moved the cursor of a shared tuple leaf")
	}
}

func TestRunChildVMNestedChildrenRestoreCharging(t *testing.T) {
	parent := NewExecutionState(MaxSupportedGlobalVersion, GasWithLimit(100_000), nil, tuple.Tuple{}, NewStack())
	parent.InitForExecution()

	load := func(state *State, tag uint64) {
		t.Helper()

		root := cell.BeginCell().MustStoreUInt(tag, 8).EndCell().WithTrace(state.Cells.Trace())
		before := state.Gas.Used()
		if _, err := state.Cells.BeginParse(root); err != nil {
			t.Fatal(err)
		}
		if got := state.Gas.Used() - before; got != CellLoadGasPrice {
			t.Fatalf("load %d charged %d to the running VM, want %d", tag, got, CellLoadGasPrice)
		}
	}
	config := func() ChildVMConfig {
		return ChildVMConfig{Code: cell.BeginCell().EndCell().MustBeginParse(), Gas: GasWithLimit(10_000)}
	}

	depth := 0
	parent.SetChildRunner(func(child *State) (int64, error) {
		depth++
		tag := uint64(depth) * 10
		load(child, tag)
		if depth == 1 {
			if err := child.RunChildVM(config()); err != nil {
				return 0, err
			}
		}
		load(child, tag+1)
		return 0, nil
	})

	if err := parent.RunChildVM(config()); err != nil {
		t.Fatalf("run child VM: %v", err)
	}
	load(parent, 1)
	if want := int64(5 * CellLoadGasPrice); parent.Gas.Used() != want {
		t.Fatalf("parent gas = %d, want %d", parent.Gas.Used(), want)
	}
}
