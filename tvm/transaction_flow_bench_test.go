package tvm

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

type flowCase struct {
	p        *archiveReplay
	accounts map[[32]byte]int
	expect   map[cell.Hash]archiveTx
}

func newFlowCase(p *archiveReplay) *flowCase {
	f := &flowCase{p: p, accounts: make(map[[32]byte]int), expect: make(map[cell.Hash]archiveTx)}
	for i, a := range p.initial {
		f.accounts[[32]byte(a.Address().Data())] = i
	}
	for _, tx := range p.trace {
		f.expect[tx.tx.inMsgCell.HashKey()] = tx
	}
	return f
}

// Drive a trace from the external message alone. Hashes from the archive are
// used solely for verification. The pending queue receives actual outputs.
func (f *flowCase) run(machine *TVM) error {
	_, err := f.drive(machine, scenario{first: f.p.trace[0].message, minLT: f.p.block.blockCtx.BlockLTUint64() + 1, signed: true}, true, nil)
	return err
}

func TestToncenterGeneratedTrace(t *testing.T) {
	p := prepareArchive(t)
	if err := newFlowCase(p).run(p.block.machine); err != nil {
		t.Fatal(err)
	}
}

var startFirstCallTimer = func() func() time.Duration {
	start := time.Now()
	return func() time.Duration { return time.Since(start) }
}

