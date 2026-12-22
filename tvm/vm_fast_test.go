package tvm

import (
	"bytes"
	"crypto/ed25519"
	"fmt"
	"math/big"
	"sync"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/op/helpers"
	"github.com/xssnick/tonutils-go/tvm/tuple"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

func (dispatch *opcodeDispatch) addPrefix(prefix *cell.Slice, op *dispatchEntry) {
	bits := prefix.BitsLeft()
	dispatch.addBits(prefix.MustPreloadSlice(bits), bits, op, nil)
}

// Verify every index against a fresh bit-by-bit descent. The short table
// drops leaf nodes, but must keep any continuation of a 16-bit prefix.
func TestOpcodeDispatchRanges(t *testing.T) {
	machine := NewTVM()
	seen := map[*opcodeDispatch]bool{}
	for v := 0; v <= vm.MaxSupportedGlobalVersion; v++ {
		d := machine.dispatchForVersion(v)
		if seen[d] {
			continue
		}
		seen[d] = true
		for word, idx := range d.index {
			node := d.root
			var matched *dispatchEntry
			for bit := opcodeDispatchIndexBits - 1; bit >= 0; bit-- {
				node = node.next[(word>>bit)&1]
				if node == nil {
					break
				}
				if node.op != nil {
					matched = node.op
				}
			}
			if node != nil && node.next[0] == nil && node.next[1] == nil {
				node = nil
			}
			if p := d.prefixes[idx]; p.matched != matched || p.node != node {
				t.Fatalf("v%d: wrong index at %04x", v, word)
			}
		}
	}
}

func TestOpcodeDispatchSnapshot(t *testing.T) {
	// A privately registered prefix must survive changes to the caller's
	// slice after construction, including first use of an old version.
	raw := []byte{0x91}
	op := &helpers.SimpleOP{Name: "extension", BitPrefix: helpers.BitPrefix{Data: raw, Bits: 8}}
	later := &helpers.SimpleOP{Name: "later", BitPrefix: helpers.BytesPrefix(0x92), MinVersion: 5}
	registry := []vm.ArgOP{op, later}
	machine := &TVM{dispatches: buildOpcodeDispatches(nil, registry)}
	old, current := machine.dispatches[0], machine.dispatches[5]
	if old != machine.dispatches[4] || current != machine.dispatches[vm.MaxSupportedGlobalVersion] || old == current {
		t.Fatal("versions did not share exactly the unchanged opcode tables")
	}
	if old.index != nil || current.index == nil {
		t.Fatal("only the current opcode table should be constructed eagerly")
	}

	raw[0] = 0xff
	registry[0] = later
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			v := i % (vm.MaxSupportedGlobalVersion + 1)
			d := machine.dispatchForVersion(v)
			a := matchOpcode(d, cell.BeginCell().MustStoreUInt(0x91, 8).EndCell().MustBeginParse())
			b := matchOpcode(d, cell.BeginCell().MustStoreUInt(0x92, 8).EndCell().MustBeginParse())
			if a == nil || a.arg != op || (v < 5 && b != nil) || (v >= 5 && (b == nil || b.arg != later)) {
				t.Errorf("wrong opcode snapshot in v%d", v)
			}
		})
	}
	wg.Wait()
	if old.index == nil || old.registry != nil {
		t.Fatal("historical dispatch did not finish initialization")
	}
}

type fastResult struct {
	exit          int64
	err           string
	steps         uint64
	gas           vm.Gas
	stack         string
	cursor        cell.Hash
	data, actions cell.Hash
	committed     bool
}

