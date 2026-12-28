package tlb

import (
	"bytes"
	"errors"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestBlockTransactionLookups(t *testing.T) {
	block := loadMainnetBlock(t)
	listBudget := cell.DefaultDictWalkBudget
	txs, err := block.ListTransactionsWithBudget(&listBudget)
	if err != nil {
		t.Fatal(err)
	}

	budget := cell.DefaultDictWalkBudget - listBudget
	var count, incoming, outgoing int
	err = block.WalkTransactionCellsWithBudget(&budget, func(account [32]byte, lt uint64, raw *cell.Cell) error {
		want := txs[count]
		count++
		if !bytes.Equal(want.AccountAddr, account[:]) || want.LT != lt || !bytes.Equal(want.Hash, raw.Hash()) {
			t.Fatalf("wrong transaction at position %d", count-1)
		}
		tx, err := block.FindTransaction(account, lt)
		if err != nil || !bytes.Equal(tx.Hash, want.Hash) || tx.LT != lt || !bytes.Equal(tx.AccountAddr, account[:]) {
			t.Fatalf("find transaction at LT %d: %v", lt, err)
		}

		var lean TransactionLean
		if err = Parse(&lean, raw); err != nil {
			return err
		}
		if lean.InMsg != nil {
			receiver, err := block.FindMessageReceiver(lean.InMsg.HashKey())
			if err != nil || receiver.HashKey() != raw.HashKey() {
				t.Fatalf("receiver at LT %d: %v", lt, err)
			}
			incoming++
		}
		if want.IO.Out == nil {
			return nil
		}
		return want.IO.Out.List.ForEachRaw(func(_ []byte, item cell.Slice) error {
			msg, err := item.LoadRefCell()
			if err != nil {
				return err
			}
			sender, err := block.FindMessageSender(msg.HashKey())
			if err != nil || sender.HashKey() != raw.HashKey() {
				t.Fatalf("sender at LT %d: %v", lt, err)
			}
			outgoing++
			return nil
		})
	})
	if err != nil || budget != 0 || count != len(txs) || incoming != 269 || outgoing != 57 {
		t.Fatalf("walk: %d transactions, %d in, %d out, budget %d, error %v", count, incoming, outgoing, budget, err)
	}
	if _, err := block.FindTransaction([32]byte(txs[0].AccountAddr), 0); !errors.Is(err, cell.ErrNoSuchKeyInDict) {
		t.Fatalf("missing LT: %v", err)
	}
}

// A lookup must be repeatable on its own proof. The proof prunes everything
// the lookup didn't open, so message and transaction cells get a level, and
// only their level-0 hashes are the original ones.
func TestBlockLookupsOnOwnProof(t *testing.T) {
	root, err := cell.FromBOC(mainnetBlockBOC)
	if err != nil {
		t.Fatal(err)
	}
	var full Block
	if err = Parse(&full, root); err != nil {
		t.Fatal(err)
	}

	prove := func(lookup func(*Block) error) *Block {
		t.Helper()
		builder := cell.NewMerkleProofBuilder(root)
		var traced Block
		if err := Parse(&traced, builder.Root()); err != nil {
			t.Fatal(err)
		}
		if err := lookup(&traced); err != nil {
			t.Fatal(err)
		}
		proof, err := builder.CreateProof()
		if err != nil {
			t.Fatal(err)
		}
		body, err := cell.UnwrapProof(proof, root.Hash())
		if err != nil {
			t.Fatal(err)
		}
		var proven Block
		if err = LoadFromCellAsProof(&proven, body.MustBeginParse(), false); err != nil {
			t.Fatal(err)
		}
		return &proven
	}

	leveled := 0
	check := func(raw *cell.Cell, lookup func(*Block) (*cell.Cell, error)) {
		t.Helper()
		proven := prove(func(b *Block) error {
			_, err := lookup(b)
			return err
		})
		got, err := lookup(proven)
		if err != nil {
			t.Fatal(err)
		}
		if got.HashKeyAt(0) != raw.HashKey() {
			t.Fatal("wrong transaction cell")
		}
		if got.Level() != 0 {
			leveled++
		}
	}

	wrongTx := 0
	err = full.WalkTransactionCells(func(account [32]byte, lt uint64, raw *cell.Cell) error {
		proven := prove(func(b *Block) error {
			_, err := b.FindTransaction(account, lt)
			return err
		})
		tx, err := proven.FindTransaction(account, lt)
		if err != nil {
			return err
		}
		if !bytes.Equal(tx.Hash, raw.Hash()) {
			wrongTx++
		}

		var lean TransactionLean
		if err = Parse(&lean, raw); err != nil {
			return err
		}
		if lean.InMsg != nil {
			hash := lean.InMsg.HashKey()
			check(raw, func(b *Block) (*cell.Cell, error) { return b.FindMessageReceiver(hash) })
		}

		var parsed Transaction
		if err = Parse(&parsed, raw); err != nil {
			return err
		}
		if parsed.IO.Out == nil {
			return nil
		}
		return parsed.IO.Out.List.ForEachRaw(func(_ []byte, item cell.Slice) error {
			msg, err := item.LoadRefCell()
			if err != nil {
				return err
			}
			hash := msg.HashKey()
			check(raw, func(b *Block) (*cell.Cell, error) { return b.FindMessageSender(hash) })
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if wrongTx != 0 {
		t.Fatalf("FindTransaction: %d wrong hashes", wrongTx)
	}
	if leveled == 0 {
		t.Fatal("no lookup returned a transaction with pruned children")
	}

	want, err := full.ListTransactions()
	if err != nil {
		t.Fatal(err)
	}
	proven := prove(func(b *Block) error {
		_, err := b.ListTransactions()
		return err
	})
	got, err := proven.ListTransactions()
	if err != nil || len(got) != len(want) {
		t.Fatalf("list on proof: %d of %d transactions, %v", len(got), len(want), err)
	}
	for i := range got {
		if !bytes.Equal(got[i].Hash, want[i].Hash) {
			t.Fatalf("list on proof: wrong hash of transaction %d", i)
		}
	}
}

func TestBlockWalkTransactionCellsStops(t *testing.T) {
	block := loadMainnetBlock(t)
	stop := errors.New("stop")
	visits := 0
	visit := func([32]byte, uint64, *cell.Cell) error {
		visits++
		return stop
	}
	if err := block.WalkTransactionCells(visit); err != stop || visits != 1 {
		t.Fatalf("visitor: %d calls, error %v", visits, err)
	}

	// A complete walk needs 2*n-1 account nodes and 2*m-n transaction
	// nodes for n accounts and m transactions.
	budget := cell.DictWalkBudget(234 + 2*269 - 2)
	visits = 0
	err := block.WalkTransactionCellsWithBudget(&budget, func([32]byte, uint64, *cell.Cell) error {
		visits++
		return nil
	})
	if !errors.Is(err, cell.ErrDictWalkLimit) || budget != 0 || visits != 268 {
		t.Fatalf("short budget: %d visits, %d remaining, error %v", visits, budget, err)
	}
}

func TestBlockEmptyLookups(t *testing.T) {
	empty := cell.BeginCell().MustStoreUInt(0, 6).EndCell()
	block := Block{Extra: &BlockExtra{
		ShardAccountBlocks: empty,
		InMsgDesc:          cell.BeginCell().MustStoreUInt(0, 10).EndCell(),
		OutMsgDesc:         empty,
	}}
	if _, err := block.FindTransaction([32]byte{}, 1); !errors.Is(err, cell.ErrNoSuchKeyInDict) {
		t.Fatalf("missing account: %v", err)
	}
	if _, err := block.FindMessageSender(cell.Hash{}); !errors.Is(err, cell.ErrNoSuchKeyInDict) {
		t.Fatalf("missing sender: %v", err)
	}
	if _, err := block.FindMessageReceiver(cell.Hash{}); !errors.Is(err, cell.ErrNoSuchKeyInDict) {
		t.Fatalf("missing receiver: %v", err)
	}
	var budget cell.DictWalkBudget
	if err := block.WalkTransactionCellsWithBudget(&budget, func([32]byte, uint64, *cell.Cell) error {
		t.Fatal("unexpected transaction")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBlockTransactionKeys(t *testing.T) {
	tx := benchmarkTransaction(t)
	account := [32]byte(tx.AccountAddr)
	tx.LT = 0
	raw, err := tx.ToCell()
	if err != nil {
		t.Fatal(err)
	}

	// hml_same$11 encodes the all-zero LT without a literal 64-bit key.
	makeBlock := func(addr [32]byte, txCell *cell.Cell) *Block {
		value := cell.BeginCell().MustStoreUInt(0, 5).
			MustStoreUInt(5, 4).MustStoreSlice(addr[:], 256).
			MustStoreUInt(0b110, 3).MustStoreUInt(64, 7).
			MustStoreUInt(0, 5).MustStoreRef(txCell).
			MustStoreRef(cell.BeginCell().EndCell())
		accounts := cell.NewDict(256)
		if err := accounts.SetBuilderByBytesKey(account[:], value); err != nil {
			t.Fatal(err)
		}
		root := cell.BeginCell().MustStoreDict(accounts).MustStoreUInt(0, 5).EndCell()
		return &Block{Extra: &BlockExtra{ShardAccountBlocks: root}}
	}
	block := makeBlock(account, raw)
	budget := cell.DictWalkBudget(2)
	err = block.WalkTransactionCellsWithBudget(&budget, func(addr [32]byte, lt uint64, got *cell.Cell) error {
		if addr != account || lt != 0 || got != raw {
			t.Fatal("wrong inline transaction")
		}
		return nil
	})
	if err != nil || budget != 0 {
		t.Fatalf("hml_same walk: budget %d, error %v", budget, err)
	}
	if got, err := block.FindTransaction(account, 0); err != nil || !bytes.Equal(got.Hash, raw.Hash()) {
		t.Fatalf("hml_same lookup: %v", err)
	}
	if _, err := makeBlock([32]byte{}, raw).FindTransaction(account, 0); err == nil {
		t.Fatal("accepted mismatched account block address")
	}
	if _, err := makeBlock(account, benchmarkTransactionCell(t)).FindTransaction(account, 0); err == nil {
		t.Fatal("accepted mismatched transaction LT")
	}
}

func TestBlockMessageDescriptors(t *testing.T) {
	msg := synthMsgFull(t, synthMsgParams{value: 10})
	env := synthEnvelope(t, msg, 0)
	tx := benchmarkTransactionCell(t)
	hash := msg.HashKey()
	descriptor := func(extra uint, tag uint64, bits uint, first, second *cell.Cell) *cell.Cell {
		d := cell.NewDict(256)
		value := cell.BeginCell().MustStoreUInt(0, extra).MustStoreUInt(tag, bits).
			MustStoreRef(first).MustStoreRef(second).MustStoreCoins(0)
		if err := d.SetBuilderByBytesKey(hash[:], value); err != nil {
			t.Fatal(err)
		}
		return cell.BeginCell().MustStoreDict(d).MustStoreUInt(0, extra).EndCell()
	}

	block := Block{Extra: &BlockExtra{
		InMsgDesc:  descriptor(9, 0b100, 3, env, tx),
		OutMsgDesc: descriptor(5, 0b10100, 5, env, tx),
	}}
	if got, err := block.FindMessageReceiver(hash); err != nil || got != tx {
		t.Fatalf("final import: %v", err)
	}
	if got, err := block.FindMessageSender(hash); err != nil || got != tx {
		t.Fatalf("deferred export: %v", err)
	}

	block.Extra.InMsgDesc = descriptor(9, 0b00101, 5, env, env)
	block.Extra.OutMsgDesc = descriptor(5, 0b011, 3, env, env)
	if _, err := block.FindMessageReceiver(hash); !errors.Is(err, ErrNoLocalTransaction) {
		t.Fatalf("deferred transit import: %v", err)
	}
	if _, err := block.FindMessageSender(hash); !errors.Is(err, ErrNoLocalTransaction) {
		t.Fatalf("transit export: %v", err)
	}

	block.Extra.InMsgDesc = descriptor(9, 0b000, 3, env, tx)
	block.Extra.OutMsgDesc = descriptor(5, 0b001, 3, env, env)
	if _, err := block.FindMessageReceiver(hash); err == nil {
		t.Fatal("accepted mismatched message hash")
	}
	if _, err := block.FindMessageSender(hash); err == nil {
		t.Fatal("accepted envelope instead of transaction")
	}
}

func BenchmarkBlockWalkTransactionCells(b *testing.B) {
	block := loadMainnetBlock(b)
	visit := func([32]byte, uint64, *cell.Cell) error { return nil }
	b.ReportAllocs()
	for b.Loop() {
		if err := block.WalkTransactionCells(visit); err != nil {
			b.Fatal(err)
		}
	}
}
