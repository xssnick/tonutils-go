package tvm

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// Per-call wall time, including scheduler, GC and OS pauses. This is separate
// from testing.B averages and from TestToncenterFirstCall. One invocation
// handles one scenario at a time, with no background load generators.
func TestSingleLatency(t *testing.T) {
	name := os.Getenv("TVM_LATENCY")
	if name == "" {
		t.Skip("set TVM_LATENCY to measure individual calls")
	}
	count, err := strconv.Atoi(os.Getenv("TVM_SAMPLES"))
	if err != nil || count < 100 {
		t.Fatal("set TVM_SAMPLES >= 100")
	}
	var run func() error
	switch name {
	case "Clock":
		run = func() error { return nil }
	case "Signed", "SignedPrepared", "Swap", "Trace", "TracePrepared", "Check":
		p := prepareArchive(t)
		if name == "SignedPrepared" || name == "TracePrepared" {
			p.block.machine = useWalletKey(t, p.block.machine, walletPublicKey(t, p))
		}
		i := 0
		if name == "Swap" {
			i = 1
		}
		in := p.trace[i]
		acc := p.initial[in.lane]
		f := newFlowCase(p)
		switch name {
		case "Trace", "TracePrepared":
			run = func() error { return f.run(p.block.machine) }
		case "Check":
			run = func() error {
				ok, err := p.block.machine.CheckExternalMessageAccepted(p.block.blockCtx, acc, in.message, in.tx.opts)
				if err == nil && !ok {
					return fmt.Errorf("message rejected")
				}
				return err
			}
		default:
			run = func() error { _, err := p.checkOne(i, acc, in.message); return err }
		}
	case "SwapAmount", "RouteAmount":
		f, inputs := makeScenarios(t, false)
		p := f.p
		swap := p.trace[1]
		pos := 0
		run = func() error {
			in := inputs[pos]
			pos = (pos + 1) % len(inputs)
			if name == "RouteAmount" {
				_, err := f.simulate(in)
				return err
			}
			r, err := p.block.machine.EmulateTransaction(p.block.blockCtx, p.initial[swap.lane], in.first, swap.tx.opts)
			if err == nil && (r.TransactionCell == nil || r.NextAccount == nil || r.ExitCode != 0) {
				return fmt.Errorf("invalid swap")
			}
			return err
		}
	case "VarySignature", "VarySignaturePrepared":
		p := prepareArchive(t)
		block := p.block.blockCtx
		inputs := newWalletInputs(t, block)
		m := p.block.machine
		if name == "VarySignaturePrepared" {
			m = useWalletKey(t, m, inputs.pub)
		}
		pos := 0
		run = func() error {
			r, err := m.EmulateTransaction(block, inputs.account, inputs.messages[pos], TransactionOptions{})
			pos = (pos + 1) % len(inputs.messages)
			if err == nil && (!r.Accepted || r.ExitCode != 0 || r.TransactionCell == nil) {
				return fmt.Errorf("signature check failed")
			}
			return err
		}
	case "Large", "Bound", "Large1", "Bound1":
		i := 0
		if name == "Large1" || name == "Bound1" {
			i = 1
		}
		c := largeStateInputs(t)[i]
		x := prepareStateReplay(t, c, name == "Bound" || name == "Bound1")
		m := NewTVM()
		run = func() error {
			r, err := m.EmulateTransaction(x.ctx, x.account, x.msg, x.opts)
			if err == nil && (r.TransactionCell.HashKey() != cell.Hash(c.txHash) || r.NextAccount.ShardAccount().Account.HashKey() != cell.Hash(c.accountHash)) {
				return fmt.Errorf("wrong state")
			}
			return err
		}
	default:
		t.Fatalf("unknown latency case %q", name)
	}
	samples := make([]time.Duration, count)
	for range 64 {
		if err := run(); err != nil {
			t.Fatal(err)
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	clock := startFirstCallTimer()
	var total time.Duration
	for i := range samples {
		t0 := clock()
		err := run()
		d := clock() - t0
		if err != nil {
			t.Fatal(err)
		}
		samples[i] = d
		total += d
	}
	runtime.ReadMemStats(&after)
	slices.Sort(samples)
	q := func(percent int) int64 { return samples[(count*percent+99)/100-1].Nanoseconds() }
	fmt.Printf("Latency %s %d %d %d %d %d %d %d %d %d %d\n", name, count, q(10), q(50), q(90), q(95), q(99), q(100), total.Nanoseconds()/int64(count), after.NumGC-before.NumGC, (after.TotalAlloc-before.TotalAlloc)/uint64(count))
}