func checkFastExecution(t testing.TB, machine *TVM, version int, code *cell.Cell, offset uint, gas int64) {
	t.Helper()
	run := func(traced bool) fastResult {
		state := vm.NewExecutionState(version, vm.GasWithLimit(gas), nil, tuple.Tuple{}, vm.NewStack())
		cursor := code.MustBeginParse()
		if err := cursor.SkipBits(offset); err != nil {
			t.Fatal(err)
		}
		state.PrepareExecution(cursor)
		defer state.Cells.FinishExecution()
		if traced {
			state.TraceHook = func(vm.TraceStep) {}
		}
		exit, err := machine.runState(state)
		result := fastResult{
			exit: exit, err: fmt.Sprint(err), steps: state.Steps, gas: state.Gas, stack: state.Stack.String(),
			cursor: state.CurrentCode.WithoutTrace().MustToCell().HashKey(), committed: state.Committed.Committed,
		}
		if state.Committed.Data != nil {
			result.data = state.Committed.Data.HashKey()
		}
		if state.Committed.Actions != nil {
			result.actions = state.Committed.Actions.HashKey()
		}
		// Stack.String prints only the dynamic type of a continuation.
		for i := range state.Stack.Len() {
			v, err := state.Stack.Get(i)
			if err != nil {
				t.Fatal(err)
			}
			if c, ok := v.(*vm.OrdinaryContinuation); ok {
				result.stack += fmt.Sprintf("s%d cp=%d args=%d code=%x", i, c.Data.CP, c.Data.NumArgs, c.Code.WithoutTrace().MustToCell().HashKey())
			}
		}
		return result
	}
	// Tracing requires ordinary per-instruction decoding and materialization.
	if got, want := run(false), run(true); got != want {
		t.Fatalf("v%d offset=%d gas=%d code=%s\nfast: %+v\ntraced: %+v", version, offset, gas, code.Dump(), got, want)
	}
}

func TestFastInstructionBoundaries(t *testing.T) {
	machine := NewTVM()
	for _, program := range [][]byte{
		{0x71, 0x71, 0x21, 0xba},
		{0x70, 0x71, 0x21, 0xba},
		{0x6d, 0x71, 0x21, 0xba},
		{0x71, 0x22, 0xba},
		{0x71, 0x20, 0xba},
		{0x80, 0x80, 0x81, 0xff, 0x80, 0x21, 0xba},
		{0x91, 0x71, 0xd8, 0x72},
		{0x91, 0x71, 0xd9, 0x72},
		{0x70, 0x91, 0x71, 0xde, 0x74}, // false IF
		{0x7f, 0x91, 0x72, 0xdf, 0x74},
		{0x71, 0x91, 0x72, 0xe0, 0x74},
		{0x70, 0x91, 0x72, 0xe1, 0x74},
		{0x71, 0x91, 0x72, 0x91, 0x73, 0xe2, 0x74},
		{0x70, 0x90, 0x8e, 0x01, 0x7b, 0xe2, 0x74},
		{0x71, 0x94, 0x71, 0x91, 0x75, 0xde, 0xde, 0x74},
		{0x91, 0x71, 0xde},             // missing condition
		{0x6d, 0x91, 0x71, 0xde},       // non-integer condition
		{0x71, 0x8e, 0x81, 0x7b, 0xdf}, // missing reference
		{0x71, 0x8e, 0x04, 0x70, 0x76}, // short continuation
		{0x70, 0x71, 0x20, 0x21, 0x01, 0x12, 0x30, 0x32, 0x5b},
		{0x80, 0x80, 0x80, 0x7f, 0x81, 0x80, 0, 0x81, 0x7f, 0xff},
	} {
		bits := uint(len(program) * 8)
		code := cell.BeginCell().MustStoreSlice(program, bits).EndCell()
		for _, v := range []int{3, 4, vm.MaxSupportedGlobalVersion} {
			for _, limit := range []int64{1, 17, 18, 19, 25, 26, 33, 34, 35, 36, 37, 44, 53, 54, 55, 61, 62, 63, 71, 72, 73, 80, 81, 82, 88, 89, 500} {
				checkFastExecution(t, machine, v, code, 0, limit)
			}
		}
		for n := uint(1); n <= bits; n++ {
			offset := n % 8
			code := cell.BeginCell().MustStoreUInt(0, offset).MustStoreSlice(program, n).EndCell()
			checkFastExecution(t, machine, vm.MaxSupportedGlobalVersion, code, offset, 500)
		}
	}
	for i := 0; i < 16; i++ {
		code := cell.BeginCell().MustStoreUInt(uint64(0x70+i), 8).EndCell()
		checkFastExecution(t, machine, vm.MaxSupportedGlobalVersion, code, 0, 150)
	}
	for _, condition := range []uint64{0, 1} {
		// BIG with one ref, followed by another PUSHCONT and IFELSE.
		code := cell.BeginCell().MustStoreUInt(0x70+condition, 8).MustStoreUInt(0x8e80, 16).
			MustStoreRef(cell.BeginCell().MustStoreUInt(0x72, 8).EndCell()).
			MustStoreUInt(0x9173e274, 32).EndCell()
		checkFastExecution(t, machine, vm.MaxSupportedGlobalVersion, code, 0, 500)
	}
}

