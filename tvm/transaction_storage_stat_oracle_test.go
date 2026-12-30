package tvm

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

// statOracleEnv names a stat-oracle binary built from the C++ node with
// testdata/stat-oracle/stat-oracle.cpp. statOracleCasesEnv overrides the number
// of random sequences per configuration.
const (
	statOracleEnv      = "TONUTILS_STAT_ORACLE"
	statOracleCasesEnv = "TONUTILS_STAT_ORACLE_CASES"
)

const (
	statOracleNow = uint32(1_700_000_100)
	statOracleLT  = uint64(50_000_000_000_001)
)

var statOracleSeed = bytes.Repeat([]byte{0x42}, 32)

// TestStorageStatOracle runs several transactions of one account in one block on
// both nodes and hands the proofs of each to the validator of the other. The
// hashes alone prove little here: with the whole state at hand both nodes agree
// anyway. What must match is the set of cells they read, because a candidate
// carries only those.
func TestStorageStatOracle(t *testing.T) {
	oracle := os.Getenv(statOracleEnv)
	if oracle == "" {
		t.Skipf("%s is not set", statOracleEnv)
	}
	sequences := 200
	if value := os.Getenv(statOracleCasesEnv); value != "" {
		var err error
		if sequences, err = strconv.Atoi(value); err != nil {
			t.Fatal(err)
		}
	}

	for _, version := range []uint32{11, 18, 19} {
		// The lower state limit makes the action phase refuse many of the states.
		for _, maxCells := range []uint32{65536, 32} {
			root := statOracleConfig(t, version, maxCells)
			cfg, err := PrepareBlockchainConfig(root)
			if err != nil {
				t.Fatal(err)
			}
			runner := statOracleRunner{oracle: oracle, root: root, cfg: cfg}
			for _, scenario := range statOracleScenarios {
				if version < scenario.since {
					continue
				}

				t.Run(fmt.Sprintf("v%d/max%d/%s", version, maxCells, scenario.name), func(t *testing.T) {
					t.Parallel()

					count := 10
					if scenario.random {
						count = sequences
					}
					var shipped int
					for seed := range uint64(count) {
						block := scenario.build(t, seed+1)
						if runner.compare(t, seed+1, block) {
							shipped++
						}
						if t.Failed() {
							return
						}
					}
					t.Logf("%d blocks, %d with a storage dictionary proof from Go", count, shipped)
				})
			}
		}
	}
}

type statOracleScenario struct {
	name string
	// since is the first global version the scenario is compared on.
	since  uint32
	random bool
	build  func(t *testing.T, seed uint64) *statOracleBlock
}

// statOracleBlock is one account with its storage dictionary and the messages it
// receives in one block.
type statOracleBlock struct {
	addr  *address.Address
	shard *cell.Cell
	dict  *cell.Cell
	msgs  []*cell.Cell
}

type statOracleRunner struct {
	oracle string
	root   *cell.Cell
	cfg    *PreparedBlockchainConfig
}

