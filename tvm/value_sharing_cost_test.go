package tvm

import (
	"runtime"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/tuple"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

// runRawCodeAllocated returns the exit code of code and the bytes that its
// execution allocated.
func runRawCodeAllocated(t *testing.T, code *cell.Cell, gasLimit int64, values ...any) (int64, uint64) {
	t.Helper()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, res, err := runRawCodeWithGas(code, gasLimit, values...)
	runtime.ReadMemStats(&after)
	return exitCodeFromResult(res, err), after.TotalAlloc - before.TotalAlloc
}

func TestContinuationGraphIsShared(t *testing.T) {
	// Every step saves the previous continuation into both c0 and c1 of the
	// next one, so a copy that follows saved registers doubles on each step.
	const depth = 14
	code := cell.BeginCell().MustStoreUInt(0x90, 8) // PUSHCONT {}
	for range depth {
		code.MustStoreUInt(0x902101ED60ED61, 56) // PUSHCONT {}; OVER; SWAP; SETCONTCTR c0; SETCONTCTR c1
	}
	code.MustStoreUInt(0x30, 8) // DROP

	exitCode, allocated := runRawCodeAllocated(t, code.EndCell(), 100_000)
	if exitCode != 0 {
		t.Fatalf("exit code = %d, want 0", exitCode)
	}
	if limit := uint64(1 << 20); allocated > limit {
		t.Fatalf("execution allocated %d bytes, want at most %d", allocated, limit)
	}
}

func TestRunVMSharesTupleGraph(t *testing.T) {
	var graph any = cell.BeginCell().MustStoreUInt(1, 8).EndCell().MustBeginParse()
	for range 40 {
		entries := make([]any, 255)
		entries[0] = graph
		graph = tuple.NewTupleOwned(entries)
	}

	for _, tc := range []struct {
		name  string
		value any
		code  *cell.Cell
	}{
		{
			name:  "stack passed and returned",
			value: graph,
			code: cell.BeginCell().
				MustStoreUInt(0x98, 8).        // PUSHCONT of 8 bytes
				MustStoreUInt(0x20718B08, 32). // DUP; PUSHINT 1; PUSHSLICE x{}
				MustStoreUInt(0xDB40005B, 32). // RUNVM 0; 2DROP
				MustStoreUInt(0xEA, 8).        // AGAIN
				EndCell(),
		},
		{
			name:  "c7 read in child",
			value: tuple.NewTupleOwned([]any{nil, graph}),
			code: cell.BeginCell().
				MustStoreUInt(0x7089, 16). // PUSHINT 0; PUSHREFSLICE
				MustStoreRef(cell.BeginCell().
								MustStoreUInt(0x93F84130EA, 40). // PUSHCONT { GETGLOB 1; DROP }; AGAIN
								EndCell()).
				MustStoreUInt(0x22DB4010, 32). // PUSH s2; RUNVM 16
				EndCell(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exitCode, allocated := runRawCodeAllocated(t, tc.code, 100_000, tc.value)
			if exitCode != ^int64(vmerr.CodeOutOfGas) {
				t.Fatalf("exit code = %d, want out of gas", exitCode)
			}

			// Rebuilding the graph on every iteration takes hundreds of megabytes.
			if limit := uint64(8 << 20); allocated > limit {
				t.Fatalf("execution allocated %d bytes, want at most %d", allocated, limit)
			}
		})
	}
}