// TestToncenterFirstCall runs on its own in a fresh process. Keep code
// parsing, archive I/O, and process startup outside the timed interval.
func TestToncenterFirstCall(t *testing.T) {
	scenario := os.Getenv("TVM_FIRST_CALL")
	if scenario == "" {
		t.Skip("requires a fresh process")
	}
	p := readArchive(t)
	flow := newFlowCase(p)
	root := p.trace[0]
	if sharedOpcodeDispatches != nil {
		t.Fatal("opcode registry was already initialized")
	}
	var raw archivedInput
	var key []byte
	switch scenario {
	case "KeyInit":
		p.block.machine = NewTVM()
		key = walletPublicKey(t, p)
	case "SignedBOC":
		raw = singleInput(p, 0)
	case "SwapBOC":
		raw = singleInput(p, 1)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	stop := startFirstCallTimer()
	if p.block.machine == nil {
		p.block.machine = NewTVM()
	}
	var err error
	switch scenario {
	case "KeyInit":
		p.block.machine = useWalletKey(t, p.block.machine, key)
	case "Init":
	case "SignedBOC", "SwapBOC":
		err = raw.run(p.block.machine, "AllBOC")
	case "Signed":
		_, err = p.checkOne(0, p.initial[root.lane], root.message)
	case "Swap":
		step := p.trace[1]
		_, err = p.checkOne(1, p.initial[step.lane], step.message)
	case "Trace":
		err = flow.run(p.block.machine)
	default:
		t.Fatalf("unknown first-call scenario %q", scenario)
	}
	elapsed := stop()
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("BenchmarkFirstCall/%s 1 %d ns/op %d B/op %d allocs/op\n", scenario, elapsed.Nanoseconds(), after.TotalAlloc-before.TotalAlloc, after.Mallocs-before.Mallocs)
}

func BenchmarkToncenter(b *testing.B) {
	p := prepareArchive(b)
	machine := p.block.machine
	flow := newFlowCase(p)
	root := p.trace[0]
	b.Run("Signed", func(b *testing.B) {
		for b.Loop() {
			if _, err := p.checkOne(0, p.initial[root.lane], root.message); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Swap", func(b *testing.B) {
		step := p.trace[1]
		for b.Loop() {
			if _, err := p.checkOne(1, p.initial[step.lane], step.message); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Trace", func(b *testing.B) {
		for b.Loop() {
			if err := flow.run(machine); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(19, "tx/op")
	})
}

type stateReplay struct {
	ctx     *BlockContext
	account *PreparedAccount
	msg     *PreparedMessage
	opts    TransactionOptions
}

func largeStateInputs(tb testing.TB) []debugPreparedMismatchReplay {
	tb.Helper()
	report := debugMismatchReportFromFile(tb, "testdata/tvm_replay_mismatch_regression.json")
	var cases []debugPreparedMismatchReplay
	for _, item := range report.Accounts {
		if debugMismatchIsBigMasterAccount(item) {
			cases = append(cases, debugPrepareMismatchReplay(tb, item))
		}
	}
	if len(cases) != 2 {
		tb.Fatal("unexpected cases")
	}
	return cases
}

func prepareStateReplay(tb testing.TB, c debugPreparedMismatchReplay, bind bool) stateReplay {
	ctx, err := c.config.blockContext()
	if err != nil {
		tb.Fatal(err)
	}
	account, err := PrepareAccount(c.from, c.config.Address)
	if err != nil {
		tb.Fatal(err)
	}
	msg, err := PrepareMessage(c.inMsg)
	if err != nil {
		tb.Fatal(err)
	}
	if bind {
		if _, err := ctx.ComputeAccountStorageStat(account); err != nil {
			tb.Fatal(err)
		}
	}
	return stateReplay{ctx, account, msg, c.config.txOptions()}
}

func TestLargeStateReplay(t *testing.T) {
	machine := NewTVM()
	for i, c := range largeStateInputs(t) {
		full, incremental := prepareStateReplay(t, c, false), prepareStateReplay(t, c, true)
		seen := map[cell.Hash]bool{}
		var start uint64
		for offset := range 32 {
			opts := full.opts
			if offset > 0 {
				opts.LogicalTimeUint64 = start + uint64(offset)
			}
			a, err := machine.EmulateTransaction(full.ctx, full.account, full.msg, opts)
			if err != nil {
				t.Fatal(err)
			}
			b, err := machine.EmulateTransaction(incremental.ctx, incremental.account, incremental.msg, opts)
			if err != nil {
				t.Fatal(err)
			}
			tx, post := a.TransactionCell.HashKey(), a.NextAccount.ShardAccount().Account.HashKey()
			if offset == 0 {
				if tx != cell.Hash(c.txHash) || post != cell.Hash(c.accountHash) {
					t.Fatalf("fixture %d: unexpected result", i)
				}
				start = a.StartLT
				t.Logf("case=%d cells=%d gas=%d steps=%d start=%d tx=%x post=%x", i, transactionStorageUsedUint64(full.account.runtime.storageInfo.StorageUsed.CellsUsed), a.GasUsed, a.Steps, start, tx, post)
			}
			if seen[tx] || a.StartLT != start+uint64(offset) {
				t.Fatalf("case %d duplicate result at %d", i, offset)
			}
			seen[tx] = true
			if tx != b.TransactionCell.HashKey() || post != b.NextAccount.ShardAccount().Account.HashKey() || a.Gas != b.Gas || a.GasUsed != b.GasUsed || a.Steps != b.Steps || a.ExitCode != b.ExitCode || a.EndLT != b.EndLT || b.StorageStatRecomputed || a.AccountStorageStat == nil || b.AccountStorageStat == nil || a.AccountStorageStat.HashKey() != b.AccountStorageStat.HashKey() {
				t.Fatalf("full/incremental mismatch for case %d, offset %d", i, offset)
			}
		}
		t.Logf("case=%d distinct transactions=%d", i, len(seen))
	}
}

func BenchmarkLargeState(b *testing.B) {
	machine := NewTVM()
	for i, c := range largeStateInputs(b) {
		for _, mode := range []string{"Prepared", "Bound", "Setup", "SetupBound", "FromScratch", "FromScratchBound"} {
			b.Run(fmt.Sprintf("State%d/%s", i, mode), func(b *testing.B) {
				bind := mode == "Bound" || mode == "SetupBound" || mode == "FromScratchBound"
				x := prepareStateReplay(b, c, bind)
				for b.Loop() {
					if mode != "Prepared" && mode != "Bound" {
						x = prepareStateReplay(b, c, bind)
						if mode == "Setup" || mode == "SetupBound" {
							continue
						}
					}
					r, err := machine.EmulateTransaction(x.ctx, x.account, x.msg, x.opts)
					if err != nil {
						b.Fatal(err)
					}
					if r.TransactionCell.HashKey() != cell.Hash(c.txHash) || r.NextAccount.ShardAccount().Account.HashKey() != cell.Hash(c.accountHash) {
						b.Fatal("large state replay mismatch")
					}
				}
			})
		}
	}
}
