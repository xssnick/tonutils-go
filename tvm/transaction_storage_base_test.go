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
			if cold.runtime.storageStat != nil {
				t.Fatal("unexpected storage stat before explicit computation")
			}
			root, err := sample.ctx.ComputeAccountStorageStat(sample.account)
			if err != nil {
				t.Fatal(err)
			}
			base := sample.account.runtime.storageStat
			if root == nil || base == nil || !base.complete || len(base.layers) != 1 {
				t.Fatal("missing storage counts for a large account")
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
				if a.TransactionCell.HashKey() != b.TransactionCell.HashKey() ||
					a.NextAccount.ShardAccountCell().HashKey() != b.NextAccount.ShardAccountCell().HashKey() ||
					!transactionCellEqual(transactionStorageStatDict(t, a.NextAccount), transactionStorageStatDict(t, b.NextAccount)) ||
					a.StartLT != b.StartLT || a.EndLT != b.EndLT ||
					a.Gas != b.Gas || a.GasUsed != b.GasUsed || a.ExitCode != b.ExitCode || a.Steps != b.Steps ||
					a.Accepted != b.Accepted || len(a.OutMessages) != len(b.OutMessages) {
					t.Fatalf("full walk and prepared storage counts diverged at %d", step)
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
			if err != nil || proof.storageStat == nil || proof.storageStat.roots[0].Trace() == nil {
				t.Fatalf("proof execution does not record the walks of the state: %v", err)
			}
			if sample.account.runtime.storageStat != base || base.roots[0].Trace() != nil {
				t.Fatal("proof execution changed the stat of the prepared account")
			}
			if cold.runtime.storageStat != nil {
				t.Fatal("executions without a stat prepared one for their account")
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
		if !account.runtime.storageStat.complete {
			t.Fatalf("change %d: missing storage counts", i)
		}
		got, root, err := transactionReplaceStorageStat(account.runtime.storageStat.child(nil), nextCell)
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
	if _, err := ctx.ComputeAccountStorageStat(small); err != nil || small.runtime.storageStat == nil || small.runtime.storageStat.complete {
		t.Fatalf("a small account must answer from its dictionary: %v", err)
	}

	acc, _ := storageStatBindingAccountSized(t, 1, 128)
	root, err := ctx.ComputeAccountStorageStat(acc)
	if err != nil || acc.runtime.storageStat == nil || !acc.runtime.storageStat.complete {
		t.Fatalf("missing storage counts: %v", err)
	}
	next := storageStatBindingNextStorage(t, 1, 128, 0xDD)
	wantUsage, wantStat := storageStatBindingInfo(t, acc, next)
	wantRoot, err := wantStat.child(nil).materialize()
	if err != nil {
		t.Fatal(err)
	}

	// The counts are the ones of the state, whatever size it declares.
	badUsage := *acc
	badUsage.runtime.storageInfo.StorageUsed.CellsUsed = big.NewInt(512)
	if _, err = ctx.ComputeAccountStorageStat(&badUsage); err != nil ||
		badUsage.runtime.storageStat.totalCells != acc.runtime.storageStat.totalCells {
		t.Fatalf("the declared cell count replaced the computed one: %v", err)
	}

	empty := *acc
	empty.runtime.storageCell = nil
	if dict, err := ctx.ComputeAccountStorageStat(&empty); err != nil || dict != nil || empty.runtime.storageStat != nil {
		t.Fatalf("empty storage kept a previous stat: %v", err)
	}

	// A caller can bind a different view of exactly the same root.
	// Its dictionary lookups must reach its trace instead of the counts.
	n := 0
	traced := root.WithTrace(cell.NewTrace(cell.TraceHooks{OnLoad: func(*cell.Cell) { n++ }}))
	acc.runtime.storageInfo.StorageExtra = tlb.StorageExtraInfo{DictHash: root.Hash()}
	if err = ctx.BindAccountStorageStat(acc, traced); err != nil || acc.runtime.storageStat.complete {
		t.Fatalf("explicit traced view retained the computed counts: %v", err)
	}
	gotUsage, gotRoot, err := transactionReplaceStorageStat(acc.runtime.storageStat.child(nil), next)
	if err != nil || n == 0 || gotUsage != wantUsage || !transactionCellEqual(gotRoot, wantRoot) {
		t.Fatalf("trace changed result or missed dictionary lookup: %d loads, err=%v", n, err)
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
	if err != nil || !transactionCellEqual(root, dict) || account.runtime.storageStat == nil {
		t.Fatalf("lazy storage stat mismatch: %v", err)
	}

	// The new wrapper must be loaded, while its child can reuse the depth
	// of the existing Merkle proof from the private dictionary.
	loads := 0
	wrapper := cell.BeginCell().MustStoreRef(proof).EndCell().WithTrace(
		cell.NewTrace(cell.TraceHooks{OnLoad: func(*cell.Cell) { loads++ }}))
	stat := account.runtime.storageStat.child(nil)
	if err = stat.replaceRoots([4]*cell.Cell{wrapper}, 1, true); err != nil || loads != 1 {
		t.Fatalf("loads=%d, err=%v", loads, err)
	}
	if entry := stat.entries[wrapper.HashKey()]; entry == nil || entry.maxMerkleDepth != 1 {
		t.Fatal("the wrapper did not take the Merkle depth of the known proof")
	}
	next := cell.BeginCell().MustStoreRef(wrapper).EndCell()
	got, gotRoot, err := transactionReplaceStorageStat(account.runtime.storageStat.child(nil), next)
	if err != nil {
		t.Fatal(err)
	}
	if loads != 2 {
		t.Fatalf("storage update skipped the new cell trace, loads=%d", loads)
	}
	want, wantRoot, err := transactionComputeAccountStorageStat(next, 0)
	if err != nil || got != want || !transactionCellEqual(gotRoot, wantRoot) {
		t.Fatalf("Merkle proof update mismatch: usage=%v want=%v err=%v", got, want, err)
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
				if err != nil || r.TransactionCell.HashKey() != first.TransactionCell.HashKey() || r.NextAccount.ShardAccount().Account.HashKey() != first.NextAccount.ShardAccount().Account.HashKey() {
					t.Errorf("concurrent reuse: %v", err)
					return
				}
			}
		})
	}
	group.Wait()
	if x.account.runtime.storageStat == nil {
		t.Fatal("missing computed storage stat")
	}
}
