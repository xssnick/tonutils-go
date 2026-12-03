package ton_test

import (
	"bytes"
	"os"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/ton"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func mainnetTransactionProof(tb testing.TB) (*tlb.Transaction, *tlb.ShardAccountBlocks) {
	tb.Helper()
	data, err := os.ReadFile("../tlb/testdata/block_0_8000000000000000_71398501.boc")
	if err != nil {
		tb.Fatal(err)
	}
	root, err := cell.FromBOC(data)
	if err != nil {
		tb.Fatal(err)
	}
	var block tlb.Block
	if err := tlb.Parse(&block, root); err != nil {
		tb.Fatal(err)
	}
	txs, err := block.ListTransactions()
	if err != nil || len(txs) == 0 {
		tb.Fatalf("list transactions: count %d, error %v", len(txs), err)
	}

	tx := txs[len(txs)/2]
	accountsRoot := block.Extra.ShardAccountBlocks
	builder := cell.NewMerkleProofBuilder(accountsRoot)
	var accounts tlb.ShardAccountBlocks
	if err := tlb.LoadFromCellAsProof(&accounts, builder.Root().MustBeginParse()); err != nil {
		tb.Fatal(err)
	}
	if err := ton.CheckTransactionProof(tx.Hash, tx.LT, tx.AccountAddr, &accounts); err != nil {
		tb.Fatal(err)
	}
	proof, err := builder.CreateProof()
	if err != nil {
		tb.Fatal(err)
	}
	wire, err := cell.FromBOC(proof.ToBOC())
	if err != nil {
		tb.Fatal(err)
	}
	body, err := cell.UnwrapProof(wire, accountsRoot.Hash())
	if err != nil {
		tb.Fatal(err)
	}
	var proven tlb.ShardAccountBlocks
	if err := tlb.LoadFromCellAsProof(&proven, body.MustBeginParse()); err != nil {
		tb.Fatal(err)
	}
	return tx, &proven
}

func TestCheckTransactionProofFromMainnetBlock(t *testing.T) {
	tx, proof := mainnetTransactionProof(t)
	if err := ton.CheckTransactionProof(tx.Hash, tx.LT, tx.AccountAddr, proof); err != nil {
		t.Fatal(err)
	}
	wrongHash := bytes.Clone(tx.Hash)
	wrongHash[0] ^= 1
	if err := ton.CheckTransactionProof(wrongHash, tx.LT, tx.AccountAddr, proof); err == nil {
		t.Fatal("accepted incorrect transaction hash")
	}
	if err := ton.CheckTransactionProof(tx.Hash, tx.LT, tx.AccountAddr[:31], proof); err == nil {
		t.Fatal("accepted a short account address")
	}

	// Supply the real account block under a shorter key with the same prefix.
	var account cell.Slice
	if err := proof.Accounts.LoadValueByBytesKeyInto(tx.AccountAddr, &account); err != nil {
		t.Fatal(err)
	}
	short, err := cell.NewAugDict(8, tlb.AugShardAccountBlocks{})
	if err != nil {
		t.Fatal(err)
	}
	if err := short.SetBuilderByBytesKey(tx.AccountAddr[:1], account.ToBuilder()); err != nil {
		t.Fatal(err)
	}
	shortProof := tlb.ShardAccountBlocks{Accounts: &tlb.ShardAccountBlocksAugDict{AugmentedDictionary: short}}
	if err := ton.CheckTransactionProof(tx.Hash, tx.LT, tx.AccountAddr, &shortProof); err == nil {
		t.Fatal("accepted an account dictionary keyed by an address prefix")
	}
}

func BenchmarkCheckTransactionProof(b *testing.B) {
	tx, proof := mainnetTransactionProof(b)
	b.ReportAllocs()
	for b.Loop() {
		if err := ton.CheckTransactionProof(tx.Hash, tx.LT, tx.AccountAddr, proof); err != nil {
			b.Fatal(err)
		}
	}
}
