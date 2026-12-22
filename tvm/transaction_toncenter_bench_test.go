package tvm

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

const walletTxHash = "bbd820df2f66af7587161d2c5f7518dbba4401b13c54550f799310be3e72f767"

type archiveTx struct {
	lane    int
	tx      fatBlockTransactionWork
	message *PreparedMessage
}

type archiveReplay struct {
	block   *preparedFatBlockReplay
	initial []*PreparedAccount
	trace   []archiveTx
}

// The state at MC 109172316 corresponds to shard 114085486. The next
// shard block explicitly references MC 109172314 for its configuration.
func prepareArchive(tb testing.TB) *archiveReplay {
	tb.Helper()
	p := readArchive(tb)
	p.block.machine = NewTVM()
	return p
}

func readArchive(tb testing.TB) *archiveReplay {
	tb.Helper()
	var f struct {
		Block, Config       string
		Accounts, Libraries map[string]string
		Trace               []string
	}
	raw, err := os.ReadFile("testdata/toncenter_114085487.json")
	if err != nil {
		tb.Fatal(err)
	}
	if err = json.Unmarshal(raw, &f); err != nil {
		tb.Fatal(err)
	}
	blockData, err := base64.StdEncoding.DecodeString(f.Block)
	if err != nil {
		tb.Fatal(err)
	}
	if fmt.Sprintf("%x", sha256.Sum256(blockData)) != "3f467ec9b634b97992e2f5b61846166707591a84689e7a0960ed38cf55fb690c" {
		tb.Fatal("unexpected block file hash")
	}
	root := fatBlockCell(tb, f.Block)
	if hex.EncodeToString(root.Hash()) != "8e05eb1de1e30e3cec1e8c274513a4f54696e19a9ae12efe862dba069b56fcdb" {
		tb.Fatal("unexpected block hash")
	}
	var block tlb.Block
	if err = tlb.Parse(&block, root); err != nil {
		tb.Fatal(err)
	}
	h := block.BlockInfo
	if h.SeqNo != 114085487 || h.MasterRef.SeqNo != 109172314 {
		tb.Fatalf("wrong block reference %d", h.SeqNo)
	}
	cfg, err := PrepareBlockchainConfig(fatBlockCell(tb, f.Config))
	if err != nil {
		tb.Fatal(err)
	}
	libraries := cell.NewDict(256)
	for key, src := range f.Libraries {
		cl := fatBlockCell(tb, src)
		if hex.EncodeToString(cl.Hash()) != key {
			tb.Fatalf("library hash mismatch %s", key)
		}
		if err = libraries.Set(cell.BeginCell().MustStoreSlice(cl.Hash(), 256).EndCell(), cell.BeginCell().MustStoreRef(cl).EndCell()); err != nil {
			tb.Fatal(err)
		}
	}
	ctx, err := cfg.NewBlockContext(BlockOptions{Now: h.GenUtime, BlockLTUint64: h.StartLt, RandSeed: block.Extra.RandSeed, Libraries: []*cell.Cell{libraries.AsCell()}})
	if err != nil {
		tb.Fatal(err)
	}
	lanes, err := fatBlockAccountBlocks(&block)
	if err != nil {
		tb.Fatal(err)
	}
	if len(lanes) != 20 || fatBlockCountTransactions(lanes) != 46 {
		tb.Fatal("incomplete block")
	}
	p := &archiveReplay{block: &preparedFatBlockReplay{block: &block, accounts: lanes, blockCtx: ctx}, initial: make([]*PreparedAccount, len(lanes))}
	wanted := make(map[string]bool)
	for _, hash := range f.Trace {
		wanted[hash] = true
	}
	for i := range lanes {
		lane := &lanes[i]
		lane.id = hex.EncodeToString(lane.account)
		lane.previous = fatBlockShardAccount(tb, f.Accounts[lane.id])
		lane.addr = address.NewAddress(0, 0, lane.account)
		if !bytes.Equal(lane.previous.Account.Hash(), lane.txs[0].parsed.StateUpdate.OldHash) || lane.previous.LastTransLT != lane.txs[0].parsed.PrevTxLT || !bytes.Equal(lane.previous.LastTransHash, lane.txs[0].parsed.PrevTxHash) {
			tb.Fatalf("wrong start for %s", lane.id)
		}
		p.initial[i], err = PrepareAccount(lane.previous, lane.addr)
		if err != nil {
			tb.Fatal(err)
		}
		for j := range lane.txs {
			tx := &lane.txs[j]
			tx.opts.LogicalTimeUint64 = tx.parsed.LT
			if !wanted[hex.EncodeToString(tx.hash)] {
				continue
			}
			m, err := PrepareMessage(tx.inMsgCell)
			if err != nil {
				tb.Fatal(err)
			}
			p.trace = append(p.trace, archiveTx{lane: i, tx: *tx, message: m})
		}
	}
	sort.SliceStable(p.trace, func(i, j int) bool { return p.trace[i].tx.parsed.LT < p.trace[j].tx.parsed.LT })
	if len(p.trace) != 19 || hex.EncodeToString(p.trace[0].tx.hash) != walletTxHash {
		tb.Fatal("wrong trace")
	}
	return p
}

func (p *archiveReplay) checkOne(i int, account *PreparedAccount, m *PreparedMessage) (*TransactionExecutionResult, error) {
	step := p.trace[i]
	res, err := p.block.machine.EmulateTransaction(p.block.blockCtx, account, m, step.tx.opts)
	if err != nil {
		return nil, fmt.Errorf("tx %d: %w", i, err)
	}
	if res.TransactionCell == nil || res.NextAccount == nil {
		return nil, fmt.Errorf("incomplete transaction %d exit=%d, missing library %x", i, res.ExitCode, res.MissingLibrary)
	}
	if !bytes.Equal(res.TransactionCell.Hash(), step.tx.hash) || !bytes.Equal(res.NextAccount.ShardAccount().Account.Hash(), step.tx.parsed.StateUpdate.NewHash) {
		return nil, fmt.Errorf("tx %d lt=%d got=%x want=%x, gas=%d exit=%d steps=%d missing=%x", i, step.tx.parsed.LT, res.TransactionCell.Hash(), step.tx.hash, res.GasUsed, res.ExitCode, res.Steps, res.MissingLibrary)
	}
	return res, nil
}

func TestToncenterArchive(t *testing.T) {
	p := prepareArchive(t)
	t.Run("block", func(t *testing.T) {
		for i := range p.block.accounts {
			if err := p.block.replayAccount(&p.block.accounts[i], true); err != nil {
				t.Error(err)
			}
		}
	})
	t.Run("trace", func(t *testing.T) {
		current := append([]*PreparedAccount(nil), p.initial...)
		var steps uint64
		var gas int64
		for i, s := range p.trace {
			res, err := p.checkOne(i, current[s.lane], s.message)
			if err != nil {
				t.Fatal(err)
			}
			steps += res.Steps
			gas += res.GasUsed
			t.Logf("tx=%02d lt=%d exit=%d gas=%d steps=%d out=%d hash=%x account=%x", i, res.StartLT, res.ExitCode, res.GasUsed, res.Steps, len(res.OutMessages), res.TransactionCell.Hash(), res.NextAccount.ShardAccount().Account.Hash())
			current[s.lane] = res.NextAccount
		}
		t.Logf("steps=%d gas=%d", steps, gas)
	})
}
