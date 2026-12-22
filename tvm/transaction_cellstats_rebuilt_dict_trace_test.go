package tvm

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

func TestTransactionCellStatsTracesReusedSubtreeThroughRebuiltDictionary(t *testing.T) {
	leftLeaf := cell.BeginCell().MustStoreUInt(0x11, 8).EndCell()
	leftValue := cell.BeginCell().MustStoreRef(leftLeaf).EndCell()
	rightValue := cell.BeginCell().MustStoreRef(
		cell.BeginCell().MustStoreUInt(0x22, 8).EndCell(),
	).EndCell()
	oldDict := cell.NewDict(8)
	if err := oldDict.Set(cell.BeginCell().MustStoreUInt(0x20, 8).EndCell(), leftValue); err != nil {
		t.Fatal(err)
	}
	if err := oldDict.Set(cell.BeginCell().MustStoreUInt(0xe0, 8).EndCell(), rightValue); err != nil {
		t.Fatal(err)
	}
	oldData := cell.BeginCell().MustStoreRef(oldDict.AsCell()).EndCell()
	predecessor := cell.BeginCell().MustStoreRef(oldData).EndCell()

	read := cell.NewReadSet(predecessor)
	tracedData, err := read.Root().MustBeginParse().LoadRefCell()
	if err != nil {
		t.Fatal(err)
	}
	tracedDictRoot, err := tracedData.MustBeginParse().LoadRefCell()
	if err != nil {
		t.Fatal(err)
	}
	nextDict := tracedDictRoot.AsDict(8)
	if err = nextDict.Set(
		cell.BeginCell().MustStoreUInt(0xf0, 8).EndCell(),
		cell.BeginCell().MustStoreUInt(0x33, 8).EndCell(),
	); err != nil {
		t.Fatal(err)
	}
	nextData := cell.BeginCell().MustStoreRef(nextDict.AsCell()).EndCell()

	if _, err = transactionCellStatsForRoots(true, nextData); err != nil {
		t.Fatal(err)
	}

	proof, err := read.Proof()
	if err != nil {
		t.Fatal(err)
	}
	proven, err := cell.UnwrapProof(proof, predecessor.Hash())
	if err != nil {
		t.Fatal(err)
	}
	provenData, err := proven.MustBeginParse().LoadRefCell()
	if err != nil {
		t.Fatal(err)
	}
	provenDictRoot, err := provenData.MustBeginParse().LoadRefCell()
	if err != nil {
		t.Fatal(err)
	}
	value, err := provenDictRoot.AsDict(8).LoadValue(
		cell.BeginCell().MustStoreUInt(0x20, 8).EndCell(),
	)
	if err != nil {
		t.Fatalf("load reused dictionary value: %v", err)
	}
	reused, err := value.LoadRefCell()
	if err != nil {
		t.Fatalf("load reused dictionary subtree: %v", err)
	}
	if reused.HashKey() != leftLeaf.HashKey() {
		t.Fatalf("reused subtree hash %x, want %x", reused.Hash(), leftLeaf.Hash())
	}
}

func TestTransactionCellStatsRejectsPrunedBranch(t *testing.T) {
	root := cell.BeginCell().
		MustStoreRef(cell.BeginCell().MustStoreUInt(0x11, 8).EndCell()).
		MustStoreRef(cell.BeginCell().MustStoreRef(
			cell.BeginCell().MustStoreUInt(0x55, 8).EndCell(),
		).EndCell()).
		EndCell()
	read := cell.NewReadSet(root)
	rootSlice, err := read.Root().BeginParse()
	if err != nil {
		t.Fatal(err)
	}
	used, err := rootSlice.LoadRefCell()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = transactionCellStatsForRoots(true, used); err != nil {
		t.Fatal(err)
	}
	proof, err := read.Proof()
	if err != nil {
		t.Fatal(err)
	}
	// A validator walks the proof virtualized, which is what turns the pruned
	// branch into a boundary: content the proof left out.
	proven, err := cell.UnwrapProofVirtualized(proof, root.Hash())
	if err != nil {
		t.Fatal(err)
	}
	provenSlice := proven.MustBeginParse()
	if _, err = provenSlice.LoadRefCell(); err != nil {
		t.Fatal(err)
	}
	pruned, err := provenSlice.LoadRefCell()
	if err != nil {
		t.Fatal(err)
	}
	if pruned.GetType() != cell.PrunedCellType || !pruned.IsVirtualized() {
		t.Fatal("fixture did not produce a virtualized pruned branch")
	}

	_, err = transactionCellStatsForRoots(false, pruned)
	if code, ok := vmerr.ErrorCode(err); !ok || code != vmerr.CodeVirtualization {
		t.Fatalf("error = %v, want virtualization", err)
	}
	// The boundary is found wherever it sits below the measured root.
	_, err = transactionCellStatsForRoots(false, proven)
	if code, ok := vmerr.ErrorCode(err); !ok || code != vmerr.CodeVirtualization {
		t.Fatalf("error below the root = %v, want virtualization", err)
	}
}

// A pruned branch that is not virtualized is content, not a hole: an account
// may keep a Merkle proof in its state or install one inside a library. The
// reference counts it like any other special cell (load_cell_slice_special
// only raises when effective_level < level), so a full-state walk must not
// mistake it for a proof boundary.
func TestTransactionCellStatsCountsPrunedBranchUnderMerkleProof(t *testing.T) {
	// The branch needs a child of its own: a bare leaf is kept in a proof as
	// is, being no bigger than the pruned branch that would replace it.
	source := cell.BeginCell().
		MustStoreUInt(0xA5, 8).
		MustStoreRef(cell.BeginCell().
			MustStoreUInt(0xBEEF, 16).
			MustStoreRef(cell.BeginCell().MustStoreUInt(0x55, 8).EndCell()).
			EndCell()).
		EndCell()
	proof := mustUsageProofWithLoadedRoot(t, source)
	if proof.GetType() != cell.MerkleProofCellType || proof.Level() != 0 {
		t.Fatalf("fixture is not a level-0 Merkle proof: type=%v level=%d", proof.GetType(), proof.Level())
	}
	state := cell.BeginCell().MustStoreUInt(1, 1).MustStoreRef(proof).EndCell()

	body, err := proof.PeekRef(0)
	if err != nil {
		t.Fatal(err)
	}
	pruned, err := body.PeekRef(0)
	if err != nil {
		t.Fatal(err)
	}
	if pruned.GetType() != cell.PrunedCellType || pruned.IsVirtualized() {
		t.Fatalf("fixture degenerated: type=%v virtualized=%v", pruned.GetType(), pruned.IsVirtualized())
	}

	stats, err := transactionCellStatsForRoots(false, state)
	if err != nil {
		t.Fatalf("stats over a stored Merkle proof: %v", err)
	}
	want := transactionUsage{
		cells: 4,
		bits:  uint64(state.BitsSize() + proof.BitsSize() + body.BitsSize() + pruned.BitsSize()),
	}
	if stats.usage != want {
		t.Fatalf("usage = %+v, want %+v", stats.usage, want)
	}
	if stats.merkleDepth != 1 {
		t.Fatalf("merkle depth = %d, want 1", stats.merkleDepth)
	}
}
