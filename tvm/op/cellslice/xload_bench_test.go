package cellslice

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

// XLOAD resolves its operand through State.ResolveLibraryCell on every call,
// so the ordinary-cell path is the one a contract pays for most often.
func BenchmarkXLOADOrdinary(b *testing.B) {
	for _, quiet := range []bool{false, true} {
		name, op := "XLOAD", XLOAD()
		if quiet {
			name, op = "XLOADQ", XLOADQ()
		}
		b.Run(name, func(b *testing.B) {
			ordinary := cell.BeginCell().MustStoreUInt(0xAB, 8).EndCell()
			st := &vm.State{
				Stack:         vm.NewStack(),
				Gas:           vm.NewGas(),
				GlobalVersion: vm.MaxSupportedGlobalVersion,
			}
			st.InitForExecution()

			b.ReportAllocs()
			for b.Loop() {
				if err := st.Stack.PushCell(ordinary); err != nil {
					b.Fatal(err)
				}
				if err := op.Interpret(st); err != nil {
					b.Fatal(err)
				}
				st.Stack.Clear()
			}
		})
	}
}