// compare checks one block in both directions and reports whether the Go
// candidate carried a storage dictionary.
func (r *statOracleRunner) compare(t *testing.T, seed uint64, block *statOracleBlock) bool {
	t.Helper()

	want, _, err := r.execute(block, block.shard, block.dict, nil)
	if err != nil {
		t.Fatalf("seed %d: Go on the full state: %v", seed, err)
	}
	reference := r.reference(t, "collate", block, block.shard, nil)
	if reference.err != "" || !slices.Equal(reference.transactions, want) {
		t.Fatalf("seed %d: the nodes disagree on the full state: Go %v, C++ %v %s", seed, want, reference.transactions, reference.err)
	}

	// Candidate from C++.
	var dict *cell.Cell
	if reference.dict != nil {
		dict = reference.dict.MustPeekRef(0).Virtualize(0)
	}
	got, _, err := r.execute(block, reference.account.MustPeekRef(0).Virtualize(0), dict, nil)
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("seed %d: Go refuses the C++ candidate after %d of %d transactions: %v", seed, len(got), len(want), err)
	}

	// Candidate from Go.
	accountProof := cell.NewMerkleProofBuilder(block.shard)
	dictProof := cell.NewMerkleProofBuilder(block.dict)
	reads := map[cell.Hash]bool{}
	got, statuses, err := r.execute(block, accountProof.Root(), dictProof.Root(), func(c *cell.Cell) { reads[c.HashKey()] = true })
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("seed %d: Go on the traced state: %v", seed, err)
	}
	account, err := block.shard.CreateHashUsageProof(func(h cell.Hash) bool {
		_, traced := accountProof.ReadSet().Contains(h)
		return traced || reads[h]
	})
	if err != nil {
		t.Fatal(err)
	}
	dict = nil
	if _, used := dictProof.ReadSet().Contains(block.dict.HashKey()); used {
		if dict, err = dictProof.CreateProof(); err != nil {
			t.Fatal(err)
		}
	}
	validated := r.reference(t, "validate", block, account, dict)
	if validated.err != "" || !slices.Equal(validated.transactions, want) {
		t.Errorf("seed %d: C++ refuses the Go candidate after %d of %d transactions (%v): %s",
			seed, len(validated.transactions), len(want), statuses, validated.err)
	}
	return dict != nil
}

// execute runs the block the way gton does. With onCellLoad it collates, and
// reports the same reads a gton lane reports to its proof.
func (r *statOracleRunner) execute(block *statOracleBlock, shardRoot, dict *cell.Cell, onCellLoad func(*cell.Cell)) ([]string, []tlb.AccountStatus, error) {
	ctx, err := r.cfg.NewBlockContext(BlockOptions{Now: statOracleNow, RandSeed: statOracleSeed})
	if err != nil {
		return nil, nil, err
	}
	var shard tlb.ShardAccount
	if err = tlb.LoadFromCell(&shard, shardRoot.MustBeginParse()); err != nil {
		return nil, nil, err
	}
	account, err := PrepareAccount(&shard, block.addr)
	if err != nil {
		return nil, nil, err
	}
	if dict != nil {
		if err = ctx.BindAccountStorageStat(account, dict); err != nil {
			return nil, nil, err
		}
	}

	var hashes []string
	var statuses []tlb.AccountStatus
	machine := NewTVM()
	lt := statOracleLT
	for _, msg := range block.msgs {
		prepared, err := PrepareMessage(msg)
		if err != nil {
			return hashes, statuses, err
		}
		result, err := machine.EmulateTransaction(ctx, account, prepared, TransactionOptions{
			LogicalTimeUint64: lt,
			OnCellLoad:        onCellLoad,
		})
		if err != nil {
			return hashes, statuses, err
		}
		if onCellLoad != nil {
			for _, loaded := range result.StorageStatLoads {
				onCellLoad(loaded)
			}
			statOracleVisit(result.Actions, onCellLoad)
			if !account.HasStorageStat() {
				statOracleVisit(result.Data, onCellLoad)
			}
		}

		hashes = append(hashes, hex.EncodeToString(result.TransactionCell.Hash()))
		statuses = append(statuses, result.NextAccount.State().Status)
		account = result.NextAccount
		lt = result.EndLT
	}
	return hashes, statuses, nil
}

type statOracleResult struct {
	transactions []string
	account      *cell.Cell
	dict         *cell.Cell
	err          string
}

