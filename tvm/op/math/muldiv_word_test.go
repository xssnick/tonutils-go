package math

import (
	"math/big"
	"math/rand"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/op/helpers"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

func TestMulDivWordProduct(t *testing.T) {
	test := func(x, y, z *big.Int) {
		t.Helper()
		product := new(big.Int).Mul(x, y)
		floor, _ := helpers.DivFloor(product, z)
		cases := []struct {
			op   *helpers.SimpleOP
			want *big.Int
		}{
			{MULDIV(), floor}, {MULDIVR(), helpers.DivRound(product, z)}, {MULDIVC(), helpers.DivCeil(product, z)},
		}
		for _, c := range cases {
			state := &vm.State{Stack: vm.NewStack()}
			for _, in := range []*big.Int{x, y, z} {
				if err := state.Stack.PushInt(in); err != nil {
					t.Fatal(err)
				}
			}
			err := c.op.Interpret(state)
			if vm.NewStack().PushInt(c.want) != nil {
				if err == nil {
					t.Fatal("overflow accepted")
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := state.Stack.PopIntRead()
			if err != nil || got.Cmp(c.want) != 0 || state.Stack.Len() != 0 {
				t.Fatalf("%v %v %v %s: got %v want %v", x, y, z, c.op.Name, got, c.want)
			}
		}
	}
	rng := rand.New(rand.NewSource(43))
	u := func(v uint64) *big.Int { return new(big.Int).SetUint64(v) }
	limit := ^uint64(0)
	for _, x := range []uint64{0, 1, 2, 3, 1 << 31, 1 << 60, 1 << 63, limit - 3, limit - 1, limit} {
		for _, y := range []uint64{1, 2, 7, 9, limit - 1, limit} {
			for _, z := range []uint64{1, 2, 3, 8, 1 << 63, limit - 1, limit} {
				test(u(x), u(y), u(z))
			}
		}
	}
	// The rounded result needs bit 65 even though the truncated quotient fits.
	// (2^64-2)^2 / (2^64-3) = 2^64-1 + 1/(2^64-3).
	test(u(limit-1), u(limit-1), u(limit-2))
	for n := range 2048 {
		x, y, z := u(rng.Uint64()), u(rng.Uint64()), u(rng.Uint64()|1)
		if n&1 != 0 {
			x.Neg(x)
		}
		if n&2 != 0 {
			z.Neg(z)
		}
		if n%7 == 0 {
			y.Lsh(y, 130)
		}
		if n%11 == 0 {
			x.Lsh(x, 128)
		}
		test(x, y, z)
	}
}
