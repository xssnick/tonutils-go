package tuple

import (
	"math/big"
	"testing"

	tuplepkg "github.com/xssnick/tonutils-go/tvm/tuple"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

var benchmarkTupleStackLenSink int

func BenchmarkExecMakeTuple8(b *testing.B) {
	values := make([]*big.Int, 8)
	for i := range values {
		values[i] = big.NewInt(int64(i))
	}
	st := vm.NewStack()
	state := &vm.State{Stack: st, Gas: vm.NewGas()}

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		st.Clear()
		for _, value := range values {
			if err := st.PushInt(value); err != nil {
				b.Fatal(err)
			}
		}
		if err := execMakeTuple(state, len(values)); err != nil {
			b.Fatal(err)
		}
	}
	benchmarkTupleStackLenSink = st.Len()
}

// Elements must be copied out of the tuple, but only once.
func TestTupleReadsCopyElementOnce(t *testing.T) {
	const size = 4

	state := &vm.State{Stack: vm.NewStack(), Gas: vm.NewGas()}
	values := make([]any, size)
	for i := range values {
		values[i] = big.NewInt(int64(1000 + i))
	}
	tup := tuplepkg.NewTupleOwned(values)

	for _, tc := range []struct {
		name   string
		op     vm.OP
		pushed int
		allocs float64
	}{
		{"UNTUPLE", UNTUPLE(size), size, size},
		{"INDEX", INDEX(1), 1, 1},
		{"INDEXQ", INDEXQ(1), 1, 2}, // popping an optional tuple costs one more
		{"LAST", LAST(), 1, 1},
	} {
		run := func() {
			state.Stack.Clear()
			if err := state.Stack.PushAny(tup); err != nil {
				t.Fatal(err)
			}
			if err := tc.op.Interpret(state); err != nil {
				t.Fatal(err)
			}
		}

		run()
		if state.Stack.Len() != tc.pushed {
			t.Fatalf("%s left %d values", tc.name, state.Stack.Len())
		}
		for range tc.pushed {
			got, err := state.Stack.PopInt()
			if err != nil {
				t.Fatal(err)
			}
			got.SetInt64(-7)
		}
		for i, value := range values {
			if value.(*big.Int).Int64() != int64(1000+i) {
				t.Fatalf("%s exposed tuple element %d to the stack", tc.name, i)
			}
		}

		if allocs := testing.AllocsPerRun(100, run); allocs > tc.allocs {
			t.Errorf("%s: %v allocations, want at most %v", tc.name, allocs, tc.allocs)
		}
	}
}
