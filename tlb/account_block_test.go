package tlb

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestListTransactionsSharesWalkBudget(t *testing.T) {
	accounts, err := NewShardAccountBlocksAugDict()
	if err != nil {
		t.Fatal(err)
	}
	tx := benchmarkTransaction(t)
	stateUpdate, err := ToCell(&tx.StateUpdate)
	if err != nil {
		t.Fatal(err)
	}

	for i := byte(0); i < 2; i++ {
		tx.AccountAddr[0] = i
		txCell, err := tx.ToCell()
		if err != nil {
			t.Fatal(err)
		}
		txs, err := NewAccountTransactionsAugDict()
		if err != nil {
			t.Fatal(err)
		}
		if err = txs.Set(cell.BeginCell().MustStoreUInt(tx.LT, 64).EndCell(), cell.BeginCell().MustStoreRef(txCell).EndCell()); err != nil {
			t.Fatal(err)
		}

		account := AccountBlock{Addr: tx.AccountAddr, Transactions: txs, StateUpdate: stateUpdate}
		value, err := account.ToCell()
		if err != nil {
			t.Fatal(err)
		}
		if err = accounts.Set(cell.BeginCell().MustStoreSlice(tx.AccountAddr, 256).EndCell(), value); err != nil {
			t.Fatal(err)
		}
	}

	accountBlocks, err := accounts.ToCell()
	if err != nil {
		t.Fatal(err)
	}
	block := Block{Extra: &BlockExtra{ShardAccountBlocks: accountBlocks}}

	// The account dictionary costs three visits and each transaction costs one.
	budget := cell.DictWalkBudget(4)
	if txs, err := block.ListTransactionsWithBudget(&budget); !errors.Is(err, cell.ErrDictWalkLimit) || txs != nil {
		t.Fatalf("short budget: transactions %d, error %v", len(txs), err)
	}
	budget = 5
	txs, err := block.ListTransactionsWithBudget(&budget)
	if err != nil || len(txs) != 2 || budget != 0 {
		t.Fatalf("exact budget: transactions %d, budget %d, error %v", len(txs), budget, err)
	}

	for i, got := range txs {
		tx.AccountAddr[0] = byte(i)
		want, err := tx.ToCell()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got.AccountAddr, tx.AccountAddr) || !bytes.Equal(got.Hash, want.Hash()) {
			t.Fatalf("transaction %d out of order or missing hash", i)
		}
	}
}

func TestListTransactionsWalkErrorPrecedesBadTransaction(t *testing.T) {
	// Both children of the augmented fork hold an invalid transaction.
	// A walk with one visit missing must still report the traversal limit.
	empty := cell.BeginCell().EndCell()
	leaf := cell.BeginCell().MustStoreUInt(0b110, 3).MustStoreUInt(63, 6).
		MustStoreUInt(0, 5).MustStoreRef(empty).EndCell()
	addr := make([]byte, 32)
	value := cell.BeginCell().MustStoreUInt(0, 5).MustStoreUInt(5, 4).MustStoreSlice(addr, 256).
		MustStoreUInt(0, 2).MustStoreUInt(0, 5).MustStoreRef(leaf).MustStoreRef(leaf).
		MustStoreRef(empty).EndCell()
	accounts := cell.NewDict(256)
	if err := accounts.Set(cell.BeginCell().MustStoreSlice(addr, 256).EndCell(), value); err != nil {
		t.Fatal(err)
	}
	root := cell.BeginCell().MustStoreBoolBit(true).MustStoreRef(accounts.AsCell()).EndCell()
	block := Block{Extra: &BlockExtra{ShardAccountBlocks: root}}

	budget := cell.DictWalkBudget(3)
	if txs, err := block.ListTransactionsWithBudget(&budget); !errors.Is(err, cell.ErrDictWalkLimit) || budget != 0 || txs != nil {
		t.Fatalf("short budget: transactions %d, budget %d, error %v", len(txs), budget, err)
	}

	budget = 4
	txs, err := block.ListTransactionsWithBudget(&budget)
	if err == nil || !strings.Contains(err.Error(), "failed to load tx from cell") || budget != 0 || txs != nil {
		t.Fatalf("invalid transaction: transactions %d, budget %d, error %v", len(txs), budget, err)
	}
}

func TestAccountBlockToCellMainnetGolden(t *testing.T) {
	block := loadMainnetBlock(t)

	var accounts ShardAccountBlocksAugDict
	if err := LoadFromCell(&accounts, block.Extra.ShardAccountBlocks.MustBeginParse()); err != nil {
		t.Fatal(err)
	}
	items, err := accounts.RangeExtra(false, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) == 0 {
		t.Fatal("mainnet block has no account blocks")
	}

	want, err := items[0].Value.Copy().ToCell()
	if err != nil {
		t.Fatal(err)
	}
	var accountBlock AccountBlock
	if err = LoadFromCell(&accountBlock, items[0].Value.Copy()); err != nil {
		t.Fatal(err)
	}

	rebuiltTransactions, err := NewAccountTransactionsAugDict()
	if err != nil {
		t.Fatal(err)
	}
	transactions, err := accountBlock.Transactions.RangeExtra(false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, transaction := range transactions {
		value, err := transaction.Value.Copy().ToCell()
		if err != nil {
			t.Fatal(err)
		}
		if err = rebuiltTransactions.Set(transaction.Key, value); err != nil {
			t.Fatal(err)
		}
	}
	accountBlock.Transactions = rebuiltTransactions

	got, err := accountBlock.ToCell()
	if err != nil {
		t.Fatal(err)
	}
	mustCellHashEqual(t, "mainnet account block", got, want)

	throughLoader, err := ToCell(&accountBlock)
	if err != nil {
		t.Fatal(err)
	}
	mustCellHashEqual(t, "mainnet account block through generic serializer", throughLoader, want)
}

func TestAccountBlockToCellRejectsInvalidRequiredFields(t *testing.T) {
	block := loadMainnetBlock(t)
	var accounts ShardAccountBlocksAugDict
	if err := LoadFromCell(&accounts, block.Extra.ShardAccountBlocks.MustBeginParse()); err != nil {
		t.Fatal(err)
	}
	items, err := accounts.RangeExtra(false, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) == 0 {
		t.Fatal("mainnet block has no account blocks")
	}
	var accountBlock AccountBlock
	if err = LoadFromCell(&accountBlock, items[0].Value.Copy()); err != nil {
		t.Fatal(err)
	}

	invalidAddress := accountBlock
	invalidAddress.Addr = invalidAddress.Addr[:31]
	if _, err = invalidAddress.ToCell(); err == nil {
		t.Fatal("short account address was accepted")
	}

	missingStateUpdate := accountBlock
	missingStateUpdate.StateUpdate = nil
	if _, err = missingStateUpdate.ToCell(); err == nil {
		t.Fatal("nil state update was accepted")
	}

	emptyTransactions, err := NewAccountTransactionsAugDict()
	if err != nil {
		t.Fatal(err)
	}
	missingTransactions := accountBlock
	missingTransactions.Transactions = emptyTransactions
	if _, err = missingTransactions.ToCell(); err == nil {
		t.Fatal("empty inline transaction dictionary was accepted")
	}
}
