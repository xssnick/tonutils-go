package tvm

import (
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

// transactionComputeAccountStorageStat counts storage from scratch and builds
// its dictionary.
func transactionComputeAccountStorageStat(storage *cell.Cell, cellsHint uint64) (transactionUsage, *cell.Cell, error) {
	return transactionReplaceStorageStat(newTransactionAccountStorageStat(cellsHint), storage)
}

// transactionReplaceStorageStat moves stat to the state in storage and builds
// the dictionary of that state.
func transactionReplaceStorageStat(stat *transactionAccountStorageStat, storage *cell.Cell) (transactionUsage, *cell.Cell, error) {
	usage, err := stat.replaceStorage(storage)
	if err != nil {
		return transactionUsage{}, nil, err
	}
	root, err := stat.materialize()
	return usage, root, err
}

// transactionBoundStorageStat returns the stat a transaction of an account with
// the given storage and dictionary works on.
func transactionBoundStorageStat(t testing.TB, dict, storage *cell.Cell, used tlb.StorageUsed) *transactionAccountStorageStat {
	t.Helper()

	stat, err := transactionInitAccountStorageStat(dict, storage, used)
	if err != nil {
		t.Fatal(err)
	}
	return stat.child(nil)
}

// transactionStorageStatDict returns the dictionary of the stat account carries,
// including the changes it has not stored yet.
func transactionStorageStatDict(t testing.TB, account *PreparedAccount) *cell.Cell {
	t.Helper()

	if account.runtime.storageStat == nil {
		t.Fatal("account carries no storage stat")
	}
	root, err := account.runtime.storageStat.child(nil).materialize()
	if err != nil {
		t.Fatal(err)
	}
	return root
}
