package tvm

import (
	"crypto/sha256"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// A call uses one key and one message. Keys rotate on every call, and 128
// different signed inputs are constructed offline before the clock starts.
func rotatingWallets(tb testing.TB, block *BlockContext, n int) []testWalletInputs {
	tb.Helper()
	inputs := make([]testWalletInputs, n)
	for k := range inputs {
		seed := sha256.Sum256([]byte(fmt.Sprintf("tonutils-go offline replay key %d", k)))
		inputs[k] = walletInputsForSeed(tb, block, seed[:], scenarioCount/n)
	}
	return inputs
}

func BenchmarkHotKeyMix(b *testing.B) {
	p := prepareArchive(b)
	block := p.block.blockCtx
	for _, n := range []int{1, 2, 4, 128} {
		b.Run(fmt.Sprintf("Keys%d", n), func(b *testing.B) {
			inputs := rotatingWallets(b, block, n)
			m := NewTVM()
			pos := 0
			for b.Loop() {
				a := &inputs[pos%n]
				r, err := m.EmulateTransaction(block, a.account, a.messages[pos/n], TransactionOptions{})
				if err != nil || !r.Accepted || r.ExitCode != 0 || r.TransactionCell == nil {
					b.Fatalf("input %d rejected: %v", pos, err)
				}
				pos = (pos + 1) % scenarioCount
			}
		})
	}
}

func TestHotKeyMix(t *testing.T) {
	// Generated with the unmodified upstream emulator at b4dc4a3.
	golden := map[int]string{
		1:   "004d9d869854adad763416058e7d7ea0b4e7edc704849fa7b381996c5f7cc4ae",
		2:   "d659e3fbdac346acd642b64caffa6ac7dc91b7dcb18b4d92ec8d7aef8c6f3e13",
		4:   "bbb390136b353e5feb1a1830848479f4b2b582782c5a4c810c130ef7e257c95a",
		128: "f7b91dad9d138b34670ee82691057e67805647b5e3e0dd26b3cf2f89e8ce8c23",
	}
	p := prepareArchive(t)
	block := p.block.blockCtx
	for _, n := range []int{1, 2, 4, 128} {
		inputs := rotatingWallets(t, block, n)
		m := NewTVM()
		digest := sha256.New()
		want := golden[n]
		for pass := range 3 {
			seen := make(map[cell.Hash]bool)
			digest.Reset()
			for pos := range scenarioCount {
				a := &inputs[pos%n]
				r, err := m.EmulateTransaction(block, a.account, a.messages[pos/n], TransactionOptions{})
				if err != nil || !r.Accepted || r.ExitCode != 0 || r.TransactionCell == nil || r.NextAccount == nil || len(r.OutMessages) != 1 {
					t.Fatalf("input %d rejected: %v", pos, err)
				}
				seen[r.TransactionCell.HashKey()] = true
				digest.Write(r.TransactionCell.Hash())
				digest.Write(r.NextAccount.ShardAccount().Account.Hash())
				digest.Write(r.OutMessages[0].Cell.Hash())
				fmt.Fprintf(digest, "%d %d %d\n", r.GasUsed, r.Steps, r.ExitCode)
			}
			if len(seen) != scenarioCount {
				t.Fatal("repeated transaction")
			}
			sum := fmt.Sprintf("%x", digest.Sum(nil))
			if sum != want {
				t.Fatalf("%d keys pass %d digest %s != %s", n, pass, sum, want)
			}
		}
		for _, in := range inputs {
			r, err := m.EmulateTransaction(block, in.account, in.invalid, TransactionOptions{})
			if err != nil || r.Accepted || r.TransactionCell != nil || r.ExitCode == 0 {
				t.Fatalf("%d keys: changed signature accepted or invalid error: %v", n, err)
			}
		}
		t.Logf("keys=%d unique=%d signed input digest=%s", n, scenarioCount, want)
	}
}

// Each variant changes the transaction logical time. The expected hashes
// are calculated with fresh accounts, before timing.
func BenchmarkHotStateLT(b *testing.B) {
	for i, c := range largeStateInputs(b) {
		m := NewTVM()
		var hashes [64][3]cell.Hash
		var start uint64
		for j := range hashes {
			single := prepareStateReplay(b, c, false)
			if j > 0 {
				single.opts.LogicalTimeUint64 = start + 7*uint64(j)
			}
			r, err := m.EmulateTransaction(single.ctx, single.account, single.msg, single.opts)
			if err != nil {
				b.Fatal(err)
			}
			if j == 0 {
				start = r.StartLT
			}
			hashes[j] = [3]cell.Hash{r.TransactionCell.HashKey(), r.NextAccount.ShardAccount().Account.HashKey(), r.AccountStorageStat.HashKey()}
		}
		for _, mode := range []string{"Prepared", "Bound"} {
			b.Run(fmt.Sprintf("State%d/%s", i, mode), func(b *testing.B) {
				x := prepareStateReplay(b, c, mode == "Bound")
				pos := 0
				for b.Loop() {
					x.opts.LogicalTimeUint64 = start + 7*uint64(pos)
					r, err := m.EmulateTransaction(x.ctx, x.account, x.msg, x.opts)
					if err != nil {
						b.Fatal(err)
					}
					got := [3]cell.Hash{r.TransactionCell.HashKey(), r.NextAccount.ShardAccount().Account.HashKey(), r.AccountStorageStat.HashKey()}
					if got != hashes[pos] {
						b.Fatalf("wrong result at %d", pos)
					}
					pos = (pos + 1) % len(hashes)
				}
			})
		}
	}
}

// TestHotRamp measures one invocation at a time after the built-in opcode
// table has been initialized, with a new machine and a new prepared account.
// Use a fresh process for every series so shared tables start cold too.
func TestHotRamp(t *testing.T) {
	name := os.Getenv("TVM_RAMP")
	if name == "" {
		t.Skip("set TVM_RAMP")
	}
	count, err := strconv.Atoi(os.Getenv("TVM_SAMPLES"))
	if err != nil || count < 1 {
		t.Fatal("set TVM_SAMPLES")
	}
	p := prepareArchive(t)
	root := p.trace[0]
	if _, err = p.checkOne(1, p.initial[p.trace[1].lane], p.trace[1].message); err != nil {
		t.Fatal(err)
	}
	p.block.machine = NewTVM()
	run := func() error { _, err := p.checkOne(0, p.initial[root.lane], root.message); return err }
	switch name {
	case "Signed":
	case "SignedPrepared":
		p.block.machine = useWalletKey(t, p.block.machine, walletPublicKey(t, p))
	case "State0", "State1", "Bound0", "Bound1":
		idx := int(name[5] - '0')
		c := largeStateInputs(t)[idx]
		x := prepareStateReplay(t, c, name[:5] == "Bound")
		run = func() error {
			r, e := p.block.machine.EmulateTransaction(x.ctx, x.account, x.msg, x.opts)
			if e == nil && (r.TransactionCell.HashKey() != cell.Hash(c.txHash) || r.NextAccount.ShardAccount().Account.HashKey() != cell.Hash(c.accountHash)) {
				return fmt.Errorf("wrong state")
			}
			return e
		}
	default:
		t.Fatal("unknown ramp")
	}
	values := make([]int64, count)
	timer := startFirstCallTimer()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := range values {
		start := timer()
		err := run()
		values[i] = (timer() - start).Nanoseconds()
		if err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	fmt.Printf("Ramp %s %d %d %d", name, count, after.TotalAlloc-before.TotalAlloc, after.NumGC-before.NumGC)
	for _, v := range values {
		fmt.Printf(" %d", v)
	}
	fmt.Println()
}

// TestHotRetained estimates the marginal live heap of a warmed TVM or
// PreparedAccount. Prime process-wide structures, construct all inputs before
// sampling, then retain only the original inputs and machines across two GCs.
// No call timing is performed in this test.
func TestHotRetained(t *testing.T) {
	name := os.Getenv("TVM_RETAINED")
	if name == "" {
		t.Skip("set TVM_RETAINED")
	}
	const count = 16
	var run func(int)
	switch name {
	case "State0", "State1", "Bound0", "Bound1":
		c := largeStateInputs(t)[name[5]-'0']
		inputs := make([]stateReplay, count+1)
		for i := range inputs {
			inputs[i] = prepareStateReplay(t, c, name[:5] == "Bound")
		}
		m := NewTVM()
		run = func(i int) {
			a := &inputs[i]
			for range 4 {
				r, err := m.EmulateTransaction(a.ctx, a.account, a.msg, a.opts)
				if err != nil || r.TransactionCell.HashKey() != cell.Hash(c.txHash) || r.NextAccount.ShardAccount().Account.HashKey() != cell.Hash(c.accountHash) {
					t.Fatalf("state %d: %v", i, err)
				}
			}
		}
	case "Keys1", "Keys4", "Keys128":
		n, _ := strconv.Atoi(name[4:])
		p := prepareArchive(t)
		block := p.block.blockCtx
		inputs := rotatingWallets(t, block, n)
		machines := make([]*TVM, count+1)
		for i := range machines {
			machines[i] = NewTVM()
		}
		run = func(i int) {
			for pos := range 2 * scenarioCount {
				a := &inputs[pos%n]
				r, err := machines[i].EmulateTransaction(block, a.account, a.messages[(pos%scenarioCount)/n], TransactionOptions{})
				if err != nil || !r.Accepted || r.ExitCode != 0 || r.TransactionCell == nil {
					t.Fatalf("wallet %d: %v", i, err)
				}
			}
		}
	default:
		t.Fatalf("unknown case %q", name)
	}
	run(count)
	measure := func() int64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	before := measure()
	for i := range count {
		run(i)
	}
	after := measure()
	runtime.KeepAlive(run)
	fmt.Printf("Retained %s %d %d %d\n", name, count, before, after)
}