// reference runs the block in the C++ node. Directives are further input lines.
func (r *statOracleRunner) reference(t *testing.T, mode string, block *statOracleBlock, account, dict *cell.Cell, directives ...string) statOracleResult {
	t.Helper()

	boc := func(c *cell.Cell) string { return base64.StdEncoding.EncodeToString(c.ToBOC()) }
	var input strings.Builder
	fmt.Fprintf(&input, "config %s\nnow %d\nlt %d\nseed %x\naddr %x\naccount %s\n",
		boc(r.root), statOracleNow, statOracleLT, statOracleSeed, block.addr.Data(), boc(account))
	if dict != nil {
		fmt.Fprintf(&input, "dict %s\n", boc(dict))
	}
	for _, directive := range directives {
		fmt.Fprintln(&input, directive)
	}
	for _, msg := range block.msgs {
		fmt.Fprintf(&input, "msg %s\n", boc(msg))
	}

	cmd := exec.Command(r.oracle, mode)
	cmd.Stdin = strings.NewReader(input.String())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("stat oracle %s: %v: %s", mode, err, stderr.String())
	}

	result := statOracleResult{err: "no verdict"}
	for line := range strings.Lines(string(output)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch key {
		case "TX":
			result.transactions = append(result.transactions, strings.ToLower(strings.Fields(value)[1]))
		case "ACCOUNT":
			result.account = replayRegressionCell(t, value)
		case "DICT":
			result.dict = replayRegressionCell(t, value)
		case "ERR":
			result.err = value
		case "OK":
			result.err = ""
		}
	}
	return result
}

func statOracleVisit(root *cell.Cell, visit func(*cell.Cell)) {
	seen := map[cell.Hash]bool{}
	var walk func(*cell.Cell)
	walk = func(c *cell.Cell) {
		if c == nil || seen[c.HashKey()] {
			return
		}
		seen[c.HashKey()] = true
		visit(c)
		for i := range int(c.RefsNum()) {
			walk(c.MustPeekRef(i))
		}
	}
	walk(root)
}

func statOracleConfig(t *testing.T, version, maxCells uint32) *cell.Cell {
	t.Helper()

	raw, err := os.ReadFile("testdata/transaction_replay_regression.json")
	if err != nil {
		t.Fatal(err)
	}
	var report replayRegressionReport
	if err = json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	dict := replayRegressionCell(t, report.Config.ConfigRootBOCBase64).AsDict(32)
	old, err := dict.LoadValueByIntKey(big.NewInt(int64(tlb.ConfigParamGlobalVersion)))
	if err != nil {
		t.Fatal(err)
	}
	var global tlb.GlobalVersion
	if err = tlb.LoadFromCell(&global, old.MustLoadRef()); err != nil {
		t.Fatal(err)
	}
	global.Version = version
	globalCell, err := tlb.ToCell(&global)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[uint32]*cell.Cell{
		tlb.ConfigParamGlobalVersion: globalCell,
		tlb.ConfigParamSizeLimits:    buildTransactionSizeLimitsCellWithPublicLibraries(t, 1<<21, 1<<13, 1000, maxCells, 2048, 256),
	} {
		if err = dict.SetIntKey(big.NewInt(int64(key)), cell.BeginCell().MustStoreRef(value).EndCell()); err != nil {
			t.Fatal(err)
		}
	}
	return dict.AsCell()
}

// The contract answers a one-byte operation in the message body.
const (
	statOracleKeep        = iota // leave the state alone
	statOracleStore              // store the referenced cell as data
	statOracleIncrement          // count up in data, keep its subtree
	statOracleDrop               // count up in data, drop its subtree
	statOracleDestroy            // destroy the account, then count up
	statOracleDestroyDrop        // destroy the account, then drop the subtree
	statOracleSetCode            // continue with the referenced code
	statOracleCompareDrop        // read the referenced cell, then drop
	statOracleOperations
)

