package tvm

import (
	"encoding/base64"
	"encoding/json"
	"math/bits"
	"math/rand"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

const (
	storageStatReferencePath = "testdata/storage_stat_reference.json"
	// storageStatReferenceUpdateEnv makes TestStorageStatReferenceProofs write
	// the file with the binary named by statOracleEnv.
	storageStatReferenceUpdateEnv = "TONUTILS_STAT_ORACLE_UPDATE"
	storageStatReferenceVersion   = 18
	// storageStatReferenceSeed gives dictionaries in which every scenario is
	// sensitive to a lookup too many. In most others some lookups end in nodes
	// that the proof holds anyway.
	storageStatReferenceSeed = 14
)

// storageStatReference is what the C++ node made of a block: the transactions
// and the proofs of everything it read.
type storageStatReference struct {
	Name         string   `json:"name"`
	Transactions []string `json:"transactions"`
	AccountProof string   `json:"account_proof"`
	DictProof    string   `json:"dict_proof"`
}

// The recorded C++ proofs hold exactly the cells the reference node asks for.
// Go has to run the block on nothing else, and what Go reads while it collates
// the block has to include all of them.
func TestStorageStatReferenceProofs(t *testing.T) {
	root := statOracleConfig(t, storageStatReferenceVersion, 65536)
	cfg, err := PrepareBlockchainConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	runner := statOracleRunner{oracle: os.Getenv(statOracleEnv), root: root, cfg: cfg}
	if os.Getenv(storageStatReferenceUpdateEnv) != "" {
		updateStorageStatReferences(t, &runner)
	}

	raw, err := os.ReadFile(storageStatReferencePath)
	if err != nil {
		t.Fatal(err)
	}
	var references []storageStatReference
	if err = json.Unmarshal(raw, &references); err != nil {
		t.Fatal(err)
	}

	for _, reference := range references {
		t.Run(reference.Name, func(t *testing.T) {
			index := slices.IndexFunc(statOracleScenarios, func(s statOracleScenario) bool { return s.name == reference.Name })
			block := statOracleScenarios[index].build(t, storageStatReferenceSeed)
			accountProof := replayRegressionCell(t, reference.AccountProof).MustPeekRef(0)
			dictProof := replayRegressionCell(t, reference.DictProof).MustPeekRef(0)

			got, _, err := runner.execute(block, accountProof.Virtualize(0), dictProof.Virtualize(0), nil)
			if err != nil || !slices.Equal(got, reference.Transactions) {
				t.Errorf("Go refuses the reference proofs after %d of %d transactions: %v", len(got), len(reference.Transactions), err)
			}

			accountReads := cell.NewMerkleProofBuilder(block.shard)
			dictReads := cell.NewMerkleProofBuilder(block.dict)
			loads := map[cell.Hash]bool{}
			got, _, err = runner.execute(block, accountReads.Root(), dictReads.Root(), func(c *cell.Cell) { loads[c.HashKey()] = true })
			if err != nil || !slices.Equal(got, reference.Transactions) {
				t.Fatalf("transactions %v differ from the reference %v: %v", got, reference.Transactions, err)
			}
			var missing int
			storageStatProven(accountProof, func(hash cell.Hash) {
				if _, traced := accountReads.ReadSet().Contains(hash); !traced && !loads[hash] {
					missing++
				}
			})
			if missing != 0 {
				t.Errorf("Go does not read %d account cells the reference needs", missing)
			}
			missing = 0
			storageStatProven(dictProof, func(hash cell.Hash) {
				if _, traced := dictReads.ReadSet().Contains(hash); !traced {
					missing++
				}
			})
			if missing != 0 {
				t.Errorf("Go does not read %d dictionary cells the reference needs", missing)
			}
		})
	}
}

// storageStatProven visits the original hashes of the cells a proof body holds.
func storageStatProven(root *cell.Cell, visit func(cell.Hash)) {
	statOracleVisit(root, func(c *cell.Cell) {
		if c.GetType() != cell.PrunedCellType {
			visit(c.HashKey(0))
		}
	})
}

func updateStorageStatReferences(t *testing.T, runner *statOracleRunner) {
	t.Helper()

	boc := func(root *cell.Cell) string { return base64.StdEncoding.EncodeToString(root.ToBOC()) }
	var references []storageStatReference
	for _, scenario := range statOracleScenarios {
		if scenario.random {
			continue
		}
		// Without the directive C++ may leave the dictionary out and ship the
		// state cells that replace it.
		block := scenario.build(t, storageStatReferenceSeed)
		result := runner.reference(t, "collate", block, block.shard, nil, "force_dict 1")
		if result.err != "" || result.dict == nil {
			t.Fatalf("%s: C++ gave no proofs: %s", scenario.name, result.err)
		}
		references = append(references, storageStatReference{
			Name:         scenario.name,
			Transactions: result.transactions,
			AccountProof: boc(result.account),
			DictProof:    boc(result.dict),
		})
	}
	raw, err := json.MarshalIndent(references, "", "\t")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(storageStatReferencePath, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A collator executes several candidates for the next transaction from one
// prepared account at the same time. None of them may change what the others,
// or a later execution, start from.
func TestStorageStatSharedByConcurrentExecutions(t *testing.T) {
	cfg, err := PrepareBlockchainConfig(statOracleConfig(t, storageStatReferenceVersion, 65536))
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := cfg.NewBlockContext(BlockOptions{Now: statOracleNow, RandSeed: statOracleSeed})
	if err != nil {
		t.Fatal(err)
	}
	block := statOracleRandomBlock(t, 2)
	account := storageStatPrepared(t, ctx, block)
	execute := func(from *PreparedAccount, msg *cell.Cell) (*TransactionExecutionResult, error) {
		prepared, prepareErr := PrepareMessage(msg)
		if prepareErr != nil {
			return nil, prepareErr
		}
		return NewTVM().EmulateTransaction(ctx, from, prepared, TransactionOptions{LogicalTimeUint64: statOracleLT})
	}

	// A parent with a layer of its own, not only with a dictionary.
	first, err := execute(account, statOracleMessage(block.addr, 0, statOracleValue, nil, statOracleDrop, nil))
	if err != nil {
		t.Fatal(err)
	}
	parent := first.NextAccount
	if len(parent.runtime.storageStat.layers) == 0 {
		t.Fatal("the first transaction left no layer")
	}

	r := rand.New(rand.NewSource(1))
	const executions = 8
	var msgs [executions]*cell.Cell
	var want [executions]cell.Hash
	for i := range msgs {
		data := statOracleData(uint64(i), statOracleTree(r, 5+r.Intn(20), nil))
		msgs[i] = statOracleMessage(block.addr, 1, statOracleValue, nil, statOracleStore, data)
		result, executeErr := execute(storageStatReloaded(t, ctx, parent), msgs[i])
		if executeErr != nil {
			t.Fatal(executeErr)
		}
		want[i] = result.NextAccount.ShardAccount().Account.HashKey()
	}

	var group sync.WaitGroup
	for worker := range 2 * executions {
		group.Go(func() {
			i := worker % executions
			result, executeErr := execute(parent, msgs[i])
			if executeErr != nil {
				t.Errorf("message %d: %v", i, executeErr)
				return
			}
			if got := result.NextAccount.ShardAccount().Account.HashKey(); got != want[i] {
				t.Errorf("message %d: account %x, want %x", i, got, want[i])
			}
		})
	}
	group.Wait()
}

// An account with many transactions in one block keeps few layers, and they add
// up to what a full count of its state gives.
func TestStorageStatLayersStayConsistent(t *testing.T) {
	cfg, err := PrepareBlockchainConfig(statOracleConfig(t, storageStatReferenceVersion, 65536))
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := cfg.NewBlockContext(BlockOptions{Now: statOracleNow, RandSeed: statOracleSeed})
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(7))
	block := statOracleRandomBlock(t, 2)
	account := storageStatPrepared(t, ctx, block)

	var pool []*cell.Cell
	statOracleVisit(account.State().StateInit.Data, func(c *cell.Cell) { pool = append(pool, c) })
	const transactions = 60
	machine := NewTVM()
	lt := statOracleLT
	var withDict, withoutDict int
	for i := range transactions {
		// Small and large states alternate around the dictionary threshold.
		size := 1 + r.Intn(4)
		if r.Intn(2) == 0 {
			size = 10 + r.Intn(30)
		}
		data := statOracleData(uint64(i), statOracleTree(r, size, pool))
		code := statOracleCode(statOracleTree(r, 1+r.Intn(5), pool))
		op, ref := uint64(statOracleStore), data
		if i%5 == 0 {
			op, ref = statOracleSetCode, code
		}
		msg, err := PrepareMessage(statOracleMessage(block.addr, i, statOracleValue, nil, op, ref))
		if err != nil {
			t.Fatal(err)
		}
		result, err := machine.EmulateTransaction(ctx, account, msg, TransactionOptions{LogicalTimeUint64: lt})
		if err != nil {
			t.Fatalf("transaction %d: %v", i, err)
		}
		account, lt = result.NextAccount, result.EndLT

		state := account.State()
		storage, err := transactionOldAccountStorageForConfig(&account.runtime, cfg)
		if err != nil {
			t.Fatal(err)
		}
		usage, dict, err := transactionComputeAccountStorageStat(storage, 0)
		if err != nil {
			t.Fatal(err)
		}
		if used := state.StorageInfo.StorageUsed; used.CellsUsed.Uint64() != usage.cells || used.BitsUsed.Uint64() != usage.bits {
			t.Fatalf("transaction %d: the account stores usage %v, want %+v", i, used, usage)
		}
		var want []byte
		if usage.cells >= 26 {
			want = dict.Hash()
			withDict++
		} else {
			withoutDict++
		}
		if got := transactionStorageExtraDictHash(state.StorageInfo.StorageExtra); string(got) != string(want) {
			t.Fatalf("transaction %d: the account stores dictionary %x, want %x", i, got, want)
		}

		stat := account.runtime.storageStat
		if limit := bits.Len(uint(i)) + 2; len(stat.layers) > limit {
			t.Fatalf("transaction %d: the stat has %d layers, want at most %d", i, len(stat.layers), limit)
		}
	}
	if withDict == 0 || withoutDict == 0 {
		t.Fatalf("the states do not cross the threshold: %d with a dictionary, %d without", withDict, withoutDict)
	}
}

func storageStatPrepared(t *testing.T, ctx *BlockContext, block *statOracleBlock) *PreparedAccount {
	t.Helper()

	var shard tlb.ShardAccount
	if err := tlb.LoadFromCell(&shard, block.shard.MustBeginParse()); err != nil {
		t.Fatal(err)
	}
	account, err := PrepareAccount(&shard, block.addr)
	if err != nil {
		t.Fatal(err)
	}
	if err = ctx.BindAccountStorageStat(account, block.dict); err != nil {
		t.Fatal(err)
	}
	return account
}

// storageStatReloaded prepares the state of account again, with a stat that has
// no history.
func storageStatReloaded(t *testing.T, ctx *BlockContext, account *PreparedAccount) *PreparedAccount {
	t.Helper()

	reloaded, err := PrepareAccount(account.ShardAccount(), address.NewAddress(0, 0, account.Address().Data()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ctx.ComputeAccountStorageStat(reloaded); err != nil {
		t.Fatal(err)
	}
	return reloaded
}
