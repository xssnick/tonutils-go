package tvm

import (
	"fmt"
	"math/big"
	"sync"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestComputedStorageBaseReplay(t *testing.T) {
	for i, fixture := range largeStateInputs(t) {
		t.Run(fmt.Sprintf("State%d", i), func(t *testing.T) {
			sample := prepareStateReplay(t, fixture, false)
			cold := *sample.account
			if cold.runtime.storageStatEntries != nil {
				t.Fatal("unexpected storage index before explicit computation")
			}
			root, err := sample.ctx.ComputeAccountStorageStat(sample.account)
			if err != nil {
				t.Fatal(err)
			}
			if root == nil || sample.account.runtime.storageStatEntries == nil {
				t.Fatal("missing storage index for large bound account")
			}
			machine := NewTVM()
			var start uint64
			seen := make(map[cell.Hash]bool)
			for step := range 64 {
				opts := sample.opts
				if step > 0 {
					opts.LogicalTimeUint64 = start + 7*uint64(step)
				}
				a, err := machine.EmulateTransaction(sample.ctx, &cold, sample.msg, opts)
				if err != nil {
					t.Fatal(err)
				}
				b, err := machine.EmulateTransaction(sample.ctx, sample.account, sample.msg, opts)
				if err != nil {
					t.Fatal(err)
				}
				if step == 0 {
					start = a.StartLT
				}
				if b.NextAccount.runtime.storageStatEntries != nil {
					t.Fatal("storage index leaked to next account")
				}
				if a.TransactionCell.HashKey() != b.TransactionCell.HashKey() ||
					a.NextAccount.ShardAccountCell().HashKey() != b.NextAccount.ShardAccountCell().HashKey() ||
					!transactionCellEqual(a.AccountStorageStat, b.AccountStorageStat) ||
					a.StorageStatRecomputed != b.StorageStatRecomputed || a.StartLT != b.StartLT || a.EndLT != b.EndLT ||
					a.Gas != b.Gas || a.GasUsed != b.GasUsed || a.ExitCode != b.ExitCode || a.Steps != b.Steps ||
					a.Accepted != b.Accepted || len(a.OutMessages) != len(b.OutMessages) {
					t.Fatalf("full walk and prepared storage index diverged at %d", step)
				}
				for j, out := range a.OutMessages {
					if b.OutMessages[j].Cell.HashKey() != out.Cell.HashKey() {
						t.Fatalf("wrong message %d at step %d", j, step)
					}
				}
				if seen[b.TransactionCell.HashKey()] {
					t.Fatalf("repeated transaction at %d", step)
				}
				seen[b.TransactionCell.HashKey()] = true
			}
			proof, _, err := sample.account.runtimeForExecution(true)
			if err != nil || proof.storageStatEntries != nil || proof.accountStorageStat != root {
				t.Fatalf("proof execution must use the original walk: %v", err)
			}
			if cold.runtime.storageStatEntries != nil || cold.runtime.accountStorageStat != nil || cold.runtime.statBoundTo != (cell.Hash{}) {
				t.Fatal("unbound executions prepared a storage index")
			}
		})
	}
}

func TestComputedStorageBaseChanges(t *testing.T) {
	build := func(first, count int) *cell.Cell {
		var root *cell.Cell
		for i := range count {
			b := cell.BeginCell().MustStoreUInt(uint64(first+i), 32)
			if root != nil {
				b.MustStoreRef(root)
			}
			root = b.EndCell()
		}
		return root
	}
	left, right := build(0, 164), build(200, 20)
	old := cell.BeginCell().MustStoreRef(left).MustStoreRef(right).EndCell()
	usage, dict, err := transactionComputeAccountStorageStat(old, 0)
	if err != nil {
		t.Fatal(err)
	}
	used := tlb.StorageUsed{CellsUsed: new(big.Int).SetUint64(usage.cells), BitsUsed: new(big.Int).SetUint64(usage.bits)}
	account := &PreparedAccount{runtime: transactionRuntimeAccount{
		storageCell:        old,
		storageCellForStat: old,
		storageInfo:        tlb.StorageInfo{StorageUsed: used},
	}}
	ctx := &BlockContext{cfg: emptyPreparedTestConfig()}
	root, err := ctx.ComputeAccountStorageStat(account)
	if err != nil || !transactionCellEqual(root, dict) {
		t.Fatalf("compute storage stat: %v", err)
	}
	for i := range 54 {
		sub := cell.BeginCell().MustStoreUInt(uint64(i), 8).MustStoreRef(left)
		if i%2 == 0 {
			sub.MustStoreRef(right)
		}
		next := cell.BeginCell().MustStoreRef(sub.EndCell())
		if i%3 == 0 {
			next.MustStoreRef(right)
		}
		if i%5 == 0 {
			next.MustStoreRef(left)
		}
		if i%7 == 0 {
			next = cell.BeginCell().MustStoreRef(build(500+i, 5))
		}
		nextCell := next.EndCell()
		checker, err := newTransactionAccountStateLimitChecker(&account.runtime, ctx.cfg)
		if err != nil || checker.stat.baseEntries == nil {
			t.Fatalf("change %d: missing storage index: %v", i, err)
		}
		got, root, err := checker.stat.replaceStorage(nextCell)
		if err != nil {
			t.Fatal(err)
		}
		want, full, err := transactionComputeAccountStorageStat(nextCell, 0)
		if err != nil || root == nil || got != want || root.HashKey() != full.HashKey() {
			t.Fatalf("change %d: usage=%v want %v err=%v", i, got, want, err)
		}
	}
}

func TestComputedStorageBaseBinding(t *testing.T) {
	ctx := &BlockContext{cfg: emptyPreparedTestConfig()}
	small, _ := storageStatBindingAccountSized(t, 1, 40)
	if _, err := ctx.ComputeAccountStorageStat(small); err != nil || small.runtime.storageStatEntries != nil {
		t.Fatalf("small account unexpectedly indexed: %v", err)
	}

	acc, _ := storageStatBindingAccountSized(t, 1, 128)
	root, err := ctx.ComputeAccountStorageStat(acc)
	if err != nil || acc.runtime.storageStatEntries == nil {
		t.Fatalf("missing storage index: %v", err)
	}
	next := storageStatBindingNextStorage(t, 1, 128, 0xDD)
	wantUsage, wantRoot, _ := storageStatBindingInfo(t, acc, next, root)

	// A caller can supply a different view of exactly the same root.
	// Its dictionary lookups must still reach its trace.
	n := 0
	traced := root.WithTrace(cell.NewTrace(cell.TraceHooks{OnLoad: func(*cell.Cell) { n++ }}))
	runtime := acc.runtime
	if err := transactionUseAccountStorageStat(&runtime, traced, ctx.cfg); err != nil || runtime.storageStatEntries != nil {
		t.Fatalf("explicit traced view retained a private index: %v", err)
	}
	checker, err := newTransactionAccountStateLimitChecker(&runtime, ctx.cfg)
	if err != nil || checker.stat.baseEntries != nil {
		t.Fatalf("traced view used a private index: %v", err)
	}
	gotUsage, gotRoot, err := checker.stat.replaceStorage(next)
	if err != nil || n == 0 || gotUsage != wantUsage || !transactionCellEqual(gotRoot, wantRoot) {
		t.Fatalf("trace changed result or missed dictionary lookup: %d loads, err=%v", n, err)
	}

	stale := acc.runtime
	stale.statBoundTo = next.HashKey()
	if _, err := newTransactionAccountStateLimitChecker(&stale, ctx.cfg); err == nil {
		t.Fatal("stale binding accepted")
	}

	badUsage := *acc
	badUsage.runtime.storageInfo.StorageUsed.CellsUsed = big.NewInt(512)
	if _, err := ctx.ComputeAccountStorageStat(&badUsage); err != nil || badUsage.runtime.storageStatEntries != nil {
		t.Fatalf("indexed an incorrect cell count: %v", err)
	}

	empty := *acc
	empty.runtime.storageCell = nil
	if dict, err := ctx.ComputeAccountStorageStat(&empty); err != nil || dict != nil ||
		empty.runtime.accountStorageStat != nil || empty.runtime.statBoundTo != (cell.Hash{}) || empty.runtime.storageStatEntries != nil {
		t.Fatalf("empty storage kept a previous binding: %v", err)
	}

	acc.runtime.storageInfo.StorageExtra = tlb.StorageExtraInfo{DictHash: root.Hash()}
	if err := ctx.BindAccountStorageStat(acc, traced); err != nil || acc.runtime.storageStatEntries != nil {
		t.Fatalf("explicit rebind retained a private index: %v", err)
	}
}

func TestComputedStorageBaseLazyMerkleDepthAndTrace(t *testing.T) {
	proof, err := cell.CreateMerkleProof(transactionStorageStatTestTree(1, 6))
	if err != nil {
		t.Fatal(err)
	}
	old := cell.BeginCell().MustStoreRef(proof).EndCell()
	usage, dict, err := transactionComputeAccountStorageStat(old, 0)
	if err != nil {
		t.Fatal(err)
	}
	lazy, err := cell.FromBOCWithOptions(old.ToBOC(), cell.BOCParseOptions{Lazy: true})
	if err != nil {
		t.Fatal(err)
	}

	ctx := &BlockContext{cfg: emptyPreparedTestConfig()}
	account := &PreparedAccount{runtime: transactionRuntimeAccount{
		storageCell:        lazy,
		storageCellForStat: lazy,
		storageInfo: tlb.StorageInfo{StorageUsed: tlb.StorageUsed{
			CellsUsed: new(big.Int).SetUint64(usage.cells),
			BitsUsed:  new(big.Int).SetUint64(usage.bits),
		}},
	}}
	root, err := ctx.ComputeAccountStorageStat(account)
	if err != nil || !transactionCellEqual(root, dict) || account.runtime.storageStatEntries == nil {
		t.Fatalf("lazy storage stat mismatch: %v", err)
	}

	// The new wrapper must be loaded, while its child can reuse the depth
	// of the existing Merkle proof from the private dictionary.
	loads := 0
	wrapper := cell.BeginCell().MustStoreRef(proof).EndCell().WithTrace(
		cell.NewTrace(cell.TraceHooks{OnLoad: func(*cell.Cell) { loads++ }}))
	checker, err := newTransactionAccountStateLimitChecker(&account.runtime, ctx.cfg)
	if err != nil {
		t.Fatal(err)
	}
	stats, err := checker.measure(wrapper)
	if err != nil || loads != 1 || stats.merkleDepth != 1 {
		t.Fatalf("loads=%d, depth=%d, err=%v", loads, stats.merkleDepth, err)
	}
	next := cell.BeginCell().MustStoreRef(wrapper).EndCell()
	got, gotRoot, _ := storageStatBindingInfo(t, account, next, root)
	if loads != 2 {
		t.Fatalf("storage update skipped the new cell trace, loads=%d", loads)
	}
	want, wantRoot, err := transactionComputeAccountStorageStat(next, 0)
	if err != nil || got != want || !transactionCellEqual(gotRoot, wantRoot) {
		t.Fatalf("indexed Merkle proof update mismatch: usage=%v want=%v err=%v", got, want, err)
	}
}

func TestComputedStorageBaseConcurrent(t *testing.T) {
	x := prepareStateReplay(t, largeStateInputs(t)[0], true)
	m := NewTVM()
	var group sync.WaitGroup
	first, err := m.EmulateTransaction(x.ctx, x.account, x.msg, x.opts)
	if err != nil {
		t.Fatal(err)
	}
	for range 8 {
		group.Go(func() {
			for range 8 {
				r, err := m.EmulateTransaction(x.ctx, x.account, x.msg, x.opts)
				if err != nil || r.TransactionCell.HashKey() != first.TransactionCell.HashKey() || r.AccountStorageStat.HashKey() != first.AccountStorageStat.HashKey() {
					t.Errorf("concurrent reuse: %v", err)
					return
				}
			}
		})
	}
	group.Wait()
	if x.account.runtime.storageStatEntries == nil {
		t.Fatal("missing computed storage index")
	}
}
