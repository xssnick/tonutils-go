package math

import (
	"math/big"
	"math/bits"

	"github.com/xssnick/tonutils-go/internal/bigint"
	"github.com/xssnick/tonutils-go/tvm/op/helpers"
	"github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

func init() {
	vm.List = append(vm.List, func() vm.OP { return MULDIV() })
}

func MULDIV() *helpers.SimpleOP {
	return &helpers.SimpleOP{
		Action:    func(state *vm.State) error { return mulDiv(state, mulDivFloor) },
		Name:      "MULDIV",
		BitPrefix: helpers.BytesPrefix(0xA9, 0x84),
	}
}

type mulDivMode uint8

const (
	mulDivFloor mulDivMode = iota
	mulDivNearest
	mulDivCeil
)

func mulDiv(state *vm.State, mode mulDivMode) error {
	if err := checkStackDepth(state, 3); err != nil {
		return err
	}

	z, err := popIntRead(state)
	if err != nil {
		return err
	}
	y, err := popIntRead(state)
	if err != nil {
		return err
	}
	x, err := popIntRead(state)
	if err != nil {
		return err
	}

	if err = requireFiniteInts(z, y, x); err != nil {
		return err
	}

	if z.Sign() == 0 {
		return vmerr.Error(vmerr.CodeIntOverflow, "division by zero")
	}

	// Unsigned operands still need the exact 128-bit product. Div64
	// requires high < divisor. A wider or signed quotient uses big.Int.
	if x.IsUint64() && y.IsUint64() && z.IsUint64() {
		hi, lo := bits.Mul64(x.Uint64(), y.Uint64())
		den := z.Uint64()
		if hi < den {
			q, r := bits.Div64(hi, lo, den)
			// r >= den-r tests 2*r >= den without overflowing.
			up := mode == mulDivCeil && r != 0 || mode == mulDivNearest && r >= den-r
			if !up {
				return state.Stack.PushOwnedInt(bigint.FromUint64(q))
			}
			if q != ^uint64(0) {
				return state.Stack.PushOwnedInt(bigint.FromUint64(q + 1))
			}
		}
	}

	product := new(big.Int).Mul(x, y)
	var q *big.Int
	switch mode {
	case mulDivCeil:
		q = helpers.DivCeil(product, z)
	case mulDivNearest:
		q = helpers.DivRound(product, z)
	default:
		q, _ = helpers.DivFloor(product, z)
	}
	return state.Stack.PushOwnedInt(q)
}
