//go:build cgo && tvm_cross_emulator

package tvm

import (
	"errors"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/tuple"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

func TestTVMCrossEmulatorStackEncoderLimit(t *testing.T) {
	// The limit tvm_emulator_run_get_method puts on its result stack.
	const referenceOps = 3500

	saved, err := buildCrossStack(nil)
	if err != nil {
		t.Fatal(err)
	}

	quit := &vm.QuitContinuation{ExitCode: 1}
	code := cell.BeginCell().ToSlice()

	for _, test := range []struct {
		name string
		cont vm.Continuation
		ops  int
	}{
		{name: "quit", cont: quit, ops: 1},
		{name: "ordinary", cont: &vm.OrdinaryContinuation{
			Data: vm.ControlData{NumArgs: vm.ControlDataAllArgs, CP: vm.CP},
			Code: code,
		}, ops: 2},
		{name: "ordinary with saved data", cont: &vm.OrdinaryContinuation{
			Data: vm.ControlData{
				NumArgs: vm.ControlDataAllArgs,
				CP:      vm.CP,
				Stack:   saved,
				Save:    vm.Register{C: [4]vm.Continuation{quit}},
			},
			Code: code,
		}, ops: 5},
		{name: "envelope", cont: &vm.ArgExtContinuation{
			Data: vm.ControlData{NumArgs: vm.ControlDataAllArgs, CP: vm.CP, Stack: saved},
			Ext:  quit,
		}, ops: 4},
		{name: "loop", cont: &vm.UntilContinuation{Body: quit, After: quit}, ops: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The stack and its groups of 100 shared continuations take one
			// operation each, single nulls fill the rest of the budget.
			groupOps := 1 + 100*test.ops
			groups := (referenceOps - 1) / groupOps
			nulls := referenceOps - 1 - groups*groupOps

			items := make([]any, 100)
			for i := range items {
				items[i] = test.cont
			}
			group := tuple.NewTupleValue(items...)

			values := make([]any, groups+nulls)
			for i := range groups {
				values[i] = group
			}

			for _, extra := range []int{0, 1} {
				stack, err := buildCrossStack(append(values, make([]any, extra)...)...)
				if err != nil {
					t.Fatal(err)
				}

				_, goErr := tlb.NewStackEncoder(referenceOps).EncodeStack(stack)
				_, refErr := runReferenceCrossCodeViaEmulator(prependRawMethodDrop(cell.BeginCell().EndCell()), cell.BeginCell().EndCell(), stack, referenceGetMethodConfig{
					Address: tonopsTestAddr,
				})

				if extra == 0 {
					if goErr != nil || refErr != nil {
						t.Fatalf("stack within the limit: go error = %v, reference error = %v", goErr, refErr)
					}
					continue
				}

				if !errors.Is(goErr, tlb.ErrStackEncodeLimit) {
					t.Fatalf("stack over the limit: go error = %v, want %v", goErr, tlb.ErrStackEncodeLimit)
				}
				if refErr == nil || !strings.Contains(refErr.Error(), "Couldn't serialize stack") {
					t.Fatalf("stack over the limit: reference error = %v", refErr)
				}
			}
		})
	}
}