func TestFastInstructionLongInt(t *testing.T) {
	m := NewTVM()
	for count := uint(0); count <= 6; count++ {
		width := 19 + count*8
		for off := uint(0); off < 8; off++ {
			for _, bit := range []uint64{0, 1} {
				b := cell.BeginCell().MustStoreUInt(0, off).MustStoreUInt(0x82, 8).MustStoreUInt(uint64(count), 5)
				b.MustStoreUInt(bit, 1).MustStoreUInt(0x15, 6).MustStoreUInt(0x36, width-7)
				cl := b.MustStoreUInt(0x72, 8).EndCell()
				for _, limit := range []int64{22, 23, 24, 40, 41, 500} {
					checkFastExecution(t, m, vm.MaxSupportedGlobalVersion, cl, off, limit)
				}
			}
		}
	}
}

func TestShortStackOperations(t *testing.T) {
	machine := NewTVM()
	for word := range 64 {
		for _, n := range []int{0, 1, 3, 16} {
			b := cell.BeginCell()
			for i := range n {
				b.MustStoreUInt(uint64(0x70+i), 8)
			}
			b.MustStoreUInt(uint64(word), 8).MustStoreUInt(0x79, 8)
			code := b.EndCell()
			checkFastExecution(t, machine, vm.MaxSupportedGlobalVersion, code, 0, 500)
			checkFastExecution(t, machine, vm.MaxSupportedGlobalVersion, code, 0, int64(18*n+17))
		}
	}
}

func TestFastInstructionReferenceBranches(t *testing.T) {
	m := NewTVM()
	ref := cell.BeginCell().MustStoreUInt(0x74, 8).EndCell()
	for _, op := range []uint64{0xe30d, 0xe30e} {
		for _, condition := range []uint64{0x6d, 0x70, 0x71} {
			for _, hasRef := range []bool{false, true} {
				b := cell.BeginCell().MustStoreUInt(condition, 8).MustStoreUInt(0x9173, 16).MustStoreUInt(op, 16).MustStoreUInt(0x75, 8)
				if hasRef {
					b.MustStoreRef(ref)
				}
				code := b.EndCell()
				for _, gas := range []int64{35, 36, 37, 61, 62, 63, 161, 162, 163, 500} {
					checkFastExecution(t, m, vm.MaxSupportedGlobalVersion, code, 0, gas)
				}
			}
		}
	}
}

