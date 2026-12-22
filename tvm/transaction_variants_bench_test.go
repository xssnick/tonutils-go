package tvm

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

const scenarioCount = 128

type scenario struct {
	first  *PreparedMessage
	minLT  uint64
	signed bool
}

type scenarioResult struct {
	digest [32]byte
	txs    int
	steps  uint64
	gas    int64
}

// The signed request cannot be edited. For amount sweeps enter at the first
// internal message, adjusting both its first coin field and attached value.
func amountScenario(p *archiveReplay, n int) (scenario, error) {
	m := *p.trace[1].message.Message().AsInternal()
	s := m.Body.MustBeginParse()
	prefix := s.MustLoadSlice(96)
	principal, err := s.LoadCoins()
	if err != nil {
		return scenario{}, err
	}
	if principal != 42_000_000_000 || m.Amount.Nano().Uint64() != principal+80_000_000 {
		return scenario{}, fmt.Errorf("unexpected amount")
	}
	amount := principal + uint64(n)*1_000_000
	b := cell.BeginCell().MustStoreSlice(prefix, 96).MustStoreCoins(amount).MustStoreBuilder(s.MustToCell().ToBuilder())
	m.Amount = tlb.FromNanoTONU(amount + 80_000_000)
	m.Body = b.EndCell()
	cl, err := m.ToCell()
	if err != nil {
		return scenario{}, err
	}
	msg, err := PrepareMessage(cl)
	if err != nil {
		return scenario{}, err
	}
	return scenario{first: msg, minLT: p.block.blockCtx.BlockLTUint64() + 1}, nil
}

// Every run gets its own account entries, pending queue, and output digest.
// The digest covers every generated transaction and post-state, in order.
func (f *flowCase) simulate(s scenario) (scenarioResult, error) {
	return f.drive(f.p.block.machine, s, false, nil)
}

type traceCheck func(*PreparedAccount, *PreparedMessage, *TransactionExecutionResult) error

func (f *flowCase) drive(machine *TVM, s scenario, archive bool, check traceCheck) (scenarioResult, error) {
	p := f.p
	current := append([]*PreparedAccount(nil), p.initial...)
	pending := []*PreparedMessage{s.first}
	opts := TransactionOptions{LogicalTimeUint64: s.minLT}
	var stats scenarioResult
	sum := sha256.New()
	for len(pending) > 0 {
		i := 0
		for j := 1; j < len(pending); j++ {
			if pending[j].Message().AsInternal().CreatedLT < pending[i].Message().AsInternal().CreatedLT {
				i = j
			}
		}
		msg := pending[i]
		pending[i] = pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		addr := msg.Message().Msg.DestAddr()
		if addr == nil || addr.Type() != address.StdAddress || addr.Workchain() != 0 || addr.Anycast() != nil || len(addr.Data()) != 32 {
			return stats, fmt.Errorf("nonstandard destination %v", addr)
		}
		lane, ok := f.accounts[[32]byte(addr.Data())]
		if !ok {
			return stats, fmt.Errorf("unknown destination %s", addr)
		}
		res, err := machine.EmulateTransaction(p.block.blockCtx, current[lane], msg, opts)
		if err != nil {
			return stats, err
		}
		if res.TransactionCell == nil || res.NextAccount == nil || res.ExitCode != 0 || !res.Accepted {
			return stats, fmt.Errorf("tx %d exit=%d, accepted=%v", stats.txs, res.ExitCode, res.Accepted)
		}
		tx := res.TransactionCell.HashKey()
		post := res.NextAccount.ShardAccount().Account.HashKey()
		if archive {
			want, ok := f.expect[msg.Cell().HashKey()]
			if !ok || want.lane != lane || tx != want.tx.cell.HashKey() || post != cell.Hash(want.tx.parsed.StateUpdate.NewHash) {
				return stats, fmt.Errorf("tx %d mismatch input=%x tx=%x post=%x", stats.txs, msg.Cell().Hash(), tx, post)
			}
		} else {
			sum.Write(tx[:])
			sum.Write(post[:])
		}
		if check != nil {
			if err := check(current[lane], msg, res); err != nil {
				return stats, err
			}
		}
		current[lane] = res.NextAccount
		stats.txs++
		stats.steps += res.Steps
		stats.gas += res.GasUsed
		if stats.txs > len(p.trace) {
			return stats, fmt.Errorf("unexpected trace length")
		}
		for _, out := range res.OutMessages {
			if out.Msg.MsgType != tlb.MsgTypeInternal {
				continue
			}
			next, err := PrepareMessage(out.Cell)
			if err != nil {
				return stats, err
			}
			pending = append(pending, next)
		}
	}
	if s.signed && stats.txs != 19 || !s.signed && stats.txs != 18 {
		return stats, fmt.Errorf("incomplete scenario: %d", stats.txs)
	}
	if !archive {
		sum.Sum(stats.digest[:0])
	}
	return stats, nil
}

