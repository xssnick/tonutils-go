package tvm

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// A parent can be inserted in the inline set and return after a descendant
// has forced a spill. Its Merkle depth must be visible to subsequent users.
func TestTransactionDepthSetSharedProof(t *testing.T) {
	for _, n := range []int{1, 29, 30, 31, 32, 63} {
		head := cell.BeginCell().EndCell()
		for i := range n {
			head = cell.BeginCell().MustStoreUInt(uint64(i), 8).MustStoreRef(head).EndCell()
		}
		proof, err := cell.CreateMerkleProof(head)
		if err != nil {
			t.Fatal(err)
		}
		parent := cell.BeginCell().MustStoreRef(proof).MustStoreRef(proof).EndCell()
		scan := transactionMessageScan{limit: transactionUsage{cells: 100, bits: 10000}}
		for _, c := range []*cell.Cell{parent, proof, parent} {
			d, err := scan.cell(c)
			if err != nil || d != 1 || scan.usage.cells != uint64(n+3) || scan.refs != uint64(n+3) {
				t.Fatalf("n=%d: depth=%d cells=%d refs=%d error=%v", n, d, scan.usage.cells, scan.refs, err)
			}
		}
		if (scan.seen.spill != nil) != (n+3 > len(scan.seen.keys)) {
			t.Fatalf("unexpected spill at %d", n)
		}
	}
	var set transactionDepthSet
	for i := range 80 {
		set.insert(cell.Hash{31: byte(i)}, uint16(4+i))
	}
	for i := range 81 {
		d, ok := set.lookup(cell.Hash{31: byte(i)})
		if ok != (i < 80) || ok && d != uint16(4+i) {
			t.Fatalf("bad lookup at %d", i)
		}
	}
}
