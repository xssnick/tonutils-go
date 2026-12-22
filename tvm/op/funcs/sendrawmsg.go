package funcs

import (
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/op/helpers"
	"github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

func init() {
	vm.List = append(vm.List, func() vm.OP { return SENDRAWMSG() })
}

func SENDRAWMSG() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			if state.Stack.Len() < 2 {
				return vmerr.Error(vmerr.CodeStackUnderflow)
			}

			i0, err := state.Stack.PopIntRangeInt64(0, 255)
			if err != nil {
				return err
			}

			c1, err := state.Stack.PopCell()
			if err != nil {
				return err
			}

			// the cell-create charge happens before the cell is actually
			// built, so a failure past that point still costs it
			if err = state.Cells.RegisterCellCreate(); err != nil {
				return err
			}
			prev := state.Reg.D[1]
			var b cell.Builder
			var res *cell.Cell
			if err = b.StoreRefUncheckedDepth(prev); err == nil {
				if err = storeSendAction(&b, uint8(i0), c1); err == nil {
					res, err = b.EndCellSpecial(false)
				}
			}
			if err != nil {
				// Preserve the public error details on invalid references.
				res, err = tlb.ToCell(tlb.OutList{Prev: prev, Out: tlb.ActionSendMsg{Mode: uint8(i0), Msg: c1}})
				if err != nil {
					return vmerr.Error(vmerr.CodeCellOverflow, "cannot serialize raw output message into an output action cell; "+err.Error())
				}
			}
			state.Reg.D[1] = res
			return nil
		},
		Name:      "SENDRAWMSG",
		BitPrefix: helpers.BytesPrefix(0xFB, 0x00),
	}
}

func storeSendAction(b *cell.Builder, mode uint8, msg *cell.Cell) error {
	if err := b.StoreUInt(0x0ec3c86d00|uint64(mode), 40); err != nil {
		return err
	}
	return b.StoreRefUncheckedDepth(msg)
}