func makeScenarios(tb testing.TB, signed bool) (*flowCase, []scenario) {
	p := prepareArchive(tb)
	cases := make([]scenario, scenarioCount)
	if !signed {
		// Use one state snapshot after the real external request for all hypothetical
		// inbound amounts. These are isolated contract calls, not signed transfers.
		root := p.trace[0]
		r, err := p.checkOne(0, p.initial[root.lane], root.message)
		if err != nil {
			tb.Fatal(err)
		}
		p.initial[root.lane] = r.NextAccount
	}
	for i := range cases {
		if signed {
			cases[i] = scenario{first: p.trace[0].message, minLT: p.block.blockCtx.BlockLTUint64() + 1 + uint64(i), signed: true}
		} else {
			var err error
			cases[i], err = amountScenario(p, i)
			if err != nil {
				tb.Fatal(err)
			}
		}
	}
	return newFlowCase(p), cases
}

func scenarioDigest(rs []scenarioResult) [32]byte {
	h := sha256.New()
	var meta [24]byte
	for _, r := range rs {
		h.Write(r.digest[:])
		binary.BigEndian.PutUint64(meta[:8], uint64(r.txs))
		binary.BigEndian.PutUint64(meta[8:16], r.steps)
		binary.BigEndian.PutUint64(meta[16:24], uint64(r.gas))
		h.Write(meta[:])
	}
	var d [32]byte
	h.Sum(d[:0])
	return d
}

// Pinned using the serial, unmodified b4dc4a32 implementation.
func wantScenarioDigest(signed bool) string {
	if signed {
		return "5fce162f135e9a50773feb05bced669f24f7b8aa69de7fa9382eb850a2bf6fa1"
	}
	return "b3b4a650237caadb2a03fb6ea7d9195a965fb9a9b94f8e4193f3a215899ce59f"
}

func TestScenarios(t *testing.T) {
	for _, signed := range []bool{false, true} {
		f, cases := makeScenarios(t, signed)
		rs := make([]scenarioResult, len(cases))
		for i, s := range cases {
			r, err := f.simulate(s)
			if err != nil {
				t.Fatalf("scenario %d: %v", i, err)
			}
			rs[i] = r
		}
		seen := map[[32]byte]bool{}
		for i, r := range rs {
			if seen[r.digest] {
				t.Fatalf("repeated output %d", i)
			}
			seen[r.digest] = true
		}
		if got := fmt.Sprintf("%x", scenarioDigest(rs)); got != wantScenarioDigest(signed) {
			t.Fatal(got)
		}
		t.Logf("signed=%v distinct=%d digest=%x txs=%d steps=%d gas=%d", signed, len(seen), scenarioDigest(rs), rs[0].txs, rs[0].steps, rs[0].gas)
	}
}

// One independent call per iteration. Alternate the actual amount or the
// minimum logical time. No work queue or goroutine-to-goroutine sharing.
func BenchmarkSingle(b *testing.B) {
	for _, name := range []string{"SwapAmount", "RouteAmount", "SignedLT"} {
		b.Run(name, func(b *testing.B) {
			f, cases := makeScenarios(b, name == "SignedLT")
			p := f.p
			swap := p.trace[1]
			slot := 0
			for b.Loop() {
				s := cases[slot]
				slot = (slot + 1) % len(cases)
				if name == "SwapAmount" {
					r, err := p.block.machine.EmulateTransaction(p.block.blockCtx, p.initial[swap.lane], s.first, swap.tx.opts)
					if err != nil || r.TransactionCell == nil || r.NextAccount == nil || r.ExitCode != 0 {
						b.Fatalf("unexpected swap result: %v", err)
					}
				} else if _, err := f.simulate(s); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
