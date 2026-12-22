package cell

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// cmuProvenance is one line of a corpus provenance file: a cell of the new
// state that the reference scenario took from the old state through its usage
// tree, the path it was taken by and whether it was loaded at that point.
type cmuProvenance struct {
	path   []int
	loaded bool
}

func (c cmuCase) provenance(tb testing.TB) (map[Hash]cmuProvenance, []Hash) {
	tb.Helper()

	raw, err := os.ReadFile(filepath.Join(c.dir, c.Provenance))
	if err != nil {
		tb.Fatal(err)
	}

	lines := map[Hash]cmuProvenance{}
	var order []Hash
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || strings.HasPrefix(line, "#") {
			continue
		}

		var entry cmuProvenance
		if fields[1] != "-" {
			for _, idx := range strings.Split(fields[1], ".") {
				entry.path = append(entry.path, cmuAtoi(tb, idx))
			}
		}
		entry.loaded = fields[2] == "1"
		hash := cmuHash(tb, fields[0])
		lines[hash] = entry
		order = append(order, hash)
	}
	return lines, order
}

// cmuReferenceBitmap is the reference left builder's walk written out plainly:
// every distinct hash of the old state once, in pre-order, 1 and descend when
// the hash is marked.
func cmuReferenceBitmap(from *Cell, marked map[Hash]struct{}) ([]byte, int) {
	var bitmap []byte
	size := 0
	seen := map[Hash]struct{}{}
	var walk func(c *Cell)
	walk = func(c *Cell) {
		hash := c.HashKey()
		if _, ok := seen[hash]; ok {
			return
		}
		seen[hash] = struct{}{}

		if size&7 == 0 {
			bitmap = append(bitmap, 0)
		}
		_, visit := marked[hash]
		if visit {
			bitmap[size>>3] |= 0x80 >> (size & 7)
		}
		size++
		if visit {
			for _, ref := range c.rawRefs() {
				walk(ref)
			}
		}
	}
	walk(from)
	return bitmap, size
}

func cmuBitmapString(bitmap []byte, size int) string {
	var b strings.Builder
	for i := 0; i < size; i++ {
		b.WriteByte('0' + bitmap[i>>3]>>(7-i&7)&1)
	}
	return b.String()
}

// TestCompactMerkleUpdateCorpusGenerateFromProvenance rebuilds every reference
// update from the two states and the dumped provenance and requires the
// reference bytes. The prune decision and the marked paths are the
// reference's, per reference, which a hash-keyed record cannot always express
// (see TestCompactMerkleUpdateCorpusGenerateFromReadSet); everything else —
// the right-side walk, the leaf rule, the references across Merkle depths, the
// bitmap container and the header — is the production code.
func TestCompactMerkleUpdateCorpusGenerateFromProvenance(t *testing.T) {
	for corpus, cases := range cmuCorpora(t) {
		for _, c := range cases {
			if c.Group != "cmu_positive" {
				continue
			}
			t.Run(corpus+"/"+c.Name, func(t *testing.T) {
				from := c.cell(t, c.From, false)
				to := c.cell(t, c.To, false)
				lines, _ := c.provenance(t)

				marked := map[Hash]struct{}{}
				arena := &proofCellArena{}
				state := merkleProofPruneBuildState{
					arena:               arena,
					pruneUnloadedLeaves: true,
					shouldPrune: func(cell *Cell, _ int, hash Hash) (*Cell, bool, error) {
						line, old := lines[hash]
						if !old {
							return nil, false, nil
						}
						if line.loaded && cell.refsCount() == 0 &&
							(cell.bitsSz <= compactMerkleUpdateLeafBits || cell.Level() > 0) {
							return nil, false, nil
						}

						// mark_path: every strict ancestor along the usage path.
						cur := from
						for _, idx := range line.path {
							marked[cur.HashKey()] = struct{}{}
							cur = cur.refs[idx]
						}
						return nil, true, nil
					},
				}
				body, _, err := state.build(to, 0)
				if err != nil {
					t.Fatal(err)
				}
				if body, err = compactMerkleUpdateRelink(body, nil, arena); err != nil {
					t.Fatal(err)
				}

				bitmap, size := cmuReferenceBitmap(from, marked)
				if c.Bitmap != "" && cmuBitmapString(bitmap, size) != c.Bitmap {
					t.Fatalf("bitmap:\n got %s\nwant %s", cmuBitmapString(bitmap, size), c.Bitmap)
				}
				update, err := createCompactMerkleUpdate(from, to, bitmap, size, body)
				if err != nil {
					t.Fatal(err)
				}
				if got := update.HashKey(); got != cmuHash(t, c.UpdateHash) {
					t.Fatalf("update hash %x, reference %s (bitmap bits %d, reference %d)", got[:], c.UpdateHash, size, c.BitmapBits)
				}
			})
		}
	}
}

