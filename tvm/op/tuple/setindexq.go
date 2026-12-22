package tuple

import (
	"fmt"

	"github.com/xssnick/tonutils-go/tvm/op/helpers"
	"github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

func init() {
	vm.ArgList = append(vm.ArgList, setIndexQOp)
}

var setIndexQOp = helpers.NewArgOP(&helpers.ArgOP{
	Prefixed: helpers.SinglePrefixed(helpers.UIntPrefix(0x6f7, 12)),
	ArgBits:  4,
	Name: func(args uint64) string {
		return fmt.Sprintf("%d SETINDEXQ", uint8(args))
	},
	Action: func(state *vm.State, args uint64) error {
		if state.Stack.Len() < 2 {
			return vmerr.Error(vmerr.CodeStackUnderflow)
		}

		return execSetIndexQuiet(state, int(uint8(args)))
	},
})

func SETINDEXQ(n uint8) vm.OP {
	return vm.Bind(setIndexQOp, uint64(n))
}

func execSetIndexQuiet(state *vm.State, idx int) error {
	val, err := state.Stack.PopAny()
	if err != nil {
		return err
	}
	tup, err := state.Stack.PopMaybeTupleRange(255)
	if err != nil {
		return err
	}
	if idx < 0 || idx >= 255 {
		return vmerr.Error(vmerr.CodeRangeCheck, "tuple index out of range")
	}

	if idx >= tup.Len() && val == nil {
		return state.Stack.PushMaybeTuple(tup)
	}
	if err = state.ConsumeTupleGasLen(max(tup.Len(), idx+1)); err != nil {
		return err
	}

	next := tup.Copy()
	if err = next.SetExtend(idx, val); err != nil {
		return err
	}
	return state.Stack.PushTuple(next)
}
