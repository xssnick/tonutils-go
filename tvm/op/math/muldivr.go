package math

import (
	"github.com/xssnick/tonutils-go/tvm/op/helpers"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

func init() {
	vm.List = append(vm.List, func() vm.OP { return MULDIVR() })
}

func MULDIVR() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action:    func(state *vm.State) error { return mulDiv(state, mulDivNearest) },
		Name:      "MULDIVR",
		BitPrefix: helpers.BytesPrefix(0xA9, 0x85),
	}
}