func TestShortStackComparisons(t *testing.T) {
	m := NewTVM()
	for _, pref := range [][]byte{{}, {0x6d}, {0x70}, {0x7f}, {0x71}, {0x80, 0x82}, {0x80, 0x7f}, {0x81, 0, 0x95}, {0x83, 64}, {0x85, 64}} {
		for _, op := range []byte{0xc0, 0xc1, 0xc2, 0xc3} {
			for _, imm := range []byte{0, 1, 0x7f, 0x80, 0xff} {
				prog := append(append([]byte(nil), pref...), 0x20, op, imm)
				c := cell.BeginCell().MustStoreSlice(prog, uint(8*len(prog))).EndCell()
				for _, limit := range []int64{17, 18, 35, 36, 43, 44, 61, 62, 69, 70, 200} {
					checkFastExecution(t, m, vm.MaxSupportedGlobalVersion, c, 0, limit)
				}
			}
		}
	}
}

func TestFastInstructionSingleReference(t *testing.T) {
	m := NewTVM()
	ref := cell.BeginCell().MustStoreUInt(0x74, 8).EndCell()
	for _, op := range []uint64{0xdb3c, 0xdb3d, 0xdb3e, 0xe300, 0xe301, 0xe302, 0xe303, 0xe30d, 0xe30e} {
		for _, condition := range []uint64{0x6d, 0x70, 0x71} {
			for _, hasRef := range []bool{false, true} {
				b := cell.BeginCell().MustStoreUInt(1, 1).MustStoreUInt(condition, 8).MustStoreUInt(op, 16).MustStoreUInt(0x75, 8)
				if hasRef {
					b.MustStoreRef(ref)
				}
				code := b.EndCell()
				for _, gas := range []int64{43, 44, 45, 143, 144, 145, 220, 500} {
					checkFastExecution(t, m, vm.MaxSupportedGlobalVersion, code, 1, gas)
				}
			}
		}
	}
}

func TestFastInstructionSliceLiteral(t *testing.T) {
	m := NewTVM()
	ref := cell.BeginCell().MustStoreUInt(0x74, 8).EndCell()
	for n := range 32 {
		for _, truncated := range []bool{false, true} {
			bits := uint((n&7)*8 + 2)
			if truncated {
				bits--
			}
			b := cell.BeginCell().MustStoreUInt(1, 1).MustStoreUInt(0xc8, 8).MustStoreUInt(0xcf80>>7, 9).MustStoreUInt(uint64(n), 5).MustStoreUInt(1, bits)
			for range n >> 3 {
				b.MustStoreRef(ref)
			}
			if !truncated {
				b.MustStoreUInt(0xc9, 8)
			}
			code := b.EndCell()
			for _, gas := range []int64{41, 42, 43, 59, 60, 61, 559, 560, 561, 1000} {
				checkFastExecution(t, m, vm.MaxSupportedGlobalVersion, code, 1, gas)
			}
		}
	}
}

func TestOpcodeDispatchPrivateExtension(t *testing.T) {
	// The first byte normally dispatches straight to DUP on the built-in
	// table. A longer private prefix must take precedence in an extended VM.
	extension := &helpers.SimpleOP{
		Name:         "extension",
		BitPrefix:    helpers.BytesPrefix(0x20, 0xaa),
		BaseGasPrice: 3,
		MinVersion:   4,
		Action:       func(s *vm.State) error { return s.Stack.PushSmallInt(42) },
	}
	registry := append([]vm.OPGetter(nil), frozenOpcodeRegistry...)
	private := newTVM(append(registry, func() vm.OP { return extension }), frozenOpcodeRegistry)
	shared := NewTVM()
	code := extension.Serialize().EndCell()
	for _, version := range []int{3, 4, vm.MaxSupportedGlobalVersion} {
		d := private.dispatchForVersion(version)
		if d.builtin || d == shared.dispatchForVersion(version) {
			t.Fatalf("v%d: private extension reused the built-in table", version)
		}
		entry := matchOpcode(d, code.MustBeginParse())
		if entry == nil || (entry.arg == extension) != (version >= 4) {
			t.Fatalf("v%d: unexpected extension lookup", version)
		}
		if version < 4 {
			continue
		}
		for _, traced := range []bool{false, true} {
			state := vm.NewExecutionState(version, vm.GasWithLimit(100), nil, tuple.Tuple{}, vm.NewStack())
			state.PrepareExecution(code.MustBeginParse())
			if traced {
				state.TraceHook = func(vm.TraceStep) {}
			}
			exit, err := private.runState(state)
			state.Cells.FinishExecution()
			if err != nil || exit != 0 || state.Steps != 2 || state.Gas.Used() != vm.InstructionBaseGasPrice+16+extension.BaseGasPrice+vm.ImplicitRetGasPrice {
				t.Fatalf("v%d traced=%t: exit=%d err=%v gas=%d steps=%d", version, traced, exit, err, state.Gas.Used(), state.Steps)
			}
			if got, err := state.Stack.PopIntFinite(); err != nil || got.Int64() != 42 {
				t.Fatalf("v%d traced=%t: unexpected extension result %v err=%v", version, traced, got, err)
			}
		}
	}
}