func statOracleCode(tail *cell.Cell) *cell.Cell {
	increment, drop := "ED44D0D31FD43001A4C8CB1FCCC9ED54", "ED44D0D31F30A4C8CB1FC9ED54"
	var branches [2]string
	for i, op := range []string{
		"30D430ED54",
		"3030" + increment,
		"3030" + drop,
		"30D4308100A0FB00" + increment,
		"30D4308100A0FB00" + drop,
		"30D430FB04",
		"30D430D030" + drop,
	} {
		branches[i/4] += fmt.Sprintf("20C00%X8E%02X%sE0", i+1, len(op)/2, op)
	}
	builder := func(code string) *cell.Builder {
		raw, err := hex.DecodeString(code)
		if err != nil {
			panic(err)
		}
		return cell.BeginCell().MustStoreSlice(raw, uint(len(raw)*8))
	}

	// The branches do not fit one cell. The first one continues in its first reference.
	next := builder(branches[1] + "DB30").EndCell()
	return builder("30D30701" + branches[0]).MustStoreRef(next).MustStoreRef(tail).EndCell()
}

func statOracleData(counter uint64, children ...*cell.Cell) *cell.Cell {
	builder := cell.BeginCell().MustStoreUInt(counter, 32)
	for _, child := range children {
		builder.MustStoreRef(child)
	}
	return builder.EndCell()
}

func statOracleStateInit(code, data *cell.Cell) *cell.Cell {
	return cell.BeginCell().MustStoreUInt(0, 2).MustStoreMaybeRef(code).MustStoreMaybeRef(data).MustStoreUInt(0, 1).EndCell()
}

func statOracleChain(n int, tag uint64) *cell.Cell {
	var c *cell.Cell
	for i := range n {
		builder := cell.BeginCell().MustStoreUInt(tag*1000+uint64(i), 64)
		for builder.BitsUsed()+64 <= 512 {
			builder.MustStoreUInt(tag, 64)
		}
		if c != nil {
			builder.MustStoreRef(c)
		}
		c = builder.EndCell()
	}
	return c
}

// statOracleAccount is the state of the account before the block.
type statOracleAccount struct {
	code, data *cell.Cell
	// initData is the data the address was derived from. A destroyed account can
	// be deployed again with it.
	initData *cell.Cell
	extra    bool
	// unpaid makes the first transaction owe a storage fee it cannot pay, large
	// enough to freeze the account.
	unpaid bool
}

func (a statOracleAccount) build(t *testing.T, msgs func(addr *address.Address) []*cell.Cell) *statOracleBlock {
	t.Helper()

	balance := uint64(5_000_000_000)
	if a.unpaid {
		balance = 1000
	}
	storage := func(extra bool) *cell.Cell {
		builder := cell.BeginCell().MustStoreUInt(49_000_000_000_003, 64).MustStoreCoins(balance)
		if extra {
			dict := cell.NewDict(32)
			if err := dict.SetIntKey(big.NewInt(100), cell.BeginCell().MustStoreVarUInt(7, 32).EndCell()); err != nil {
				t.Fatal(err)
			}
			builder.MustStoreDict(dict)
		} else {
			builder.MustStoreBoolBit(false)
		}
		return builder.MustStoreUInt(1, 1).MustStoreBuilder(statOracleStateInit(a.code, a.data).ToBuilder()).EndCell()
	}
	usage, dict, err := transactionComputeAccountStorageStat(storage(false), 0)
	if err != nil {
		t.Fatal(err)
	}
	if usage.cells < 26 {
		t.Fatalf("the account has %d cells and stores no dictionary hash", usage.cells)
	}

	lastPaid := uint64(statOracleNow)
	if a.unpaid {
		// 0.4 TON at the prices of the fixture config, between the limits that
		// freeze an account and that delete it.
		lastPaid -= 400_000_000 * 65536 / (usage.bits + 500*usage.cells)
	}
	addr := address.NewAddress(0, 0, statOracleStateInit(a.code, a.initData).Hash())
	account := cell.BeginCell().MustStoreUInt(1, 1).MustStoreAddr(addr).
		MustStoreVarUInt(usage.cells, 7).MustStoreVarUInt(usage.bits, 7).
		MustStoreUInt(1, 3).MustStoreSlice(dict.Hash(), 256).
		MustStoreUInt(lastPaid, 32).MustStoreUInt(0, 1).
		MustStoreBuilder(storage(a.extra).ToBuilder()).EndCell()
	return &statOracleBlock{
		addr: addr,
		dict: dict,
		shard: cell.BeginCell().MustStoreRef(account).
			MustStoreSlice(bytes.Repeat([]byte{0x11}, 32), 256).MustStoreUInt(49_000_000_000_001, 64).EndCell(),
		msgs: msgs(addr),
	}
}