// cmuReplay rebuilds a corpus scenario over a real ReadSet: the old cells the
// reference scenario reused are reached through the recording root along the
// same paths, and the new state is assembled around them.
func cmuReplay(tb testing.TB, c cmuCase) (*ReadSet, *Cell) {
	tb.Helper()

	from := c.cell(tb, c.From, c.LazyFrom)
	rs := NewReadSet(from)
	lines, order := c.provenance(tb)

	old := map[Hash]*Cell{}
	for _, hash := range order {
		line := lines[hash]
		cur := rs.Root()
		for _, idx := range line.path {
			slice, err := cur.BeginParse()
			if err != nil {
				tb.Fatal(err)
			}
			if cur, err = slice.PeekRefCellAt(idx); err != nil {
				tb.Fatal(err)
			}
		}
		if line.loaded && c.LazyFrom {
			if _, err := cur.BeginParse(); err != nil {
				tb.Fatal(err)
			}
		}
		old[hash] = cur
	}

	built := map[*Cell]*Cell{}
	var build func(cell *Cell) *Cell
	build = func(cell *Cell) *Cell {
		if reused, ok := old[cell.HashKey()]; ok {
			return reused
		}
		if done, ok := built[cell]; ok {
			return done
		}

		refs := make([]*Cell, cell.refsCount())
		for i := range refs {
			refs[i] = build(cell.refs[i])
		}
		rebuilt, err := cell.RebuildWithRefs(refs)
		if err != nil {
			tb.Fatal(err)
		}
		built[cell] = rebuilt
		return rebuilt
	}
	return rs, build(c.cell(tb, c.To, false))
}

// TestCompactMerkleUpdateCorpusGenerateFromReadSet drives the production
// generator with the corpus scenarios replayed over a ReadSet. Every update
// must apply back to the new state over a resident, a lazy and a proof-backed
// old state carrying only the cells the build reported; where the record can
// express the reference's provenance the bytes must be the reference's.
func TestCompactMerkleUpdateCorpusGenerateFromReadSet(t *testing.T) {
	for corpus, cases := range cmuCorpora(t) {
		equal, total := 0, 0
		var differ, estimateDiffer []string
		for _, c := range cases {
			if c.Group != "cmu_positive" {
				continue
			}

			rs, to := cmuReplay(t, c)
			build, err := rs.CreateCompactMerkleUpdateApplied(to, 0)
			if err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			cmuCheckBuild(t, c.Name, rs.Source(), to, build)

			// The estimate is taken the way a collator takes it: from the
			// record, before the update exists.
			stat := NewCompactMerkleUpdateRightStat(rs)
			if err = stat.AddRoot(to); err != nil {
				t.Fatalf("%s: estimate: %v", c.Name, err)
			}
			if measure := cmuRightMeasure(t, build.Update); stat.EstimateSize() < measure {
				t.Fatalf("%s: estimate %d is below the right side it estimates, %d", c.Name, stat.EstimateSize(), measure)
			}
			if stat.EstimateSize() != c.EstimateRight {
				estimateDiffer = append(estimateDiffer, c.Name)
			}

			total++
			if build.Update.HashKey() == cmuHash(t, c.UpdateHash) {
				equal++
			} else {
				differ = append(differ, c.Name)
			}
		}
		t.Logf("%s: %d of %d updates are byte-identical to the reference; different: %v", corpus, equal, total, differ)
		t.Logf("%s: %d of %d estimates equal the reference estimator; different: %v",
			corpus, total-len(estimateDiffer), total, estimateDiffer)
		if corpus == "committed" {
			if got := strings.Join(estimateDiffer, " "); got != cmuEstimateDivergent {
				t.Fatalf("set of estimates that differ from the reference changed:\n got %s\nwant %s", got, cmuEstimateDivergent)
			}
			if got := strings.Join(differ, " "); got != cmuReadSetDivergent {
				t.Fatalf("set of updates that differ from the reference changed:\n got %s\nwant %s", got, cmuReadSetDivergent)
			}
		}
	}
}

