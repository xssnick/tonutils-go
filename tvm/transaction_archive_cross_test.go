//go:build cgo && tvm_cross_emulator

package tvm

import (
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// Run an independent emulator against the same immutable snapshots. No RPCs,
// no ignored signatures and no expected action cells are passed as inputs.
func TestToncenterNativeParity(t *testing.T) {
	p := prepareArchive(t)
	ctx := p.block.blockCtx
	opts := referenceTransactionOptions{libs: ctx.libraries[0]}
	cfg := base64.StdEncoding.EncodeToString(ctx.Config().Root().ToBOC())
	machine := useWalletKey(t, p.block.machine, walletPublicKey(t, p))
	compare := func(acc *PreparedAccount, in *PreparedMessage, goRes *TransactionExecutionResult) error {
		lt := goRes.StartLT
		ref, err := runReferenceOrdinaryTransactionWithConfigB64AndOptions(acc.ShardAccount(), in.Cell(), ctx.Now(), lt, p.block.block.Extra.RandSeed, cfg, opts)
		if err != nil {
			return fmt.Errorf("reference error lt=%d: %v", lt, err)
		}
		if goRes.TransactionCell == nil || goRes.NextAccount == nil {
			return fmt.Errorf("incomplete transaction lt=%d", lt)
		}
		if goRes.TransactionCell.HashKey() != ref.txCell.HashKey() ||
			goRes.NextAccount.ShardAccountCell().HashKey() != ref.shardCell.HashKey() || goRes.GasUsed != ref.gasUsed || goRes.ExitCode != ref.exitCode {
			return fmt.Errorf("lt=%d tx=%x vs %x, account=%x vs %x, gas=%d vs %d, exit=%d vs %d", lt, goRes.TransactionCell.Hash(), ref.txCell.Hash(), goRes.NextAccount.ShardAccountCell().Hash(), ref.shardCell.Hash(), goRes.GasUsed, ref.gasUsed, goRes.ExitCode, ref.exitCode)
		}
		if ref.actionsCell != nil && (goRes.Actions == nil || ref.actionsCell.HashKey() != goRes.Actions.HashKey()) {
			return fmt.Errorf("actions mismatch lt=%d", lt)
		}
		return nil
	}
	check := func(t *testing.T, acc *PreparedAccount, in *PreparedMessage, lt uint64, m *TVM) *TransactionExecutionResult {
		t.Helper()
		goRes, err := m.EmulateTransaction(ctx, acc, in, TransactionOptions{LogicalTimeUint64: lt})
		if err != nil {
			t.Fatal(err)
		}
		if err := compare(acc, in, goRes); err != nil {
			t.Fatal(err)
		}
		return goRes
	}
	t.Run("Block", func(t *testing.T) {
		count := 0
		for i, account := range p.block.accounts {
			acc := p.initial[i]
			for _, tx := range account.txs {
				in, err := PrepareMessage(tx.inMsgCell)
				if err != nil {
					t.Fatal(err)
				}
				result := check(t, acc, in, tx.parsed.LT, machine)
				if result.TransactionCell.HashKey() != cell.Hash(tx.hash) {
					t.Fatalf("archive mismatch %x", tx.hash)
				}
				acc = result.NextAccount
				count++
			}
		}
		if count != 46 {
			t.Fatalf("transaction count: %d", count)
		}
		t.Logf("%d individual archive transactions matched", count)
	})
	for _, signed := range []bool{false, true} {
		t.Run(fmt.Sprintf("TraceSigned%v", signed), func(t *testing.T) {
			f, cases := makeScenarios(t, signed)
			count := 0
			for i, in := range cases {
				result, err := f.drive(machine, in, false, compare)
				if err != nil {
					t.Fatalf("scenario %d: %v", i, err)
				}
				count += result.txs
			}
			t.Logf("cross-checked %d generated transactions", count)
		})
	}
	t.Run("Signature", func(t *testing.T) {
		inputs := newWalletInputs(t, ctx)
		m := useWalletKey(t, p.block.machine, inputs.pub)
		for _, in := range inputs.messages {
			check(t, inputs.account, in, ctx.BlockLTUint64()+1, m)
		}
	})
}
