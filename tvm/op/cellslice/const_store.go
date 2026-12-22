package cellslice

import (
	"fmt"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/op/helpers"
	"github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

func init() {
	empty := cell.BeginCell().ToSlice()
	vm.List = append(vm.List,
		func() vm.OP { return ENDCST() },
		func() vm.OP { return STREFCONST(nil) },
		func() vm.OP { return &OpSTSLICECONST{value: *empty} },
		func() vm.OP { return BREMBITS() },
		func() vm.OP { return BREMREFS() },
		func() vm.OP { return BREMBITREFS() },
	)
}

type OpSTREFCONST struct {
	refs    [2]*cell.Cell
	refsNum int
}

func STREFCONST(ref *cell.Cell) *OpSTREFCONST {
	return &OpSTREFCONST{
		refs:    [2]*cell.Cell{ref},
		refsNum: 1,
	}
}

func STREF2CONST(first, second *cell.Cell) *OpSTREFCONST {
	return &OpSTREFCONST{
		refs:    [2]*cell.Cell{first, second},
		refsNum: 2,
	}
}

// constant prefixes, computed once instead of on every use
var (
	stRefConstPrefix   = helpers.UIntPrefix(0xCF20>>1, 15)
	stSliceConstPrefix = helpers.UIntPrefix(0xCF80>>7, 9)
)

func (op *OpSTREFCONST) GetPrefixes() []*cell.Slice {
	return helpers.PrefixSlices(stRefConstPrefix)
}

func (op *OpSTREFCONST) Deserialize(code *cell.Slice) error {
	if _, err := code.LoadUInt(15); err != nil {
		return err
	}
	v, err := code.LoadUInt(1)
	if err != nil {
		return err
	}
	count := int(v) + 1
	var refs [2]*cell.Cell
	for i := 0; i < count; i++ {
		ref, err := code.PeekRefCell()
		if err != nil {
			return vmerr.Error(vmerr.CodeInvalidOpcode, "no references left for a STREFCONST instruction")
		}
		if err = code.SkipBitsAndRefs(0, 1); err != nil {
			return vmerr.Error(vmerr.CodeInvalidOpcode, "no references left for a STREFCONST instruction")
		}
		refs[i] = ref
	}
	op.refs = refs
	op.refsNum = count
	return nil
}

func (op *OpSTREFCONST) Serialize() *cell.Builder {
	if op.refsNum == 0 || op.refsNum > len(op.refs) {
		panic("STREFCONST expects 1 or 2 references")
	}
	b := cell.BeginCell().
		MustStoreUInt(0xCF20>>1, 15).
		MustStoreUInt(uint64(op.refsNum-1), 1)
	for i := 0; i < op.refsNum; i++ {
		b.MustStoreRef(op.refs[i])
	}
	return b
}

func (op *OpSTREFCONST) SerializeText() string {
	if op.refsNum == 2 {
		return "STREF2CONST"
	}
	return "STREFCONST"
}

func (op *OpSTREFCONST) InstructionBits() int64 {
	return 16
}

func (op *OpSTREFCONST) Interpret(state *vm.State) error {
	builder, err := state.Stack.PopBuilder()
	if err != nil {
		return err
	}
	if !builder.CanExtendBy(0, uint(op.refsNum)) {
		return vmerr.Error(vmerr.CodeCellOverflow)
	}
	for i := 0; i < op.refsNum; i++ {
		if err = builder.StoreRefUncheckedDepth(op.refs[i]); err != nil {
			return vmerr.Error(vmerr.CodeCellOverflow)
		}
	}
	return state.Stack.PushOwnedBuilder(builder)
}

type OpSTSLICECONST struct {
	value cell.Slice
}

func STSLICECONST(value *cell.Slice) *OpSTSLICECONST {
	if value == nil {
		value = cell.BeginCell().ToSlice()
	}
	return &OpSTSLICECONST{value: *value}
}

func paddedConstStoreSliceBits(actual uint) uint {
	bits := actual + 1
	for bits%8 != 2 {
		bits++
	}
	return bits
}

func encodeConstStoreSlicePayload(value *cell.Slice, totalBits uint) *cell.Builder {
	b := value.ToBuilder()
	actual := value.BitsLeft()
	if totalBits <= actual {
		return b
	}
	b.MustStoreUInt(1, 1)
	if pad := totalBits - actual - 1; pad > 0 {
		b.MustStoreUInt(0, pad)
	}
	return b
}

func (op *OpSTSLICECONST) GetPrefixes() []*cell.Slice {
	return helpers.PrefixSlices(stSliceConstPrefix)
}

func (op *OpSTSLICECONST) Deserialize(code *cell.Slice) error {
	if _, err := code.LoadUInt(9); err != nil {
		return err
	}
	arg, err := code.LoadUInt(5)
	if err != nil {
		return vmerr.Error(vmerr.CodeInvalidOpcode, err.Error())
	}
	refs := int((arg >> 3) & 0x3)
	bits := uint((arg&0x7)*8 + 2)
	if err := code.FetchSubsliceInto(&op.value, bits, refs); err != nil {
		return vmerr.Error(vmerr.CodeInvalidOpcode, err.Error())
	}
	op.value.RemoveTrailing()
	return nil
}

func (op *OpSTSLICECONST) Serialize() *cell.Builder {
	value := op.value.Copy()
	totalBits := paddedConstStoreSliceBits(value.BitsLeft())
	if value.RefsNum() > 3 {
		panic("STSLICECONST supports at most 3 references")
	}
	if totalBits < 2 || totalBits > 58 {
		panic("STSLICECONST payload size is out of range")
	}
	arg := uint64((value.RefsNum() << 3) | int((totalBits-2)/8))
	return cell.BeginCell().
		MustStoreUInt(0xCF80>>7, 9).
		MustStoreUInt(arg, 5).
		MustStoreBuilder(encodeConstStoreSlicePayload(value, totalBits))
}

func (op *OpSTSLICECONST) SerializeText() string {
	return fmt.Sprintf("STSLICECONST %s", op.value.WithoutTrace().MustToCell().DumpBits())
}

func (op *OpSTSLICECONST) InstructionBits() int64 {
	return 14
}

func (op *OpSTSLICECONST) Interpret(state *vm.State) error {
	builder, err := state.Stack.PopBuilder()
	if err != nil {
		return err
	}
	if !builder.CanExtendBy(op.value.BitsLeft(), uint(op.value.RefsNum())) {
		return vmerr.Error(vmerr.CodeCellOverflow)
	}
	if err = builder.StoreSliceFromUncheckedDepth(&op.value); err != nil {
		return vmerr.Error(vmerr.CodeCellOverflow)
	}
	return state.Stack.PushOwnedBuilder(builder)
}

func ENDCST() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			if err := checkStackDepth(state, 2); err != nil {
				return err
			}

			src, err := state.Stack.PopBuilder()
			if err != nil {
				return err
			}
			dst, err := state.Stack.PopBuilder()
			if err != nil {
				return err
			}
			if !dst.CanExtendBy(0, 1) {
				return vmerr.Error(vmerr.CodeCellOverflow)
			}
			srcCell, err := endBuilderCell(src)
			if err != nil {
				return err
			}
			if err = dst.StoreRefUncheckedDepth(srcCell); err != nil {
				return vmerr.Error(vmerr.CodeCellOverflow)
			}
			return state.Stack.PushOwnedBuilder(dst)
		},
		Name:      "ENDCST",
		BitPrefix: helpers.BytesPrefix(0xCD),
	}
}

func BREMBITS() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			builder, err := state.Stack.PopBuilder()
			if err != nil {
				return err
			}
			return pushBuilderInt(state, int64(builder.BitsLeft()))
		},
		Name:      "BREMBITS",
		BitPrefix: helpers.BytesPrefix(0xCF, 0x35),
	}
}

func BREMREFS() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			builder, err := state.Stack.PopBuilder()
			if err != nil {
				return err
			}
			return pushBuilderInt(state, int64(builder.RefsLeft()))
		},
		Name:      "BREMREFS",
		BitPrefix: helpers.BytesPrefix(0xCF, 0x36),
	}
}

func BREMBITREFS() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action: func(state *vm.State) error {
			builder, err := state.Stack.PopBuilder()
			if err != nil {
				return err
			}
			if err = pushBuilderInt(state, int64(builder.BitsLeft())); err != nil {
				return err
			}
			return pushBuilderInt(state, int64(builder.RefsLeft()))
		},
		Name:      "BREMBITREFS",
		BitPrefix: helpers.BytesPrefix(0xCF, 0x37),
	}
}
