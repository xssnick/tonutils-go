package cell

import (
	"errors"
	"testing"
)

// The storage stat sizes every cell it loads. A pruned branch of a virtualized
// proof is not a cell of the tree, only the place where the proof stopped, and
// the reference refuses to size it (NewCellStorageStat::dfs loads through
// load_cell_slice_special and raises VmVirtError). The same pruned branch that
// is not virtualized is content — the body of a stored Merkle proof — and is
// counted as the 288-bit cell it is.
func TestCellStorageStatFailsOnProofBoundary(t *testing.T) {
	hidden := BeginCell().MustStoreUInt(0xB0DE, 16).MustStoreRef(BeginCell().MustStoreUInt(1, 8).EndCell()).EndCell()
	kept := BeginCell().MustStoreUInt(0x1EAF, 16).EndCell()
	root := BeginCell().MustStoreUInt(0xdd, 8).MustStoreRef(kept).MustStoreRef(hidden).EndCell()

	builder := NewMerkleProofBuilder(root)
	sl, err := builder.Root().BeginParse()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = sl.LoadRefCell(); err != nil {
		t.Fatal(err)
	}
	proof, err := builder.CreateProof()
	if err != nil {
		t.Fatal(err)
	}

	raw, err := UnwrapProof(proof, root.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if pruned := raw.MustPeekRef(1); pruned.GetType() != PrunedCellType || pruned.IsVirtualized() {
		t.Fatalf("fixture degenerated: type %v, virtualized %v", pruned.GetType(), pruned.IsVirtualized())
	}
	stat := NewCellStorageStat()
	if err = stat.AddCell(raw); err != nil {
		t.Fatalf("stored proof body: %v", err)
	}
	if got, want := stat.TotalStat(), (StorageStat{Cells: 3, Bits: 8 + 16 + 288, InternalRefs: 3}); got != want {
		t.Fatalf("stored proof body = %+v, want %+v", got, want)
	}

	virtual, err := UnwrapProofVirtualized(proof, root.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if boundary := virtual.MustPeekRef(1); boundary.GetType() != PrunedCellType || !boundary.IsVirtualized() {
		t.Fatalf("fixture degenerated: type %v, virtualized %v", boundary.GetType(), boundary.IsVirtualized())
	}
	if err = NewCellStorageStat().AddCell(virtual); !errors.Is(err, ErrCellStorageStatProofBoundary) {
		t.Fatalf("AddCell over a proof boundary = %v, want ErrCellStorageStatProofBoundary", err)
	}
	if err = NewCellStorageStat().AddProof(virtual, NewReadSet(nil)); !errors.Is(err, ErrCellStorageStatProofBoundary) {
		t.Fatalf("AddProof over a proof boundary = %v, want ErrCellStorageStatProofBoundary", err)
	}

	// A boundary the walk has no reason to load is not an error: the read set
	// already answers for it, as owning a usage node does in the reference.
	read := NewReadSet(virtual)
	read.Record(virtual.MustPeekRef(1))
	stat = NewCellStorageStat()
	if err = stat.AddProof(virtual, read); err != nil {
		t.Fatalf("AddProof with the boundary outside the proof: %v", err)
	}
	if got := stat.proofStat; got.ExternalRefs != 1 || got.Cells != 2 {
		t.Fatalf("proof stat = %+v, want two cells and one external reference", got)
	}

	// the full tree is unaffected
	stat = NewCellStorageStat()
	if err = stat.AddCell(root); err != nil {
		t.Fatal(err)
	}
	if got := stat.TotalStat(); got.Cells != 4 {
		t.Fatalf("full tree = %+v, want 4 cells", got)
	}
}
