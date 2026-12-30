package tlb

import (
	"errors"
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/tuple"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

func stackLimitTestStack(t *testing.T, values ...any) *vm.Stack {
	t.Helper()

	stack := vm.NewStack()
	for _, value := range values {
		if err := stack.PushOwnedValue(value); err != nil {
			t.Fatal(err)
		}
	}
	return stack
}

func TestStackEncoderCountsOperations(t *testing.T) {
	quit := &vm.QuitContinuation{ExitCode: 1}
	saved := minimalOrdinaryContinuation(vm.ControlData{
		NumArgs: vm.ControlDataAllArgs,
		CP:      vm.CP,
		Stack:   stackLimitTestStack(t, big.NewInt(1), big.NewInt(2)),
		Save:    vm.Register{C: [4]vm.Continuation{quit}},
	})

	for _, test := range []struct {
		name  string
		stack *vm.Stack
		ops   int
	}{
		{name: "empty", stack: vm.NewStack(), ops: 1},
		{name: "scalars", stack: stackLimitTestStack(t, big.NewInt(1), nil, vm.NaN{}), ops: 4},
		{name: "tuple", stack: stackLimitTestStack(t, tuple.NewTupleValue(nil, tuple.NewTupleValue(nil))), ops: 5},
		// The value itself and both references.
		{name: "continuation refs", stack: stackLimitTestStack(t, &vm.UntilContinuation{Body: quit, After: quit}), ops: 4},
		// The value, its saved stack with two entries, c0 and the code slice.
		{name: "continuation data", stack: stackLimitTestStack(t, saved), ops: 7},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := NewStackEncoder(test.ops).EncodeStack(test.stack)
			if err != nil {
				t.Fatalf("encode with %d operations: %v", test.ops, err)
			}

			converted, err := NewStackFromVM(test.stack)
			if err != nil {
				t.Fatal(err)
			}
			want, err := converted.ToCell()
			if err != nil {
				t.Fatal(err)
			}
			if got.HashKey() != want.HashKey() {
				t.Fatal("limited encoding differs from the unlimited one")
			}

			if _, err = NewStackEncoder(test.ops - 1).EncodeStack(test.stack); !errors.Is(err, ErrStackEncodeLimit) {
				t.Fatalf("encode with %d operations: error = %v, want %v", test.ops-1, err, ErrStackEncodeLimit)
			}
		})
	}
}

func TestStackEncoderSharesBudgetBetweenValues(t *testing.T) {
	encoder := NewStackEncoder(4)
	if _, err := encoder.EncodeValue(tuple.NewTupleValue(nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := encoder.EncodeStack(stackLimitTestStack(t, nil, nil)); !errors.Is(err, ErrStackEncodeLimit) {
		t.Fatalf("error = %v, want %v", err, ErrStackEncodeLimit)
	}
}

func TestStackEncoderStopsOnSharedValues(t *testing.T) {
	const levels = 64

	pairs := tuple.NewTupleValue(cell.BeginCell().ToSlice())
	var cont vm.Continuation = &vm.QuitContinuation{}
	for range levels {
		pairs = tuple.NewTupleValue(pairs, pairs)
		cont = &vm.UntilContinuation{Body: cont, After: cont}
	}

	for name, value := range map[string]any{"tuples": pairs, "continuations": cont} {
		t.Run(name, func(t *testing.T) {
			_, err := NewStackEncoder(1000).EncodeStack(stackLimitTestStack(t, value))
			if !errors.Is(err, ErrStackEncodeLimit) {
				t.Fatalf("error = %v, want %v", err, ErrStackEncodeLimit)
			}
			if err.Error() != ErrStackEncodeLimit.Error() {
				t.Fatalf("limit error grew with nesting: %q", err)
			}
		})
	}
}

func TestLoadFromCellLimited(t *testing.T) {
	source := NewStack()
	source.Push(nil)
	source.Push([]any{nil, nil})
	encoded, err := source.ToCell()
	if err != nil {
		t.Fatal(err)
	}

	// The stack, its two entries and the two tuple slots.
	var stack Stack
	if err = stack.LoadFromCellLimited(encoded.MustBeginParse(), 5); err != nil {
		t.Fatal(err)
	}
	if stack.Depth() != 2 {
		t.Fatalf("depth = %d, want 2", stack.Depth())
	}

	if err = stack.LoadFromCellLimited(encoded.MustBeginParse(), 4); !errors.Is(err, ErrStackDecodeLimit) {
		t.Fatalf("error = %v, want %v", err, ErrStackDecodeLimit)
	}
	if stack.Depth() != 0 {
		t.Fatal("failed load left values on the stack")
	}
}