func statOracleMessage(dst *address.Address, index int, value uint64, stateInit *cell.Cell, op uint64, ref *cell.Cell) *cell.Cell {
	body := cell.BeginCell().MustStoreUInt(op, 8)
	if ref != nil {
		body.MustStoreRef(ref)
	}
	builder := cell.BeginCell().MustStoreUInt(0b0100, 4).
		MustStoreAddr(address.NewAddress(0, 0, bytes.Repeat([]byte{0x77}, 32))).MustStoreAddr(dst).
		MustStoreCoins(value).MustStoreBoolBit(false).MustStoreCoins(0).MustStoreCoins(0).
		MustStoreUInt(48_000_000_000_001+2*uint64(index), 64).MustStoreUInt(1_700_000_000, 32)
	if stateInit != nil {
		builder.MustStoreUInt(0b11, 2).MustStoreRef(stateInit)
	} else {
		builder.MustStoreUInt(0, 1)
	}
	return builder.MustStoreUInt(1, 1).MustStoreRef(body.EndCell()).EndCell()
}

// statOracleOutMessage is what a destroyed account sends its balance with.
func statOracleOutMessage() *cell.Cell {
	return cell.BeginCell().MustStoreUInt(0b0100, 4).MustStoreUInt(0, 2).
		MustStoreAddr(address.NewAddress(0, 0, bytes.Repeat([]byte{0x33}, 32))).MustStoreCoins(0).
		MustStoreBoolBit(false).MustStoreCoins(0).MustStoreCoins(0).MustStoreUInt(0, 64).MustStoreUInt(0, 32).
		MustStoreUInt(0, 1).MustStoreUInt(0, 1).EndCell()
}

const statOracleValue = uint64(1_000_000_000)

