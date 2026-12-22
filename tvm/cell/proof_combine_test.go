package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

func TestCombineMerkleProofComplementaryBranches(t *testing.T) {
	left := BeginCell().MustStoreUInt(0x11, 8).
		MustStoreRef(BeginCell().MustStoreUInt(0xa1, 8).EndCell()).EndCell()
	right := BeginCell().MustStoreUInt(0x22, 8).
		MustStoreRef(BeginCell().MustStoreUInt(0xb2, 8).EndCell()).EndCell()
	root := BeginCell().MustStoreUInt(1, 1).MustStoreRef(left).MustStoreRef(right).EndCell()

	leftSkeleton := CreateProofSkeleton()
	leftSkeleton.ProofRef(0).SetRecursive()
	leftProof, err := root.CreateProof(leftSkeleton)
	if err != nil {
		t.Fatal(err)
	}
	rightSkeleton := CreateProofSkeleton()
	rightSkeleton.ProofRef(1).SetRecursive()
	rightProof, err := root.CreateProof(rightSkeleton)
	if err != nil {
		t.Fatal(err)
	}
	fullSkeleton := CreateProofSkeleton()
	fullSkeleton.SetRecursive()
	fullProof, err := root.CreateProof(fullSkeleton)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(leftProof.ToBOC(), rightProof.ToBOC()) {
		t.Fatal("complementary proof fixtures are identical")
	}
	leftBody, err := UnwrapProof(leftProof, root.Hash())
	if err != nil {
		t.Fatal(err)
	}
	rightBody, err := UnwrapProof(rightProof, root.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if leftBody.ref(1).GetType() != PrunedCellType || rightBody.ref(0).GetType() != PrunedCellType {
		t.Fatal("complementary proof fixtures do not hide opposite branches")
	}

	for _, tc := range []struct {
		name string
		fn   func(*Cell, *Cell) (*Cell, error)
	}{
		{name: "general", fn: CombineMerkleProof},
		{name: "fast", fn: CombineMerkleProofFast},
	} {
		t.Run(tc.name, func(t *testing.T) {
			combined, err := tc.fn(leftProof, rightProof)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(combined.ToBOC(), fullProof.ToBOC()) {
				t.Fatalf("combined proof differs from full proof\ngot:  %s\nwant: %s", combined.Dump(), fullProof.Dump())
			}
			body, err := UnwrapProof(combined, root.Hash())
			if err != nil {
				t.Fatal(err)
			}
			if body.ref(0).HashKey() != left.HashKey() || body.ref(1).HashKey() != right.HashKey() {
				t.Fatal("combined proof did not reveal both branches")
			}
		})
	}

	for _, fn := range []func(*Cell, *Cell) (*Cell, error){CombineMerkleProofRaw, CombineMerkleProofFastRaw} {
		combined, err := fn(leftBody, rightBody)
		if err != nil {
			t.Fatal(err)
		}
		wrapped, err := CreateMerkleProof(combined)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(wrapped.ToBOC(), fullProof.ToBOC()) {
			t.Fatal("raw combined proof differs from full proof")
		}
	}
}

func TestCombineMerkleProofPrunedSlotUsesLastProof(t *testing.T) {
	storedHash := bytes.Repeat([]byte{0x5a}, hashSize)
	left := prunedBranchWithStoredMeta(t, storedHash, 1)
	right := prunedBranchWithStoredMeta(t, storedHash, 2)
	if left.HashKey() == right.HashKey() {
		t.Fatal("pruned fixtures must have different top hashes")
	}

	generalRaw, err := CombineMerkleProofRaw(left, right)
	if err != nil {
		t.Fatal(err)
	}
	fastRaw, err := CombineMerkleProofFastRaw(left, right)
	if err != nil {
		t.Fatal(err)
	}
	if generalRaw != right || fastRaw != right {
		t.Fatalf("raw combine did not retain last pruned proof: general=%p fast=%p right=%p", generalRaw, fastRaw, right)
	}

	leftWrapped, err := CreateMerkleProof(left)
	if err != nil {
		t.Fatal(err)
	}
	rightWrapped, err := CreateMerkleProof(right)
	if err != nil {
		t.Fatal(err)
	}
	general, err := CombineMerkleProof(leftWrapped, rightWrapped)
	if err != nil {
		t.Fatal(err)
	}
	fast, err := CombineMerkleProofFast(leftWrapped, rightWrapped)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(general.ToBOC(), rightWrapped.ToBOC()) || !bytes.Equal(fast.ToBOC(), rightWrapped.ToBOC()) {
		t.Fatal("wrapped combine did not retain last pruned proof")
	}
}

func TestCombineMerkleProofFastLazyEqualityDoesNotLoad(t *testing.T) {
	source := BeginCell().MustStoreUInt(0x5a, 8).
		MustStoreRef(BeginCell().MustStoreUInt(0xa5, 8).EndCell()).EndCell()
	loader := &testLazyLoader{cells: map[Hash]*Cell{source.HashKey(0): source}}
	lazy := mustCreateLazyPrunedRef(t, lazyRefFromCell(source), loader.LoadCell)

	var combinedRaw *Cell
	var combineErr error
	if allocs := testing.AllocsPerRun(1000, func() {
		combinedRaw, combineErr = CombineMerkleProofFastRaw(lazy, lazy)
	}); allocs != 0 {
		t.Fatalf("fast raw lazy equality shortcut allocated: %v", allocs)
	}
	if combineErr != nil {
		t.Fatal(combineErr)
	}
	if combinedRaw != lazy {
		t.Fatal("fast raw combine materialized an equal lazy boundary")
	}
	if loader.calls != 0 {
		t.Fatalf("fast raw equality shortcut loaded %d cells, want 0", loader.calls)
	}

	wrapped, err := CreateMerkleProof(lazy)
	if err != nil {
		t.Fatal(err)
	}
	combined, err := CombineMerkleProofFast(wrapped, wrapped)
	if err != nil {
		t.Fatal(err)
	}
	body, err := UnwrapProof(combined, lazy.Hash())
	if err != nil {
		t.Fatal(err)
	}
	if body != lazy {
		t.Fatal("wrapped fast combine materialized an equal lazy boundary")
	}
	if loader.calls != 0 {
		t.Fatalf("wrapped fast equality shortcut loaded %d cells, want 0", loader.calls)
	}
}

func TestCombineMerkleProofRejectsLazyNonZeroLevelBeforeLoad(t *testing.T) {
	pruned := prunedBranchWithStoredMeta(t, bytes.Repeat([]byte{0x71}, hashSize), 3)
	loadCalls := 0
	lazy := mustCreateLazyPrunedRef(t, lazyRefFromCell(pruned), func(Hash) (*Cell, error) {
		loadCalls++
		return nil, errors.New("unexpected lazy load")
	})

	if _, err := CombineMerkleProof(lazy, lazy); err == nil || !strings.Contains(err.Error(), "level is not zero") {
		t.Fatalf("lazy non-zero-level proof error = %v, want level error", err)
	}
	if loadCalls != 0 {
		t.Fatalf("non-zero-level proof validation loaded %d cells, want 0", loadCalls)
	}
}

func TestCombineMerkleProofBoundaries(t *testing.T) {
	rootA := BeginCell().MustStoreUInt(1, 1).EndCell()
	rootB := BeginCell().MustStoreUInt(0, 1).EndCell()
	proofA, err := rootA.CreateProof(CreateProofSkeleton())
	if err != nil {
		t.Fatal(err)
	}
	proofB, err := rootB.CreateProof(CreateProofSkeleton())
	if err != nil {
		t.Fatal(err)
	}

	if got, err := CombineMerkleProof(nil, proofA); err != nil || got != proofA {
		t.Fatalf("nil-left combine = %p, %v, want original proof", got, err)
	}
	if got, err := CombineMerkleProof(proofA, nil); err != nil || got != proofA {
		t.Fatalf("nil-right combine = %p, %v, want original proof", got, err)
	}
	if _, err := CombineMerkleProof(proofA, proofB); err == nil {
		t.Fatal("different-root proofs combined successfully")
	}
	if _, err := CombineMerkleProofRaw(nil, rootA); err == nil {
		t.Fatal("nil raw proof combined successfully")
	}
}

func TestCombineMerkleProofSharedDiamond(t *testing.T) {
	left := BeginCell().MustStoreUInt(1, 32).EndCell()
	right := BeginCell().MustStoreUInt(2, 32).EndCell()
	prunedLeft, err := buildPrunedBranchFromCellAtDepth(left, 1, _DataCellMaxLevel, nil)
	if err != nil {
		t.Fatal(err)
	}
	prunedRight, err := buildPrunedBranchFromCellAtDepth(right, 1, _DataCellMaxLevel, nil)
	if err != nil {
		t.Fatal(err)
	}
	if prunedLeft.GetType() != PrunedCellType || prunedRight.GetType() != PrunedCellType {
		t.Fatal("shared-diamond fixture failed to create pruned branches")
	}

	firstBody := BeginCell().MustStoreRef(prunedLeft).MustStoreRef(right).EndCell()
	secondBody := BeginCell().MustStoreRef(left).MustStoreRef(prunedRight).EndCell()
	fullBody := BeginCell().MustStoreRef(left).MustStoreRef(right).EndCell()
	for range 100 {
		firstBody = BeginCell().MustStoreRef(firstBody).MustStoreRef(firstBody).EndCell()
		secondBody = BeginCell().MustStoreRef(secondBody).MustStoreRef(secondBody).EndCell()
		fullBody = BeginCell().MustStoreRef(fullBody).MustStoreRef(fullBody).EndCell()
	}

	first, err := CreateMerkleProof(firstBody)
	if err != nil {
		t.Fatal(err)
	}
	second, err := CreateMerkleProof(secondBody)
	if err != nil {
		t.Fatal(err)
	}
	full, err := CreateMerkleProof(fullBody)
	if err != nil {
		t.Fatal(err)
	}

	for _, fn := range []func(*Cell, *Cell) (*Cell, error){CombineMerkleProof, CombineMerkleProofFast} {
		combined, err := fn(first, second)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(combined.ToBOC(), full.ToBOC()) {
			t.Fatal("combined shared-DAG proof differs from full proof")
		}
		body, err := UnwrapProof(combined, fullBody.Hash())
		if err != nil {
			t.Fatal(err)
		}
		if body.ref(0) != body.ref(1) {
			t.Fatal("combined proof did not retain shared-DAG references")
		}
	}
}

var proofCombineBenchmarkSink *Cell

func BenchmarkCombineMerkleProofSharedDiamond(b *testing.B) {
	left := BeginCell().MustStoreUInt(1, 32).EndCell()
	right := BeginCell().MustStoreUInt(2, 32).EndCell()
	prunedLeft, err := buildPrunedBranchFromCellAtDepth(left, 1, _DataCellMaxLevel, nil)
	if err != nil {
		b.Fatal(err)
	}
	prunedRight, err := buildPrunedBranchFromCellAtDepth(right, 1, _DataCellMaxLevel, nil)
	if err != nil {
		b.Fatal(err)
	}
	if prunedLeft.GetType() != PrunedCellType || prunedRight.GetType() != PrunedCellType {
		b.Fatal("shared-diamond fixture failed to create pruned branches")
	}
	firstBody := BeginCell().MustStoreRef(prunedLeft).MustStoreRef(right).EndCell()
	secondBody := BeginCell().MustStoreRef(left).MustStoreRef(prunedRight).EndCell()
	for range 32 {
		firstBody = BeginCell().MustStoreRef(firstBody).MustStoreRef(firstBody).EndCell()
		secondBody = BeginCell().MustStoreRef(secondBody).MustStoreRef(secondBody).EndCell()
	}
	first, err := CreateMerkleProof(firstBody)
	if err != nil {
		b.Fatal(err)
	}
	second, err := CreateMerkleProof(secondBody)
	if err != nil {
		b.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		fn   func(*Cell, *Cell) (*Cell, error)
	}{
		{name: "general", fn: CombineMerkleProof},
		{name: "fast", fn: CombineMerkleProofFast},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				combined, err := tc.fn(first, second)
				if err != nil {
					b.Fatal(err)
				}
				proofCombineBenchmarkSink = combined
			}
		})
	}
}

