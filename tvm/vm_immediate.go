package tvm

import (
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

// pushImmediate handles complete signed immediates that fit in int64.
// Truncated operands retain the general decoder's gas and cursor rules.
func pushImmediate(state *vm.State, word uint16) (bool, error) {
	code := state.CurrentCode
	var value int64
	var bits uint
	switch {
	case word>>12 == 7:
		value = int64(((word>>8)+5)&15) - 5
		bits = 8
	case word>>8 == 0x80:
		value = int64(int8(word))
		bits = 16
	case word>>8 == 0x81:
		raw, err := code.PreloadUInt(24)
		if err != nil {
			return false, nil
		}
		value = int64(int16(raw))
		bits = 24
	case word>>8 == 0x82:
		width := uint(19 + 8*(word>>3&31))
		if width > 64 || code.BitsLeft() < 13+width {
			return false, nil
		}
		// The variable-width form charges only the 13-bit header.
		_ = code.SkipFirst(13, 0)
		value, _ = code.LoadInt(width)
		bits = 13
	default:
		return false, nil
	}

	if bits != 13 && !code.SkipFirst(bits, 0) {
		return false, nil
	}

	if err := state.Gas.Consume(vm.InstructionBaseGasPrice + int64(bits)); err != nil {
		return true, err
	}
	if err := state.Cells.PendingError(); err != nil {
		return true, err
	}

	return true, state.Stack.PushSmallInt(value)
}

// pushContinuation decodes one complete SMALL or BIG PUSHCONT. Probe a
// private cursor so truncated input keeps the general decoder's semantics.
func pushContinuation(state *vm.State, word uint16) (bool, error) {
	var header, bits uint
	var refs int
	switch {
	case word>>12 == 9:
		header, bits = 8, uint(word>>8&15)*8
	case word>>9 == 0x47:
		header, bits, refs = 16, uint(word&127)*8, int(word>>7&3)
	default:
		return false, nil
	}

	cursor := *state.CurrentCode
	var body cell.Slice
	if !cursor.SkipFirst(header, 0) || cursor.FetchSubsliceInto(&body, bits, refs) != nil {
		return false, nil
	}
	*state.CurrentCode = cursor
	if err := state.Gas.Consume(vm.InstructionBaseGasPrice + int64(header)); err != nil {
		return true, err
	}
	if err := state.Cells.PendingError(); err != nil {
		return true, err
	}

	body.SetTrace(nil)
	return true, state.Stack.PushOwnedContinuation(vm.NewCodeContinuation(&body, state.CP))
}

// The short register operations occupy the first four nibbles of cp0.
// NOP and the two extended exchange encodings use the ordinary decoder.
func executeShortStack(state *vm.State, opcode int) error {
	_ = state.CurrentCode.SkipFirst(8, 0)
	if err := state.Gas.Consume(vm.InstructionBaseGasPrice + 8); err != nil {
		return err
	}
	if err := state.Cells.PendingError(); err != nil {
		return err
	}

	var err error
	switch opcode >> 4 {
	case 0, 1:
		err = state.Stack.Exchange(opcode>>4, opcode&15)
	case 2:
		err = state.Stack.PushAt(opcode & 15)
	case 3:
		err = state.Stack.PopSwapAt(opcode & 15)
	}
	if err != nil {
		return opcodeActionError(state, err)
	}

	return state.CheckGas()
}
