package tvm

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	vmcore "github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

// A persisted storage dictionary must be updated through its authenticated
// proof. Every single-node pruning must either remain sufficient and produce
// the full-proof result, or return the classified missing-branch error. A full
// state walk must not hide an insufficient proof when the hash is persisted.
func TestStorageStatRequiresBoundProofForPersistedDictionary(t *testing.T) {
	cfg := transactionTestConfigWithGlobalVersion(t, uint32(vmcore.MaxSupportedGlobalVersion))
	now := uint32(tonopsTestTime.Unix())
	addr := address.MustParseRawAddr("0:2b63f898590aa9e300fd0e696bc834b9ebe3ab75ec16dbc2a90955d960cc6a85")

	code := cell.BeginCell().MustStoreUInt(0xC0DE, 32).
		MustStoreRef(cell.BeginCell().MustStoreUInt(0xC0DE1, 64).EndCell()).
		EndCell()
	// A chain of distinct cells keeps the state above the storage-dict
	// threshold (26) with every cell unique, so cutting the tail turns into a
	// batch of dictionary deletes with real merge work.
	chain := func(depth, tag int) *cell.Cell {
		tail := cell.BeginCell().MustStoreUInt(uint64(tag), 64).EndCell()
		for i := depth - 1; i >= 0; i-- {
			tail = cell.BeginCell().MustStoreUInt(uint64(tag+i), 64).MustStoreRef(tail).EndCell()
		}
		return tail
	}
	oldData := cell.BeginCell().MustStoreUInt(1, 8).MustStoreRef(chain(30, 0x1000)).EndCell()
	newData := cell.BeginCell().MustStoreUInt(2, 8).MustStoreRef(chain(24, 0x1000)).EndCell()

	prepare := func(storageExtra any, cellsUsed, bitsUsed uint64) *PreparedAccount {
		t.Helper()
		shard := buildTransactionTestStoredShardAccount(t, addr, tlb.AccountStatusActive, 1_000_000_000, tlb.StorageInfo{
			StorageUsed: tlb.StorageUsed{
				CellsUsed: new(big.Int).SetUint64(cellsUsed),
				BitsUsed:  new(big.Int).SetUint64(bitsUsed),
			},
			StorageExtra: storageExtra,
			LastPaid:     now,
		}, &tlb.StateInit{Code: code, Data: oldData}, nil)
		prepared, err := PrepareAccount(shard, addr)
		if err != nil {
			t.Fatalf("prepare account: %v", err)
		}
		return prepared
	}

	// Derive the true storage dict and usage of the old state, so the account
	// commits honest numbers and the incremental and direct arms agree bit for
	// bit.
	probe := prepare(tlb.StorageExtraNone{}, 30, 1000)
	oldStorageForStat, err := transactionOldAccountStorageForStat(&probe.runtime, true)
	if err != nil {
		t.Fatalf("derive old storage for stat: %v", err)
	}
	oldUsage, trueDict, err := transactionComputeAccountStorageStat(oldStorageForStat, 0)
	if err != nil {
		t.Fatalf("compute true storage stat: %v", err)
	}
	if trueDict == nil {
		t.Fatal("old state is below the storage-dict threshold, fixture proves nothing")
	}
	if threshold := transactionGetSizeLimits(cfg).accStateCellsForStorageDict; oldUsage.cells < threshold {
		t.Fatalf("old state has %d cells, below the storage-dict threshold %d", oldUsage.cells, threshold)
	}

	runBuild := func(bound *cell.Cell) (*builtTransactionAccount, error) {
		prepared := prepare(tlb.StorageExtraInfo{DictHash: trueDict.Hash()}, oldUsage.cells, oldUsage.bits)
		if bound != nil {
			if err := transactionBindAccountStorageStat(&prepared.runtime, bound, cfg); err != nil {
				t.Fatalf("bind storage dictionary: %v", err)
			}
		}
		return buildTransactionAccountCell(
			&prepared.runtime, tlb.AccountStatusActive, big.NewInt(1_000_000_000),
			nil, 2, now, nil, code, newData, nil, nil, false, cfg, vmcore.LoadedCells{},
		)
	}

	control, err := runBuild(trueDict)
	if err != nil {
		t.Fatalf("control build with the full dict: %v", err)
	}
	if control.storageStat == nil {
		t.Fatal("control build produced no storage dict")
	}
	controlDict := control.storageStat.dict.AsCell()

	// The direct walk of the new state and the incremental update of the old
	// dict must be the same function.
	direct, err := runBuild(nil)
	if err != nil {
		t.Fatalf("direct build without a bound dict: %v", err)
	}
	if !bytes.Equal(direct.storageStat.dict.AsCell().Hash(), controlDict.Hash()) ||
		!bytes.Equal(direct.cell.Hash(), control.cell.Hash()) {
		t.Fatal("direct walk and incremental update disagree, the control proves nothing")
	}

	var nodes []cell.Hash
	seen := map[cell.Hash]struct{}{}
	var collect func(c *cell.Cell)
	collect = func(c *cell.Cell) {
		key := c.HashKey()
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		nodes = append(nodes, key)
		for i := 0; i < int(c.RefsNum()); i++ {
			collect(c.MustPeekRef(i))
		}
	}
	collect(trueDict)
	if len(nodes) < 3 {
		t.Fatalf("true dict has only %d cells, the sweep proves nothing", len(nodes))
	}

	rejected := 0
	accepted := 0
	for _, excluded := range nodes[1:] {
		proof, err := trueDict.CreateHashUsageProof(func(h cell.Hash) bool { return h != excluded })
		if err != nil {
			t.Fatalf("prune %x: create proof: %v", excluded, err)
		}
		virtual, err := cell.UnwrapProofVirtualized(proof, trueDict.Hash())
		if err != nil {
			t.Fatalf("prune %x: virtualize: %v", excluded, err)
		}

		built, err := runBuild(virtual)
		if code, ok := vmerr.ErrorCode(err); ok && code == vmerr.CodeVirtualization {
			rejected++
			continue
		}
		if err != nil {
			t.Fatalf("prune %x: unexpected build error: %v", excluded, err)
		}
		if builtDict := built.storageStat.dict.AsCell(); !bytes.Equal(builtDict.Hash(), controlDict.Hash()) {
			t.Fatalf("prune %x: storage dict %x differs from control %x",
				excluded, builtDict.Hash(), controlDict.Hash())
		}
		if !bytes.Equal(built.cell.Hash(), control.cell.Hash()) {
			t.Fatalf("prune %x: account cell diverged from control", excluded)
		}
		accepted++
	}
	if rejected == 0 || accepted == 0 {
		t.Fatalf("sweep must cover sufficient and insufficient proofs: accepted=%d rejected=%d", accepted, rejected)
	}
	t.Logf("sweep: %d prunings, %d accepted, %d rejected", len(nodes)-1, accepted, rejected)
}