func TestFastInstructionConsumesOneOpcode(t *testing.T) {
	d := NewTVM().dispatchForVersion(vm.MaxSupportedGlobalVersion)
	for _, tc := range []struct {
		program  []byte
		consumed uint
	}{
		{[]byte{0x71, 0x21, 0xba}, 8},  // PUSHINT, PUSH, EQUAL
		{[]byte{0x20, 0xc0, 0x01}, 8},  // PUSH, EQINT
		{[]byte{0x91, 0x72, 0xd8}, 16}, // PUSHCONT, EXECUTE
		{[]byte{0x90, 0x90, 0xe2}, 8},  // PUSHCONT, PUSHCONT, IFELSE
	} {
		state := vm.NewExecutionState(vm.MaxSupportedGlobalVersion, vm.GasWithLimit(100), nil, tuple.Tuple{}, vm.NewStack())
		if err := state.Stack.PushSmallInt(1); err != nil {
			t.Fatal(err)
		}
		bits := uint(len(tc.program) * 8)
		state.PrepareExecution(cell.BeginCell().MustStoreSlice(tc.program, bits).EndCell().MustBeginParse())
		word := state.CurrentCode.PreloadUInt16Padded()
		var err error
		if tc.program[0] == 0x20 {
			err = executeShortStack(state, 0x20)
		} else {
			err = executeVariable(state, matchOpcode(d, state.CurrentCode), word)
		}
		state.Cells.FinishExecution()
		if err != nil || state.CurrentCode.BitsLeft() != bits-tc.consumed || state.Gas.Used() != vm.InstructionBaseGasPrice+8 || state.Steps != 0 || state.Stack.Len() != 2 {
			t.Fatalf("program %x: remaining=%d gas=%d steps=%d stack=%s err=%v", tc.program, state.CurrentCode.BitsLeft(), state.Gas.Used(), state.Steps, state.Stack, err)
		}
	}
}

func TestExecutionCellLoadSnapshot(t *testing.T) {
	m := NewTVM()
	target := cell.BeginCell().MustStoreUInt(0x71, 8).EndCell()
	code := cell.BeginCell().MustStoreUInt(0xdb3c, 16).MustStoreRef(target).EndCell()
	for _, retain := range []bool{false, true} {
		state := vm.NewExecutionState(vm.MaxSupportedGlobalVersion, vm.GasWithLimit(500), nil, tuple.Tuple{}, vm.NewStack())
		res, err := m.executeState(state, code, nil, executeOptions{retainCellLoads: retain, maxVMDataDepth: vm.MaxDataDepth})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("CALLREF failed: %v, result %v", err, res)
		}
		state.Cells = vm.CellManager{}
		key := target.HashKey()
		if res.loadedCells.Contains(key) != retain {
			t.Fatalf("snapshot after execution, retain=%t", retain)
		}
		key[31] ^= 1
		if res.loadedCells.Contains(key) {
			t.Fatal("matched a partial hash")
		}
	}
}

