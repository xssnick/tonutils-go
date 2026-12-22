package math

import (
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/op/helpers"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

func BenchmarkMulDivOperands(b *testing.B) {
	for _, op := range []*helpers.SimpleOP{MULDIV(), MULDIVR(), MULDIVC()} {
		for _, c := range []struct {
			name string
			x    *big.Int
		}{
			{"Word", big.NewInt(1<<60 + 1)},
			{"Wide", new(big.Int).Lsh(big.NewInt(1), 170)},
		} {
			b.Run(op.Name+"/"+c.name, func(b *testing.B) {
				state := &vm.State{Stack: vm.NewStack()}
				inputs := []*big.Int{c.x, big.NewInt(1<<32 + 3), big.NewInt(1<<31 + 1)}
				for b.Loop() {
					for _, in := range inputs {
						if err := state.Stack.PushInt(in); err != nil {
							b.Fatal(err)
						}
					}
					if err := op.Interpret(state); err != nil {
						b.Fatal(err)
					}
					if _, err := state.Stack.PopIntRead(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
