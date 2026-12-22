package exec

import (
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/op/helpers"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

func init() {
	vm.List = append(vm.List, func() vm.OP { return CALLREF(nil) })
	vm.List = append(vm.List, func() vm.OP { return JMPREF(nil) })
	vm.List = append(vm.List, func() vm.OP { return JMPREFDATA(nil) })
	vm.List = append(vm.List, func() vm.OP { return IFREF(nil) })
	vm.List = append(vm.List, func() vm.OP { return IFNOTREF(nil) })
	vm.List = append(vm.List, func() vm.OP { return IFJMPREF(nil) })
	vm.List = append(vm.List, func() vm.OP { return IFNOTJMPREF(nil) })
	vm.List = append(vm.List, func() vm.OP { return IFREFELSE(nil) })
	vm.List = append(vm.List, func() vm.OP { return IFELSEREF(nil) })
	vm.List = append(vm.List, func() vm.OP { return IFREFELSEREF(nil, nil) })
}

func CALLREF(code *cell.Cell) vm.OP {
	return singleRefOp("CALLREF", helpers.BytesPrefix(0xDB, 0x3C), code, callCodeCell)
}

func JMPREF(code *cell.Cell) vm.OP {
	return singleRefOp("JMPREF", helpers.BytesPrefix(0xDB, 0x3D), code, jumpToCodeCell)
}

func JMPREFDATA(code *cell.Cell) vm.OP {
	return singleRefOp("JMPREFDATA", helpers.BytesPrefix(0xDB, 0x3E), code, func(state *vm.State, ref *cell.Cell, trace *cell.Trace) error {
		var target cell.Slice
		if err := state.Cells.BeginParseIntoWithTrace(ref, trace, &target); err != nil {
			return err
		}
		if err := pushCurrentCode(state); err != nil {
			return err
		}
		return state.JumpToCode(&target, state.CP)
	})
}

func IFREF(code *cell.Cell) vm.OP {
	return singleRefOp("IFREF", helpers.BytesPrefix(0xE3, 0x00), code, func(state *vm.State, ref *cell.Cell, trace *cell.Trace) error {
		cond, err := state.Stack.PopBool()
		if err != nil {
			return err
		}
		if cond {
			return callCodeCell(state, ref, trace)
		}
		return nil
	})
}

func IFNOTREF(code *cell.Cell) vm.OP {
	return singleRefOp("IFNOTREF", helpers.BytesPrefix(0xE3, 0x01), code, func(state *vm.State, ref *cell.Cell, trace *cell.Trace) error {
		cond, err := state.Stack.PopBool()
		if err != nil {
			return err
		}
		if !cond {
			return callCodeCell(state, ref, trace)
		}
		return nil
	})
}

func IFJMPREF(code *cell.Cell) vm.OP {
	return singleRefOp("IFJMPREF", helpers.BytesPrefix(0xE3, 0x02), code, func(state *vm.State, ref *cell.Cell, trace *cell.Trace) error {
		cond, err := state.Stack.PopBool()
		if err != nil {
			return err
		}
		if cond {
			return jumpToCodeCell(state, ref, trace)
		}
		return nil
	})
}

func IFNOTJMPREF(code *cell.Cell) vm.OP {
	return singleRefOp("IFNOTJMPREF", helpers.BytesPrefix(0xE3, 0x03), code, func(state *vm.State, ref *cell.Cell, trace *cell.Trace) error {
		cond, err := state.Stack.PopBool()
		if err != nil {
			return err
		}
		if !cond {
			return jumpToCodeCell(state, ref, trace)
		}
		return nil
	})
}

func IFREFELSE(code *cell.Cell) vm.OP {
	return singleRefOp("IFREFELSE", helpers.BytesPrefix(0xE3, 0x0D), code, func(state *vm.State, ref *cell.Cell, trace *cell.Trace) error {
		if err := checkStackDepth(state, 2); err != nil {
			return err
		}

		cont, err := state.Stack.PopContinuation()
		if err != nil {
			return err
		}
		cond, err := state.Stack.PopBool()
		if err != nil {
			return err
		}
		if cond {
			return callCodeCell(state, ref, trace)
		}
		return state.Call(cont)
	})
}

func IFELSEREF(code *cell.Cell) vm.OP {
	return singleRefOp("IFELSEREF", helpers.BytesPrefix(0xE3, 0x0E), code, func(state *vm.State, ref *cell.Cell, trace *cell.Trace) error {
		if err := checkStackDepth(state, 2); err != nil {
			return err
		}

		cont, err := state.Stack.PopContinuation()
		if err != nil {
			return err
		}
		cond, err := state.Stack.PopBool()
		if err != nil {
			return err
		}
		if !cond {
			return callCodeCell(state, ref, trace)
		}
		return state.Call(cont)
	})
}

func IFREFELSEREF(codeTrue, codeFalse *cell.Cell) vm.OP {
	return bindRefCodeOp(newRefCodeOp("IFREFELSEREF", helpers.BytesPrefix(0xE3, 0x0F), 2, func(state *vm.State, refs []*cell.Cell, traces []*cell.Trace) error {
		cond, err := state.Stack.PopBool()
		if err != nil {
			return err
		}
		ref, trace := refs[1], traces[1]
		if cond {
			ref, trace = refs[0], traces[0]
		}
		return callCodeCell(state, ref, trace)
	}), codeTrue, codeFalse)
}
