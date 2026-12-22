package ton

import (
	"os"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// stateUpdateProofFixture builds the two roots CheckBlockShardStateProof takes
// out of a real shard block: a block proof that keeps the header and the given
// cells of the state update, and a proof of the new state.
func stateUpdateProofFixture(t *testing.T, compact, keepRight bool) ([]*cell.Cell, []byte) {
	t.Helper()

	data, err := os.ReadFile("../tlb/testdata/block_0_8000000000000000_71398501.boc")
	if err != nil {
		t.Fatal(err)
	}
	block, err := cell.FromBOC(data)
	if err != nil {
		t.Fatal(err)
	}

	refs := make([]*cell.Cell, block.RefsNum())
	for i := range refs {
		refs[i] = block.MustPeekRef(i)
	}
	update := refs[2]
	header, err := cell.UnpackMerkleUpdateHeader(update)
	if err != nil {
		t.Fatal(err)
	}
	if header.Compact {
		t.Fatal("fixture block is expected to carry a classic update")
	}

	newState, err := cell.MerkleUpdateNewRoot(update)
	if err != nil {
		t.Fatal(err)
	}
	stateProof, err := cell.CreateMerkleProof(newState)
	if err != nil {
		t.Fatal(err)
	}

	keep := map[cell.Hash]struct{}{}
	var keepTree func(c *cell.Cell)
	keepTree = func(c *cell.Cell) {
		keep[c.HashKey()] = struct{}{}
		for i := 0; i < int(c.RefsNum()); i++ {
			keepTree(c.MustPeekRef(i))
		}
	}
	keepTree(refs[0])

	if compact {
		// Only the header and the right MerkleProof child matter to a header
		// reader; the bitmap is whatever cell sits in the first reference.
		update = cell.BeginCell().
			MustStoreUInt(4, 8).
			MustStoreSlice(header.OldHash[:], 256).
			MustStoreSlice(header.NewHash[:], 256).
			MustStoreUInt(uint64(header.OldDepth), 16).
			MustStoreUInt(uint64(header.NewDepth), 16).
			MustStoreRef(cell.BeginCell().MustStoreUInt(0, 41).EndCell()).
			MustStoreRef(stateProof).
			EndCell()
		refs[2] = update
		if block, err = block.RebuildWithRefs(refs); err != nil {
			t.Fatal(err)
		}
		if keepRight {
			keep[stateProof.HashKey()] = struct{}{}
		}
	}
	keep[update.HashKey()] = struct{}{}

	blockProof, err := block.CreateHashUsageProof(func(hash cell.Hash) bool {
		_, ok := keep[hash]
		return ok
	})
	if err != nil {
		t.Fatal(err)
	}

	return []*cell.Cell{blockProof, stateProof}, block.Hash()
}

func TestCheckBlockShardStateProofStateUpdateFormats(t *testing.T) {
	classic, classicHash := stateUpdateProofFixture(t, false, false)
	want, err := CheckBlockShardStateProof(classic, classicHash)
	if err != nil {
		t.Fatalf("classic state update: %v", err)
	}

	compact, compactHash := stateUpdateProofFixture(t, true, true)
	got, err := CheckBlockShardStateProof(compact, compactHash)
	if err != nil {
		t.Fatalf("compact state update: %v", err)
	}
	if got.Seqno != want.Seqno || got.GenLT != want.GenLT || got.GenUTime != want.GenUTime {
		t.Fatalf("compact state update proves another state: %+v against %+v", got, want)
	}

	// The compact header is checked against its right child, so a block proof
	// that prunes the child does not prove the state hash.
	pruned, prunedHash := stateUpdateProofFixture(t, true, false)
	if _, err = CheckBlockShardStateProof(pruned, prunedHash); err == nil ||
		!strings.Contains(err.Error(), "right child is not MerkleProof") {
		t.Fatalf("compact state update with a pruned right child: %v", err)
	}

	// A state proof of another state is still refused.
	other, err := cell.CreateMerkleProof(cell.BeginCell().MustStoreUInt(1, 8).EndCell())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = CheckBlockShardStateProof([]*cell.Cell{compact[0], other}, compactHash); err == nil {
		t.Fatal("a proof of another state was accepted")
	}
}