// cmuCheckBuild checks a generated update against everything it promises.
func cmuCheckBuild(tb testing.TB, name string, from, to *Cell, build CompactMerkleUpdateBuild) {
	tb.Helper()

	want := to.HashKey()
	if build.Applied == nil || build.Applied.HashKey() != want {
		tb.Fatalf("%s: applied root differs from the destination", name)
	}

	// Round trip through bytes: apply must not lean on cell identity.
	parsed, err := FromBOCMultiRootWithOptions(build.Update.ToBOC(), BOCParseOptions{})
	if err != nil {
		tb.Fatalf("%s: reparse update: %v", name, err)
	}
	update := parsed[0]
	if update.HashKey() != build.Update.HashKey() {
		tb.Fatalf("%s: update hash changed through serialization", name)
	}

	header, err := UnpackMerkleUpdateHeader(update)
	if err != nil {
		tb.Fatalf("%s: header: %v", name, err)
	}
	if !header.Compact || header.NewHash != want || header.OldHash != from.HashKey() {
		tb.Fatalf("%s: header %+v", name, header)
	}

	plain := from.WithoutTrace()
	for mode, apply := range map[string]func(from, update *Cell) (*Cell, error){
		"verified": cmuNoCancel(ApplyCompactMerkleUpdate), "hinted": cmuNoCancel(ApplyCompactMerkleUpdateHinted),
	} {
		root, err := apply(plain, update)
		if err != nil {
			tb.Fatalf("%s: %s apply: %v", name, mode, err)
		}
		if root.HashKey() != want {
			tb.Fatalf("%s: %s apply produced %x, want %x", name, mode, root.Hash(), want[:])
		}
	}

	// The bitmap's ones are exactly the reported cells, and a proof of the old
	// state holding only those is enough to apply against.
	visited := make(map[Hash]struct{}, len(build.OldVisited))
	for _, hash := range build.OldVisited {
		visited[hash] = struct{}{}
	}
	if len(visited) != len(build.OldVisited) {
		tb.Fatalf("%s: OldVisited repeats a hash", name)
	}
	resident, err := plain.PrewarmRecursive(0)
	if err != nil {
		tb.Fatalf("%s: prewarm: %v", name, err)
	}
	proof, err := resident.CreateHashUsageProof(func(hash Hash) bool {
		_, ok := visited[hash]
		return ok
	})
	if err != nil {
		tb.Fatalf("%s: old state proof: %v", name, err)
	}
	virtual, err := UnwrapProofVirtualized(proof, plain.Hash())
	if err != nil {
		tb.Fatalf("%s: unwrap old state proof: %v", name, err)
	}
	root, err := ApplyCompactMerkleUpdate(context.Background(), virtual, update)
	if err != nil {
		tb.Fatalf("%s: proof-backed apply: %v", name, err)
	}
	if root.HashKey() != want {
		tb.Fatalf("%s: proof-backed apply produced %x", name, root.Hash())
	}

	bitmap, size := cmuReferenceBitmap(resident, visited)
	ones := 0
	for i := 0; i < size; i++ {
		ones += int(bitmap[i>>3] >> (7 - i&7) & 1)
	}
	if size != build.OldBits || ones != len(build.OldVisited) {
		tb.Fatalf("%s: bitmap has %d bits and %d ones, build reported %d and %d",
			name, size, ones, build.OldBits, len(build.OldVisited))
	}
}

// cmuReadSetDivergent names the committed corpus cases whose update differs
// from the reference when generated from a ReadSet. Each of them is a valid
// update for the same transition, and each falls in one of two classes the
// reference decides by reference provenance and a hash-keyed record cannot:
//
//   - the new state holds a freshly built cell equal to a cell of the old
//     state (same_hash_rebuilt, dict_06: a value copied between dictionaries,
//     and rebuilt cells among the random and Merkle-depth cases). The
//     reference ships its body because that reference never came from the old
//     state; here the source graph holds the hash, so it is pruned and the
//     update is smaller;
//   - the reused subtree sits at several places of the old state
//     (dup_subtrees, pruned_copies, old_merkle_depths, rand_035). The
//     reference opens the path each reference was taken by, here one path per
//     subtree is opened, so the bitmap differs.
const cmuReadSetDivergent = "rand_035 dict_06_k64_n200_ops30_lazy hand_same_hash_rebuilt hand_dup_subtrees " +
	"hand_old_merkle_depths hand_pruned_copies hand_same_hash_rebuilt_lazy hand_dup_subtrees_lazy " +
	"hand_old_merkle_depths_lazy hand_pruned_copies_lazy"

// cmuEstimateDivergent names the committed corpus cases whose right-side
// estimate differs from the reference estimator's. All of them hold a freshly
// built cell equal to a cell of the old state: the reference charges its body
// because that reference is not from its usage tree, while the record holds
// the hash, the generator here prunes it, and the estimate charges a pruned
// branch accordingly.
const cmuEstimateDivergent = "rand_027 rand_033 rand_noprune_000 dict_06_k64_n200_ops30_lazy hand_same_hash_rebuilt " +
	"hand_new_merkle_depths_noprune hand_same_hash_rebuilt_lazy hand_new_merkle_depths_noprune_lazy"

// cmuRightMeasure is the reference measure of a right side: over its distinct
// cells, two descriptor bytes, the data bytes and three bytes per reference.
func cmuRightMeasure(tb testing.TB, update *Cell) uint64 {
	tb.Helper()

	body, err := MerkleUpdateNewRoot(update)
	if err != nil {
		tb.Fatal(err)
	}

	var total uint64
	seen := map[Hash]struct{}{}
	var walk func(c *Cell)
	walk = func(c *Cell) {
		if _, ok := seen[c.HashKey()]; ok {
			return
		}
		seen[c.HashKey()] = struct{}{}

		total += uint64(2 + (c.bitsSz+7)/8 + 3*uint16(c.refsCount()))
		for _, ref := range c.rawRefs() {
			walk(ref)
		}
	}
	walk(body)
	return total
}
