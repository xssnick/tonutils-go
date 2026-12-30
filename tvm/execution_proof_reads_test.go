package tvm

import (
	"fmt"
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	opcellslice "github.com/xssnick/tonutils-go/tvm/op/cellslice"
	opexec "github.com/xssnick/tonutils-go/tvm/op/exec"
	opfuncs "github.com/xssnick/tonutils-go/tvm/op/funcs"
	opstack "github.com/xssnick/tonutils-go/tvm/op/stack"
	"github.com/xssnick/tonutils-go/tvm/tuple"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

// Inline PUSHCONT code and the c7 balance carry no recording trace, so these
// reads are in the proof only if the machine reports them. A get method must
// give the same result on the proof as on the full account.
func TestExecutionProofCoversReadsWithoutARecordingTrace(t *testing.T) {
	target := cell.BeginCell().
		MustStoreUInt(0xDD, 8).
		MustStoreRef(cell.BeginCell().MustStoreUInt(0xEE, 8).EndCell()).
		EndCell()
	inline := func(ops ...*cell.Builder) *cell.Cell {
		body := codeFromBuilders(t, ops...)
		return codeFromBuilders(t, opstack.PUSHCONT(body).Serialize(), opexec.EXECUTE().Serialize())
	}
	readTarget := inline(opstack.PUSHREFSLICE(target.MustBeginParse()).Serialize(), opstack.DROP().Serialize())
	inChild := func(mode int) *cell.Cell {
		return codeFromBuilders(t,
			opstack.PUSHINT(big.NewInt(0)).Serialize(),
			opstack.PUSHREFSLICE(readTarget.MustBeginParse()).Serialize(),
			opexec.RUNVM(mode).Serialize(),
			opstack.DROP().Serialize(),
		)
	}

	tests := []struct {
		name string
		code *cell.Cell
	}{
		{"inline PUSHREFSLICE", readTarget},
		{"inline XLOAD", inline(
			opstack.PUSHREF(target).Serialize(),
			opcellslice.XLOAD().Serialize(),
			opstack.DROP().Serialize(),
		)},
		{"inline CDATASIZE", inline(
			opstack.PUSHREF(target).Serialize(),
			opstack.PUSHINT(big.NewInt(10)).Serialize(),
			opfuncs.CDATASIZE().Serialize(),
			opstack.DROP().Serialize(),
			opstack.DROP().Serialize(),
			opstack.DROP().Serialize(),
		)},
		{"RUNVM", inChild(0)},
		{"RUNVM with isolated gas", inChild(128)},
		{"GETEXTRABALANCE", codeFromBuilders(t,
			opstack.PUSHINT(big.NewInt(1000)).Serialize(),
			opfuncs.GETEXTRABALANCE().Serialize(),
			opstack.DROP().Serialize(),
		)},
	}
	for _, tt := range tests {
		for _, lazy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s lazy=%t", tt.name, lazy), func(t *testing.T) {
				root := executionProofReadsAccount(t, tt.code, lazy)

				full := runExecutionProofReads(t, root, root)
				if full.ExitCode != 0 {
					t.Fatalf("exit code = %d, want 0", full.ExitCode)
				}

				virtual, err := cell.UnwrapProofVirtualized(full.Proof, root.Hash())
				if err != nil {
					t.Fatal(err)
				}
				if replayed := runExecutionProofReads(t, virtual, nil); replayed.ExitCode != 0 {
					t.Fatalf("exit code on the proof = %d, want 0", replayed.ExitCode)
				}
			})
		}
	}
}

func executionProofReadsAccount(t *testing.T, code *cell.Cell, lazy bool) *cell.Cell {
	t.Helper()

	extra := cell.NewDict(32)
	for id := int64(0); id < 4000; id += 1000 {
		value := cell.BeginCell().MustStoreBigVarUInt(big.NewInt(5), 32).EndCell()
		if err := extra.SetIntKey(big.NewInt(id), value); err != nil {
			t.Fatal(err)
		}
	}
	root := executionProofAccountStateRoot(t, tlb.AccountState{
		IsValid:     true,
		Address:     address.MustParseAddr("EQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAM9c"),
		StorageInfo: executionProofStorageInfo(),
		AccountStorage: tlb.AccountStorage{
			Status:          tlb.AccountStatusActive,
			Balance:         tlb.FromNanoTONU(0),
			ExtraCurrencies: extra,
			StateInit:       &tlb.StateInit{Code: code, Data: cell.BeginCell().EndCell()},
		},
	})
	if !lazy {
		return root
	}

	boc := root.ToBOCWithOptions(cell.BOCSerializeOptions{WithIndex: true, WithCRC32C: true})
	roots, err := cell.FromBOCMultiRootWithOptions(boc, cell.BOCParseOptions{Lazy: true})
	if err != nil {
		t.Fatal(err)
	}
	return roots[0]
}

// runExecutionProofReads runs the account's code the way a lite server does:
// the c7 balance comes from a decode the proof does not record.
func runExecutionProofReads(t *testing.T, account, proofRoot *cell.Cell) *ExecutionResult {
	t.Helper()

	var state tlb.AccountState
	if err := tlb.LoadFromCell(&state, account.MustBeginParse()); err != nil {
		t.Fatal(err)
	}
	params := make([]any, 17)
	params[7] = tuple.NewTupleValue(big.NewInt(0), state.ExtraCurrencies.AsCell())
	c7 := tuple.NewTupleValue(tuple.NewTupleValue(params...))

	res, err := NewTVM().ExecuteGetMethod(
		state.StateInit.Code, state.StateInit.Data, c7, vm.GasWithLimit(1_000_000), vm.NewStack(),
		ExecutionConfig{AccountRoot: proofRoot, Config: testPreparedBlockchainConfig(t)},
	)
	if err != nil {
		t.Fatal(err)
	}
	return res
}
