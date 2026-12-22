package cell

import (
	"context"
	"encoding/hex"
	"errors"
	"testing"
)

// TestCompactMerkleUpdateKeptPrunedHashIsRecomputed pins that the default
// apply takes no cached hash from the update, a kept pruned branch included.
//
// The new state holds a pruned branch as data under a Merkle proof. The update
// carries that branch with its stored hash changed and its cached
// representation hash left as it was, and everything above it hashed over the
// cached value: the tree a TrustedHashes parse of forged bytes hands over. The
// header then names a root hash that no tree has.
func TestCompactMerkleUpdateKeptPrunedHashIsRecomputed(t *testing.T) {
	from := BeginCell().MustStoreUInt(1, 8).EndCell()

	subtree := func(tag uint64) *Cell {
		return BeginCell().MustStoreUInt(tag, 32).MustStoreRef(BeginCell().MustStoreUInt(tag, 8).EndCell()).EndCell()
	}
	honest, err := CreatePrunedBranch(subtree(1), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	forged, err := CreatePrunedBranch(subtree(2), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if honest.GetType() != PrunedCellType || forged.Level() != 1 {
		t.Fatal("expected level 1 pruned branches")
	}
	forged.setHashAt(0, honest.getHash(1))

	state := func(pruned *Cell) *Cell {
		proof, err := CreateMerkleProof(BeginCell().MustStoreUInt(7, 8).MustStoreRef(pruned).EndCell())
		if err != nil {
			t.Fatal(err)
		}
		return BeginCell().MustStoreUInt(2, 8).MustStoreRef(proof).EndCell()
	}
	claimed := state(forged)
	if claimed.Level() != 0 {
		t.Fatal("new state must have level 0")
	}

	// One old cell, not opened.
	update, err := createCompactMerkleUpdate(from, claimed, []byte{0}, 1, claimed)
	if err != nil {
		t.Fatal(err)
	}

	// The precondition of the hinted apply does not hold, and it shows: the
	// returned root does not hash to what it says.
	root, err := ApplyCompactMerkleUpdateHinted(context.Background(), from, update)
	if err != nil {
		t.Fatalf("hinted apply: %v", err)
	}
	reparsed, err := FromBOC(root.ToBOC())
	if err != nil {
		t.Fatal(err)
	}
	if reparsed.HashKey() == root.HashKey() {
		t.Fatal("the forged hash did not reach the hinted result; the case tests nothing")
	}

	if _, err = ApplyCompactMerkleUpdate(context.Background(), from, update); !errors.Is(err, ErrMerkleUpdateInvalid) {
		t.Fatalf("default apply over a forged kept pruned branch: %v", err)
	}

	// The same shape with honest hashes applies, kept branch and all.
	honestState := state(honest)
	update, err = createCompactMerkleUpdate(from, honestState, []byte{0}, 1, honestState)
	if err != nil {
		t.Fatal(err)
	}
	for name, apply := range map[string]func(from, update *Cell) (*Cell, error){
		"default": cmuNoCancel(ApplyCompactMerkleUpdate),
		"hinted":  cmuNoCancel(ApplyCompactMerkleUpdateHinted),
	} {
		if root, err = apply(from, update); err != nil {
			t.Fatalf("%s apply of the honest update: %v", name, err)
		}
		if err = cmuSameTree(root, honestState); err != nil {
			t.Fatalf("%s apply of the honest update: %v", name, err)
		}
	}
}

// cmuDeepMerkleCase is an old cell reused below one Merkle proof inside a cell
// X that the new state holds twice: plainly, and below two more Merkle proofs.
// filler pads the new state so that a parallel build really forks.
func cmuDeepMerkleCase(t *testing.T, sharedFirst bool, filler int) (*ReadSet, *Cell) {
	big := BeginCell().MustStoreSlice(make([]byte, 64), 512).EndCell()
	from := BeginCell().MustStoreUInt(1, 8).
		MustStoreRef(BeginCell().MustStoreUInt(7, 8).MustStoreRef(big).EndCell()).
		EndCell()

	rs := NewReadSet(from)
	root, err := rs.Root().BeginParse()
	if err != nil {
		t.Fatal(err)
	}
	old, err := root.PeekRefCellAt(0)
	if err != nil {
		t.Fatal(err)
	}

	proof := func(c *Cell) *Cell {
		p, err := CreateMerkleProof(c)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	x := BeginCell().MustStoreUInt(3, 8).
		MustStoreRef(proof(BeginCell().MustStoreUInt(9, 8).MustStoreRef(old).EndCell())).
		EndCell()
	deep := proof(proof(x))

	to := BeginCell().MustStoreUInt(2, 8)
	if sharedFirst {
		to.MustStoreRef(x).MustStoreRef(deep)
	} else {
		to.MustStoreRef(deep).MustStoreRef(x)
	}
	if filler > 0 {
		pad := BeginCell().MustStoreUInt(0xF1, 8).EndCell()
		for i := 0; i < filler; i++ {
			pad = BeginCell().MustStoreUInt(uint64(i), 32).MustStoreRef(pad).
				MustStoreRef(BeginCell().MustStoreUInt(uint64(i), 64).EndCell()).EndCell()
		}
		to.MustStoreRef(pad)
	}

	return rs, to.EndCell()
}

// TestCompactMerkleUpdateRepeatedCellBelowDeepMerkle is the transition the
// reference builder completes because it never descends a cell it has already
// built at another Merkle depth: X is first built at depth 0, and at depth 2 it
// becomes a level 3 pruned branch. The shared destination walk does descend it
// there and stands on the old cell at depth 3, where no boundary exists.
func TestCompactMerkleUpdateRepeatedCellBelowDeepMerkle(t *testing.T) {
	// update_hash of mu-generate (C++ 8fc6da30) for the unpadded transition.
	const reference = "2cae124bb4991ed483d346b204d68a278de77d81240427e366a8f3a7ada46a99"

	rs, to := cmuDeepMerkleCase(t, true, 0)
	update, err := rs.CreateCompactMerkleUpdate(to)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(update.Hash()); got != reference {
		t.Fatalf("update hash %s, reference builder gives %s", got, reference)
	}

	for _, filler := range []int{0, 600} {
		rs, to = cmuDeepMerkleCase(t, true, filler)
		var first Hash
		for _, workers := range []int{1, 2, 4, 8} {
			// The hint is what lets a build over this small record fork.
			build, err := rs.CreateCompactMerkleUpdateApplied(to, 4*proofParallelMinCells, workers)
			if err != nil {
				t.Fatalf("filler %d, workers %d: %v", filler, workers, err)
			}
			cmuCheckBuild(t, "deep merkle", rs.Source(), to, build)
			if workers == 1 {
				first = build.Update.HashKey()
			} else if build.Update.HashKey() != first {
				t.Fatalf("filler %d: update differs between 1 and %d workers", filler, workers)
			}
		}
	}
}

// TestCompactMerkleUpdateBoundaryBelowThreeMerkleCells is the other order: the
// deep occurrence comes first in reference order, so the old cell is really
// reached at Merkle depth 3 and the reference builder fails with a cell write
// error. So does the classic format, for either order.
func TestCompactMerkleUpdateBoundaryBelowThreeMerkleCells(t *testing.T) {
	for _, filler := range []int{0, 600} {
		for _, workers := range []int{1, 4} {
			rs, to := cmuDeepMerkleCase(t, false, filler)
			if _, err := rs.CreateCompactMerkleUpdateApplied(to, 4*proofParallelMinCells, workers); !errors.Is(err, errPrunedBranchLevel) {
				t.Fatalf("compact, filler %d, workers %d: %v", filler, workers, err)
			}

			for _, sharedFirst := range []bool{false, true} {
				rs, to = cmuDeepMerkleCase(t, sharedFirst, filler)
				if _, _, _, err := rs.CreateMerkleUpdateAppliedSized(to, 4*proofParallelMinCells, workers); !errors.Is(err, errPrunedBranchLevel) {
					t.Fatalf("classic, filler %d, workers %d: %v", filler, workers, err)
				}
			}
		}
	}
}

// TestCompactMerkleUpdateRightStatRecheck builds cells equal to old-state cells
// before anything around those old cells was read. The estimator costs them as
// bodies; the generator, which decides by hash once the record is complete,
// emits pruned branches for them, and those are larger.
func TestCompactMerkleUpdateRightStatRecheck(t *testing.T) {
	const count = 3000
	empty := BeginCell().EndCell()
	tree := func(tag uint64) *Cell {
		level := make([]*Cell, count)
		for i := range level {
			level[i] = BeginCell().MustStoreUInt(uint64(i), 32).MustStoreRef(empty).EndCell()
		}
		for len(level) > 1 {
			var next []*Cell
			for i := 0; i < len(level); i += 4 {
				b := BeginCell().MustStoreUInt(tag+uint64(len(next)), 32)
				for _, c := range level[i:min(i+4, len(level))] {
					b.MustStoreRef(c)
				}
				next = append(next, b.EndCell())
			}
			level = next
		}
		return level[0]
	}

	rs := NewReadSet(BeginCell().MustStoreUInt(1, 8).MustStoreRef(tree(0)).EndCell())
	to := BeginCell().MustStoreUInt(2, 8).MustStoreRef(tree(0xAA000000)).EndCell()

	stat := NewCompactMerkleUpdateRightStat(rs)
	if err := stat.AddRoot(to); err != nil {
		t.Fatal(err)
	}
	early := stat.EstimateSize()
	stat.Recheck()
	if stat.EstimateSize() != early {
		t.Fatalf("recheck moved the estimate from %d to %d with nothing read", early, stat.EstimateSize())
	}

	// Read the interior of the old tree: every old leaf becomes a known child.
	var read func(c *Cell)
	read = func(c *Cell) {
		s, err := c.BeginParse()
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < s.RefsNum(); i++ {
			child, err := s.PeekRefCellAt(i)
			if err != nil {
				t.Fatal(err)
			}
			if child.RefsNum() > 0 && child.BitsSize() == 32 && child.MustPeekRef(0).RefsNum() > 0 {
				read(child)
			}
		}
	}
	read(rs.Root())
	root, err := rs.Root().BeginParse()
	if err != nil {
		t.Fatal(err)
	}
	read(root.MustLoadRef().MustToCell())

	build, err := rs.CreateCompactMerkleUpdateApplied(to, 0)
	if err != nil {
		t.Fatal(err)
	}
	measured := cmuRightMeasure(t, build.Update)
	if early >= measured {
		t.Fatalf("early estimate %d is not below the measured right side %d; the case tests nothing", early, measured)
	}

	// A root that was already added is not walked again.
	if err = stat.AddRoot(to); err != nil {
		t.Fatal(err)
	}
	if stat.EstimateSize() != early {
		t.Fatalf("estimate moved from %d to %d on a repeated root", early, stat.EstimateSize())
	}

	stat.Recheck()
	rechecked := stat.EstimateSize()
	if rechecked < measured {
		t.Fatalf("estimate %d after a recheck is below the measured right side %d", rechecked, measured)
	}
	stat.Recheck()
	if stat.EstimateSize() != rechecked {
		t.Fatalf("a second recheck moved the estimate from %d to %d", rechecked, stat.EstimateSize())
	}

	// A walk that reaches such a cell again asks again on its own.
	late := NewCompactMerkleUpdateRightStat(rs)
	if err = late.AddRoot(to); err != nil {
		t.Fatal(err)
	}
	if late.EstimateSize() < measured {
		t.Fatalf("fresh estimate %d is below the measured right side %d", late.EstimateSize(), measured)
	}
}

// TestCompactMerkleUpdateRightStatTurnsTrackedOnRevisit covers the cheap half
// of the same rule: a cell costed as a body that a later walk reaches again
// after the source came to hold its hash.
func TestCompactMerkleUpdateRightStatTurnsTrackedOnRevisit(t *testing.T) {
	leaf := func() *Cell { return BeginCell().MustStoreUInt(5, 8).EndCell() }
	node := func() *Cell { return BeginCell().MustStoreUInt(6, 8).MustStoreRef(leaf()).EndCell() }
	old := BeginCell().MustStoreUInt(1, 8).
		MustStoreRef(BeginCell().MustStoreUInt(2, 8).MustStoreRef(node()).EndCell()).
		EndCell()
	rs := NewReadSet(old)

	stat := NewCompactMerkleUpdateRightStat(rs)
	if err := stat.AddRoot(BeginCell().MustStoreUInt(3, 8).MustStoreRef(node()).EndCell()); err != nil {
		t.Fatal(err)
	}
	before := stat.EstimateSize()

	// Open the old parent of the node: the source now holds the node's hash.
	root, err := rs.Root().BeginParse()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = root.MustLoadRef().MustToCell().BeginParse(); err != nil {
		t.Fatal(err)
	}

	if err = stat.AddRoot(BeginCell().MustStoreUInt(4, 8).MustStoreRef(node()).EndCell()); err != nil {
		t.Fatal(err)
	}
	// The second root's own body is 2+1+3 bytes; the node goes from its 6 byte
	// body to a 38 byte pruned branch.
	if want := before + 6 + (38 - 6); stat.EstimateSize() != want {
		t.Fatalf("estimate %d, want %d", stat.EstimateSize(), want)
	}
}

func TestCompactMerkleUpdateTooBigError(t *testing.T) {
	const bits = CompactMerkleUpdateMaxOldBits + 5
	_, err := packCompactOldBitmap(nil, bits)

	var tooBig *CompactMerkleUpdateTooBigError
	if !errors.As(err, &tooBig) || tooBig.Bits != bits {
		t.Fatalf("generator over the cap: %v", err)
	}
	if !errors.Is(err, ErrCompactMerkleUpdateTooBig) || errors.Is(err, ErrMerkleUpdateInvalid) {
		t.Fatalf("error class of %v", err)
	}
}

func TestMayApplyMerkleUpdateBothFormats(t *testing.T) {
	c := newCMUDictCase(t, 100, 10, 2026121107)
	other := BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()

	compact, err := c.rs.CreateCompactMerkleUpdate(c.to)
	if err != nil {
		t.Fatal(err)
	}
	classic, err := c.rs.CreateMerkleUpdate(c.to)
	if err != nil {
		t.Fatal(err)
	}

	for name, update := range map[string]*Cell{"compact": compact, "classic": classic} {
		if err = MayApplyMerkleUpdate(c.from, update); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err = MayApplyMerkleUpdate(other, update); err == nil {
			t.Fatalf("%s: accepted a foreign root", name)
		}
	}
	if err = MayApplyMerkleUpdate(other, compact); !errors.Is(err, ErrMerkleUpdateRootMismatch) {
		t.Fatalf("compact over a foreign root: %v", err)
	}

	// A compact header is validated, not only compared.
	broken := compact.copyWithOwnedData()
	broken.data[0] = 0x05
	if err = broken.calculateHashes(); err != nil {
		t.Fatal(err)
	}
	if err = MayApplyMerkleUpdate(c.from, broken); !errors.Is(err, ErrMerkleUpdateInvalid) {
		t.Fatalf("compact with a wrong tag: %v", err)
	}
}

// TestCompactMerkleUpdateLibraryNodeInOldCompact pins the one message that
// differed from the reference among the apply rejections.
func TestCompactMerkleUpdateLibraryNodeInOldCompact(t *testing.T) {
	from := BeginCell().MustStoreUInt(1, 8).EndCell()
	to := BeginCell().MustStoreUInt(2, 8).EndCell()
	update, err := createCompactMerkleUpdate(from, to, []byte{0}, 1, to)
	if err != nil {
		t.Fatal(err)
	}

	library := BeginCell().MustStoreUInt(uint64(LibraryCellType), 8).MustStoreSlice(make([]byte, 32), 256)
	libraryCell, err := finalizeCellFromBuilder(library, true)
	if err != nil {
		t.Fatal(err)
	}
	forged := update.copyWithOwnedData()
	forged.setRef(0, libraryCell)
	if err = forged.calculateHashes(); err != nil {
		t.Fatal(err)
	}

	_, err = ApplyCompactMerkleUpdate(context.Background(), from, forged)
	const want = "invalid merkle update: failed to load library cell (no vm_state_interface available)"
	if !errors.Is(err, ErrMerkleUpdateInvalid) || err.Error() != want {
		t.Fatalf("library node in old_compact: %v", err)
	}
}