func TestWithEd25519PublicKey(t *testing.T) {
	base := NewTVM()
	if machine, err := base.WithEd25519PublicKey([]byte{1}); err == nil || machine != nil {
		t.Fatal("invalid public key was accepted")
	}

	a := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, ed25519.SeedSize))
	b := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, ed25519.SeedSize))
	key := a.Public().(ed25519.PublicKey)
	first, err := base.WithEd25519PublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	clear(key)
	second, err := first.WithEd25519PublicKey(b.Public().(ed25519.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	if first == base || first == second || base.ed25519Key != nil || first.ed25519Key == nil || second.ed25519Key == nil || first.ed25519Key == second.ed25519Key {
		t.Fatal("preparing a key should return an independent machine")
	}

	code := cell.BeginCell().MustStoreUInt(0xf910, 16).EndCell() // CHKSIGNU
	message := bytes.Repeat([]byte{0x32}, 32)
	for _, private := range []ed25519.PrivateKey{a, b} {
		pub := private.Public().(ed25519.PublicKey)
		sig := ed25519.Sign(private, message)
		for _, valid := range []bool{true, false} {
			if !valid {
				sig[0] ^= 1
			}
			var gas vm.Gas
			for _, machine := range []*TVM{base, first, second} {
				stack := vm.NewStack()
				if err = stack.PushInt(new(big.Int).SetBytes(message)); err != nil {
					t.Fatal(err)
				}
				if err = stack.PushSlice(cell.BeginCell().MustStoreSlice(sig, 512).ToSlice()); err != nil {
					t.Fatal(err)
				}
				if err = stack.PushInt(new(big.Int).SetBytes(pub)); err != nil {
					t.Fatal(err)
				}
				state := vm.NewExecutionState(vm.MaxSupportedGlobalVersion, vm.NewGas(), nil, tuple.Tuple{}, stack)
				result, err := machine.executeState(state, code, nil, executeOptions{maxVMDataDepth: vm.MaxDataDepth})
				if err != nil || result.ExitCode != 0 || state.Ed25519Key != machine.ed25519Key || state.SignatureCheckCounter != 1 {
					t.Fatalf("signature execution failed: %v, result %v", err, result)
				}
				if ok, err := result.Stack.PopBool(); err != nil || ok != valid {
					t.Fatalf("signature verification=%t err=%v, want %t", ok, err, valid)
				}
				if machine == base {
					gas = result.Gas
				} else if gas != result.Gas {
					t.Fatalf("gas after preparation: %+v want %+v", result.Gas, gas)
				}
			}
		}
	}
}

func TestOpcodeExtensionBeforeSharedRegistrySnapshot(t *testing.T) {
	if NewTVM().dispatchForVersion(vm.MaxSupportedGlobalVersion).stackExtension {
		t.Fatal("standard short stack instructions lost the direct path")
	}
	for _, prefix := range []helpers.BitPrefix{
		helpers.BytesPrefix(0x20, 0xaa), helpers.BytesPrefix(0x20), helpers.BytesPrefix(0x23), helpers.UIntPrefix(0x1b, 7),
	} {
		extension := &helpers.SimpleOP{
			Name: "extension", BitPrefix: prefix,
			Action: func(s *vm.State) error { return s.Stack.PushSmallInt(42) },
		}
		args := append([]vm.ArgOP(nil), frozenArgRegistry...)
		m := &TVM{dispatches: buildOpcodeDispatches(frozenOpcodeRegistry, append(args, extension))}
		d := m.dispatchForVersion(vm.MaxSupportedGlobalVersion)
		d.builtin = true
		if !d.stackExtension {
			t.Fatalf("short stack extension not detected: %x/%d", prefix.Data, prefix.Bits)
		}
		checkFastExecution(t, m, vm.MaxSupportedGlobalVersion, extension.Serialize().EndCell(), 0, 100)
	}
}