var statOracleScenarios = []statOracleScenario{
	{name: "destroy_redeploy", build: func(t *testing.T, seed uint64) *statOracleBlock {
		code, init := statOracleCode(statOracleChain(20, seed*7+1)), statOracleData(seed, statOracleChain(1, seed*7+4))
		return statOracleAccount{code: code, data: statOracleData(1, statOracleChain(21, seed*7+2)), initData: init}.
			build(t, func(addr *address.Address) []*cell.Cell {
				return []*cell.Cell{
					statOracleMessage(addr, 0, statOracleValue, nil, statOracleDestroy, statOracleOutMessage()),
					statOracleMessage(addr, 1, statOracleValue, statOracleStateInit(code, init), statOracleKeep, nil),
				}
			})
	}},
	{name: "destroy_with_extra_currency", build: func(t *testing.T, seed uint64) *statOracleBlock {
		return statOracleAccount{
			code:     statOracleCode(statOracleChain(20, seed*7+1)),
			data:     statOracleData(1, statOracleChain(21, seed*7+2)),
			initData: statOracleData(seed),
			extra:    true,
		}.build(t, func(addr *address.Address) []*cell.Cell {
			return []*cell.Cell{statOracleMessage(addr, 0, statOracleValue, nil, statOracleDestroy, statOracleOutMessage())}
		})
	}},
	{name: "removed_then_stored_again", build: func(t *testing.T, seed uint64) *statOracleBlock {
		child := statOracleChain(5, seed*7+2)
		return statOracleAccount{
			code:     statOracleCode(statOracleChain(40, seed*7+1)),
			data:     statOracleData(5, child),
			initData: statOracleData(seed),
		}.build(t, func(addr *address.Address) []*cell.Cell {
			return []*cell.Cell{
				statOracleMessage(addr, 0, statOracleValue, nil, statOracleDrop, nil),
				statOracleMessage(addr, 1, statOracleValue, nil, statOracleStore, statOracleData(9, child)),
			}
		})
	}},
	// The first transaction learns from the hint that the child exists, without
	// a lookup. The second gets the same child in a message.
	{name: "hinted_child_stored_again", build: func(t *testing.T, seed uint64) *statOracleBlock {
		child := statOracleChain(5, seed*7+2)
		return statOracleAccount{
			code:     statOracleCode(statOracleChain(40, seed*7+1)),
			data:     statOracleData(5, child),
			initData: statOracleData(seed),
		}.build(t, func(addr *address.Address) []*cell.Cell {
			return []*cell.Cell{
				statOracleMessage(addr, 0, statOracleValue, nil, statOracleIncrement, nil),
				statOracleMessage(addr, 1, statOracleValue, nil, statOracleStore, statOracleData(9, child)),
			}
		})
	}},
	{name: "26_to_25", build: func(t *testing.T, seed uint64) *statOracleBlock {
		return statOracleAccount{
			code:     statOracleCode(statOracleChain(21, seed*7+1)),
			data:     statOracleData(5, statOracleChain(1, seed*7+2)),
			initData: statOracleData(seed),
		}.build(t, func(addr *address.Address) []*cell.Cell {
			return []*cell.Cell{statOracleMessage(addr, 0, statOracleValue, nil, statOracleDrop, nil)}
		})
	}},
	{name: "27_to_25_to_27", build: func(t *testing.T, seed uint64) *statOracleBlock {
		child := statOracleChain(2, seed*7+2)
		return statOracleAccount{
			code:     statOracleCode(statOracleChain(21, seed*7+1)),
			data:     statOracleData(5, child),
			initData: statOracleData(seed),
		}.build(t, func(addr *address.Address) []*cell.Cell {
			return []*cell.Cell{
				statOracleMessage(addr, 0, statOracleValue, nil, statOracleDrop, nil),
				statOracleMessage(addr, 1, statOracleValue, nil, statOracleStore, statOracleData(seed, child)),
				statOracleMessage(addr, 2, statOracleValue, nil, statOracleIncrement, nil),
			}
		})
	}},
	{name: "freeze_and_restore", build: func(t *testing.T, seed uint64) *statOracleBlock {
		code, data := statOracleCode(statOracleChain(20, seed*7+1)), statOracleData(1, statOracleChain(21, seed*7+2))
		return statOracleAccount{code: code, data: data, initData: statOracleData(seed), unpaid: true}.
			build(t, func(addr *address.Address) []*cell.Cell {
				return []*cell.Cell{
					statOracleMessage(addr, 0, 1000, nil, statOracleKeep, nil),
					statOracleMessage(addr, 1, statOracleValue, statOracleStateInit(code, data), statOracleDrop, nil),
					statOracleMessage(addr, 2, statOracleValue, nil, statOracleIncrement, nil),
				}
			})
	}},
	{name: "refused_growth", build: func(t *testing.T, seed uint64) *statOracleBlock {
		child := statOracleChain(4, seed*7+2)
		return statOracleAccount{
			code:     statOracleCode(statOracleChain(20, seed*7+1)),
			data:     statOracleData(5, child),
			initData: statOracleData(seed),
		}.build(t, func(addr *address.Address) []*cell.Cell {
			grown := statOracleData(9, child, child, statOracleChain(30, seed*7+3))
			return []*cell.Cell{
				statOracleMessage(addr, 0, statOracleValue, nil, statOracleStore, grown),
				statOracleMessage(addr, 1, statOracleValue, nil, statOracleDrop, nil),
				statOracleMessage(addr, 2, statOracleValue, nil, statOracleStore, statOracleData(1, child)),
			}
		})
	}},
	// Freezing an account whose address belongs to the frozen state leaves it
	// uninitialized. Before version 13 C++ still calls it frozen until the end of
	// the block.
	{name: "uninit_and_restore", since: 13, build: func(t *testing.T, seed uint64) *statOracleBlock {
		code, data := statOracleCode(statOracleChain(20, seed*7+1)), statOracleData(1, statOracleChain(21, seed*7+2))
		return statOracleAccount{code: code, data: data, initData: data, unpaid: true}.
			build(t, func(addr *address.Address) []*cell.Cell {
				return []*cell.Cell{
					statOracleMessage(addr, 0, 1000, nil, statOracleKeep, nil),
					statOracleMessage(addr, 1, statOracleValue, statOracleStateInit(code, data), statOracleDrop, nil),
					statOracleMessage(addr, 2, statOracleValue, nil, statOracleIncrement, nil),
				}
			})
	}},
	{name: "random", random: true, build: statOracleRandomBlock},
}

