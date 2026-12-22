package tvm

import (
	"encoding/hex"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

// These are the direct contract APIs, with a synthetic c7. They skip the
// transaction phases and must not be used as full transaction timings.
func directMessageCall(p *archiveReplay, i int) func(*TVM) (*MessageExecutionResult, error) {
	s := p.trace[i]
	account := p.initial[s.lane]
	block := p.block.blockCtx
	state := account.State()
	cfg := MessageEmulationConfig{Address: account.Address(), Now: block.Now(), BlockLTUint64: block.BlockLTUint64(), LogicalTimeUint64: s.tx.parsed.LT,
		Balance: state.Balance.Nano(), RandSeed: p.block.block.Extra.RandSeed, Config: block.Config(), Libraries: block.libraries}
	code, data := state.StateInit.Code, state.StateInit.Data
	if s.message.Message().MsgType == tlb.MsgTypeExternalIn {
		msg := s.message.Message().AsExternalIn()
		return func(m *TVM) (*MessageExecutionResult, error) { return m.EmulateExternalMessage(code, data, msg, cfg) }
	}
	msg := s.message.Message().AsInternal()
	amount := msg.Amount.Nano().Uint64()
	return func(m *TVM) (*MessageExecutionResult, error) {
		return m.EmulateInternalMessage(code, data, msg.Body, amount, cfg)
	}
}

// These reference values come from the unmodified Go implementation.
// The synthetic sender used by EmulateInternalMessage makes the first swap
// reject with exit 23. Only a full transaction reproduces that swap.
func TestDirectMessageParity(t *testing.T) {
	p := prepareArchive(t)
	for _, c := range []struct {
		index         int
		exit, gas     int64
		steps         uint64
		data, actions string
	}{
		{0, 0, 4939, 143, "49cd12393f7415cd9c7825a8ed4d5b88b685a8f135d38b28f1cbd5dc6d8576fe", "f8dd05a4ed3bb3ed0f33271673021b025ebfefa75cf9ce0ffbfbd0b003a09fe4"},
		{1, 23, 2089, 67, "007e15c63830f4e62e0188a95c0fa847196a35878dc77d68e9710d114699bee8", ""},
		{5, 0, 3993, 145, "007e15c63830f4e62e0188a95c0fa847196a35878dc77d68e9710d114699bee8", "96a296d224f285c67bee93c30f8a309157f0daa35dc5b87e410b78630a09cfc7"},
	} {
		r, err := directMessageCall(p, c.index)(p.block.machine)
		if err != nil {
			t.Fatal(err)
		}
		actions := ""
		if r.Actions != nil {
			actions = hex.EncodeToString(r.Actions.Hash())
		}
		if r.ExitCode != c.exit || !r.Accepted || r.GasUsed != c.gas || r.Steps != c.steps || hex.EncodeToString(r.Data.Hash()) != c.data || actions != c.actions {
			t.Fatalf("direct message at %d: exit=%d, gas=%d, steps=%d", c.index, r.ExitCode, r.GasUsed, r.Steps)
		}
	}
}

func BenchmarkDryRun(b *testing.B) {
	p := prepareArchive(b)
	for i, name := range []string{"External", "Internal", "ExternalPrepared"} {
		b.Run(name, func(b *testing.B) {
			call := directMessageCall(p, []int{0, 5, 0}[i])
			machine := p.block.machine
			if i == 2 {
				machine = useWalletKey(b, machine, walletPublicKey(b, p))
			}
			ref, err := call(p.block.machine)
			if err != nil {
				b.Fatal(err)
			}
			for b.Loop() {
				r, err := call(machine)
				if err != nil || r.Gas != ref.Gas || r.Steps != ref.Steps || r.ExitCode != ref.ExitCode || r.Data.HashKey() != ref.Data.HashKey() || r.Actions.HashKey() != ref.Actions.HashKey() {
					b.Fatalf("dry run mismatch: %v", err)
				}
			}
		})
	}
}

// Use standalone first transactions of three accounts from the bundled
// shard snapshot. Do not execute unrelated transactions in the timing loop.
var snapshotCases = []struct {
	name, hash string
	steps      uint64
}{
	{"NonCompute", "324182a90fd8910da2fe4a3b44f2a8d518b19290e78db3d7c452083f3da1799b", 0},
	{"Contract476", "3960aaa1541d86d495c1534523960474a1b2b6cad6cb347c70f11d8e901ed01e", 476},
	{"Contract510", "100fe3ba1bd9d19eae82015201b6edfafa77fefd95c70260ff5a5903df743cbe", 510},
}

func snapshotCall(tb testing.TB, p *preparedFatBlockReplay, hash string, steps uint64) func() {
	tb.Helper()
	for _, a := range p.accounts {
		tx := a.txs[0]
		if hex.EncodeToString(tx.hash) != hash {
			continue
		}
		acc, err := PrepareAccount(a.previous, a.addr)
		if err != nil {
			tb.Fatal(err)
		}
		msg, err := PrepareMessage(tx.inMsgCell)
		if err != nil {
			tb.Fatal(err)
		}
		return func() {
			r, err := p.machine.EmulateTransaction(p.blockCtx, acc, msg, tx.opts)
			if err != nil {
				tb.Fatal(err)
			}
			if r.TransactionCell == nil || r.NextAccount == nil || r.Steps != steps || r.TransactionCell.HashKey() != cell.Hash(tx.hash) || r.NextAccount.ShardAccount().Account.HashKey() != cell.Hash(tx.parsed.StateUpdate.NewHash) {
				tb.Fatalf("wrong replay %s", hash)
			}
		}
	}
	tb.Fatalf("missing fixture %s", hash)
	return nil
}

func TestSingleSnapshot(t *testing.T) {
	p := prepareFatBlockReplayFixture(t)
	for _, c := range snapshotCases {
		snapshotCall(t, p, c.hash, c.steps)()
	}
}
func BenchmarkSingleSnapshot(b *testing.B) {
	p := prepareFatBlockReplayFixture(b)
	for _, c := range snapshotCases {
		b.Run(c.name, func(b *testing.B) {
			run := snapshotCall(b, p, c.hash, c.steps)
			for b.Loop() {
				run()
			}
		})
	}
}
