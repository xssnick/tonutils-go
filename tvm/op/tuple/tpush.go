package tuple

import (
	"github.com/xssnick/tonutils-go/tvm/op/helpers"
	"github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

func init() {
	vm.List = append(vm.List, func() vm.OP { return TPUSH() })
}

func TPUSH() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Name:      "TPUSH",
		BitPrefix: helpers.BytesPrefix(0x6f, 0x8c),
		Action: func(state *vm.State) error {
			if state.Stack.Len() < 2 {
				return vmerr.Error(vmerr.CodeStackUnderflow)
			}
			val, err := state.Stack.PopAny()
			if err != nil {
				return err
			}
			tup, err := state.Stack.PopTupleRange(254)
			if err != nil {
				return err
			}
			if err = state.ConsumeTupleGasLen(tup.Len() + 1); err != nil {
				return err
			}
			tup.Append(val)
			return state.Stack.PushTuple(tup)
		},
	}
}