func statOracleTree(r *rand.Rand, cells int, pool []*cell.Cell) *cell.Cell {
	builder := cell.BeginCell().MustStoreUInt(r.Uint64(), 64)
	cells--
	children := 1 + r.Intn(2)
	for range children {
		if len(pool) > 0 && r.Intn(3) == 0 {
			builder.MustStoreRef(pool[r.Intn(len(pool))])
		} else if cells > 0 {
			builder.MustStoreRef(statOracleTree(r, cells/children, pool))
		}
	}
	for builder.BitsUsed() < 600 && r.Intn(4) != 0 {
		builder.MustStoreUInt(r.Uint64(), 64)
	}
	return builder.EndCell()
}

// statOracleRandomBlock mixes every operation. Most of the cells that enter the
// state are taken from the original one, because only those can be missing from
// a proof.
func statOracleRandomBlock(t *testing.T, seed uint64) *statOracleBlock {
	r := rand.New(rand.NewSource(int64(seed)))
	tail := statOracleTree(r, 1+r.Intn(30), nil)
	code := statOracleCode(tail)
	data := statOracleData(5, statOracleTree(r, 1+r.Intn(30), []*cell.Cell{tail}))

	var pool []*cell.Cell
	for {
		pool = pool[:0]
		root := cell.BeginCell().MustStoreRef(tail).MustStoreRef(data).EndCell()
		statOracleVisit(root, func(c *cell.Cell) {
			if c != root {
				pool = append(pool, c)
			}
		})
		if len(pool) >= 25 {
			break
		}
		data = statOracleData(5, data, statOracleTree(r, 10, nil))
	}

	initData := statOracleData(seed, pool[r.Intn(len(pool))])
	account := statOracleAccount{code: code, data: data, initData: initData, extra: r.Intn(4) == 0}
	if r.Intn(5) == 0 {
		// A frozen account is restored with the state it was frozen with.
		account.unpaid = true
		initData = data
	}
	return account.build(t, func(addr *address.Address) []*cell.Cell {
		var msgs []*cell.Cell
		for i := range 1 + r.Intn(6) {
			op := uint64(r.Intn(statOracleOperations))
			var ref *cell.Cell
			switch op {
			case statOracleStore:
				ref = statOracleData(uint64(r.Intn(3)), statOracleTree(r, 1+r.Intn(20), pool))
			case statOracleSetCode:
				ref = statOracleCode(statOracleTree(r, 1+r.Intn(20), pool))
			case statOracleCompareDrop:
				ref = pool[r.Intn(len(pool))]
			case statOracleDestroy, statOracleDestroyDrop:
				ref = statOracleOutMessage()
			}

			value := statOracleValue
			if account.unpaid && i == 0 {
				value = 1000
			}
			var stateInit *cell.Cell
			if r.Intn(2) == 0 {
				stateInit = statOracleStateInit(code, initData)
			}
			msgs = append(msgs, statOracleMessage(addr, i, value, stateInit, op, ref))
		}
		return msgs
	})
}