func TestMerkleProofCombineTablesCollisionsAndGrowth(t *testing.T) {
	useIdentityTableSeed(t)

	const entries = 96

	var cells [entries]Cell
	var cellTable merkleProofCombineCellTable
	var stateTable merkleProofCombineStateTable
	for i := range entries {
		var hash Hash
		hash[4] = byte(i + 1)
		info := cellTable.getOrInsert(hash)
		info.cell = &cells[i]

		stateTable.markVisited(hash, i&3)
		stateTable.storeReady(hash, i&3, &cells[entries-1-i])
	}

	for i := range entries {
		var hash Hash
		hash[4] = byte(i + 1)
		info, ok := cellTable.lookup(hash)
		if !ok || info.cell != &cells[i] {
			t.Fatalf("cell table lost colliding entry %d", i)
		}
		if !stateTable.wasVisited(hash, i&3) {
			t.Fatalf("state table lost visited entry %d", i)
		}
		if ready := stateTable.readyCell(hash, i&3); ready != &cells[entries-1-i] {
			t.Fatalf("state table lost ready entry %d", i)
		}
		if stateTable.wasVisited(hash, (i+1)&3) {
			t.Fatalf("state table matched wrong depth for entry %d", i)
		}
	}
}

// getOrInsert finds a key and its free slot with one probe. The slot belongs
// to the bucket array that was probed: once an insert makes the table grow,
// out of the inline array or again on the heap, the position has to be taken
// from the new array, or the entry lands where no lookup looks for it.
func TestMerkleProofCombineGetOrInsertAcrossGrowth(t *testing.T) {
	// The identity seed reads the four leading bytes of the hash, so the
	// layouts below are exact.
	useIdentityTableSeed(t)

	const entries = 200

	for name, hashOf := range map[string]func(i int) Hash{
		// Every key probes from one home slot.
		"colliding": func(i int) Hash {
			var hash Hash
			hash[4] = byte(i + 1)

			return hash
		},
		// The keys are spread over the whole fingerprint, so the bit a doubled
		// table adds to the position differs from key to key.
		"spread": func(i int) Hash {
			var hash Hash
			binary.LittleEndian.PutUint32(hash[:4], uint32(i+1)*0x9e3779b1)
			hash[4] = byte(i + 1)

			return hash
		},
	} {
		t.Run(name, func(t *testing.T) {
			var cells [entries]Cell
			var cellTable merkleProofCombineCellTable
			var stateTable merkleProofCombineStateTable
			for i := range entries {
				hash := hashOf(i)

				info := cellTable.getOrInsert(hash)
				if info.cell != nil {
					t.Fatalf("cell table handed entry %d a used bucket", i)
				}
				info.cell = &cells[i]
				if again := cellTable.getOrInsert(hash); again != info {
					t.Fatalf("cell table inserted entry %d twice", i)
				}

				bucket := stateTable.getOrInsert(hash, i&3)
				if bucket.ready != nil || bucket.visited {
					t.Fatalf("state table handed entry %d a used bucket", i)
				}
				bucket.ready = &cells[i]
				if again := stateTable.getOrInsert(hash, i&3); again != bucket {
					t.Fatalf("state table inserted entry %d twice", i)
				}

				if cellTable.count != i+1 || stateTable.count != i+1 {
					t.Fatalf("tables count %d and %d entries after %d keys", cellTable.count, stateTable.count, i+1)
				}

				for j := 0; j <= i; j += 1 + i/16 {
					if got := cellTable.getOrInsert(hashOf(j)); got.cell != &cells[j] {
						t.Fatalf("cell table lost entry %d after %d inserts", j, i+1)
					}
					if got := stateTable.getOrInsert(hashOf(j), j&3); got.ready != &cells[j] {
						t.Fatalf("state table lost entry %d after %d inserts", j, i+1)
					}
				}
			}

			if cellTable.buckets == nil || stateTable.buckets == nil {
				t.Fatal("the tables never left their inline buckets")
			}
			if cellTable.count != entries || stateTable.count != entries {
				t.Fatalf("lookups of present keys inserted: %d and %d entries, want %d", cellTable.count, stateTable.count, entries)
			}

			used := 0
			for i := range cellTable.buckets {
				if cellTable.buckets[i].used {
					used++
				}
			}
			if used != entries {
				t.Fatalf("%d cell buckets are used by %d entries", used, entries)
			}

			used = 0
			for i := range stateTable.buckets {
				if stateTable.buckets[i].used {
					used++
				}
			}
			if used != entries {
				t.Fatalf("%d state buckets are used by %d entries", used, entries)
			}
		})
	}
}

// A peer picks the hashes stored in pruned branches. Keys that agree in the
// leading word must still spread over the table instead of forming one run.
func TestMerkleProofCombineTablesSpreadChosenHashes(t *testing.T) {
	const entries = 4096

	var cellTable merkleProofCombineCellTable
	var stateTable merkleProofCombineStateTable
	for i := range entries {
		var hash Hash
		binary.LittleEndian.PutUint32(hash[28:], uint32(i))
		cellTable.getOrInsert(hash)
		stateTable.getOrInsert(hash, 0)
	}

	longest := func(size int, used func(int) bool) (longest int) {
		run := 0
		for i := range size {
			if !used(i) {
				run = 0
				continue
			}
			run++
			longest = max(longest, run)
		}
		return longest
	}
	if run := longest(len(cellTable.buckets), func(i int) bool { return cellTable.buckets[i].used }); run > entries/4 {
		t.Fatalf("cell table keeps %d entries in one run", run)
	}
	if run := longest(len(stateTable.buckets), func(i int) bool { return stateTable.buckets[i].used }); run > entries/4 {
		t.Fatalf("state table keeps %d entries in one run", run)
	}
}
