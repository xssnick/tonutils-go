package cell

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// cmuRecordedTransition assembles to over the recorded old state the way a
// collation does: a subtree the old state holds at the same position, or
// anywhere the walk has already looked, is taken from it; everything else is
// rebuilt around what was read.
func cmuRecordedTransition(tb testing.TB, root, to *Cell) *Cell {
	tb.Helper()

	held := map[Hash]*Cell{root.HashKey(): root}
	built := map[Hash]*Cell{}
	var walk func(from, to *Cell) *Cell
	walk = func(from, to *Cell) *Cell {
		hash := to.HashKey()
		if reused, ok := held[hash]; ok {
			return reused
		}
		if done, ok := built[hash]; ok {
			return done
		}

		var children []*Cell
		if from != nil && from.RefsNum() > 0 {
			slice, err := from.BeginParse()
			if err != nil {
				tb.Fatal(err)
			}
			children = make([]*Cell, slice.RefsNum())
			for i := range children {
				if children[i], err = slice.PeekRefCellAt(i); err != nil {
					tb.Fatal(err)
				}
				held[children[i].HashKey()] = children[i]
			}
		}

		refs := make([]*Cell, to.refsCount())
		for i := range refs {
			var aligned *Cell
			if i < len(children) {
				aligned = children[i]
			}
			refs[i] = walk(aligned, to.refs[i])
		}
		rebuilt, err := to.RebuildWithRefs(refs)
		if err != nil {
			tb.Fatal(err)
		}
		built[hash] = rebuilt
		return rebuilt
	}
	return walk(root, to)
}

func cmuSpecs() []preparedSpec {
	var specs []preparedSpec
	for shape := preparedShape(0); shape < preparedShapeCount; shape++ {
		for _, size := range []int{1, 3, 6, 40, 200} {
			for _, changes := range []int{0, -1, -2, 1, 5} {
				specs = append(specs, preparedSpec{
					shape: shape, size: size, changes: changes, mutation: -1,
					seed: int64(shape)*1000 + int64(size)*10 + int64(changes),
				})
			}
		}
	}
	return specs
}

// TestCompactMerkleUpdateRoundTrip generates updates for transitions of every
// tree shape the classic differential corpus has — binary, wide, chains,
// shared subtrees, dictionaries, nested Merkle proofs, one cell at several
// Merkle depths — and applies them over every form of the old state.
func TestCompactMerkleUpdateRoundTrip(t *testing.T) {
	for _, spec := range cmuSpecs() {
		t.Run(fmt.Sprintf("%s/size=%d/changes=%d", spec.shape, spec.size, spec.changes), func(t *testing.T) {
			from, target := preparedTree(t, spec)
			if from.Level() != 0 || target.Level() != 0 {
				t.Skip("shape has no level-zero roots")
			}

			rs := NewReadSet(from)
			to := cmuRecordedTransition(t, rs.Root(), target)
			if to.HashKey() != target.HashKey() {
				t.Fatal("recorded transition built a different state")
			}

			recorded := rs.Size()
			build, err := rs.CreateCompactMerkleUpdateApplied(to, 0)
			if err != nil {
				t.Fatal(err)
			}
			if rs.Size() != recorded {
				t.Fatalf("building the update widened the record from %d to %d cells", recorded, rs.Size())
			}
			cmuCheckBuild(t, "build", from, to, build)

			plain, err := rs.CreateCompactMerkleUpdate(to)
			if err != nil {
				t.Fatal(err)
			}
			if plain.HashKey() != build.Update.HashKey() {
				t.Fatal("update depends on whether the applied root was requested")
			}

			// The classic update of the same record still builds and applies to
			// the same state.
			classic, err := rs.CreateMerkleUpdate(to)
			if err != nil {
				t.Fatal(err)
			}
			if !cmuHoldsPrunedData(from) {
				root, err := ApplyAnyMerkleUpdate(context.Background(), from, classic)
				if err != nil {
					t.Fatalf("classic apply: %v", err)
				}
				if root.HashKey() != to.HashKey() {
					t.Fatal("classic and compact updates disagree on the new state")
				}
			}

			cmuCheckLazyApply(t, from, to, build)
		})
	}
}

// cmuCheckLazyApply applies over a store-shaped old state and requires the
// loads to be exactly the 1 bits: once each, nothing else.
func cmuCheckLazyApply(t *testing.T, from, to *Cell, build CompactMerkleUpdateBuild) {
	t.Helper()

	for mode, apply := range map[string]func(from, update *Cell) (*Cell, error){
		"verified": cmuNoCancel(ApplyCompactMerkleUpdate), "hinted": cmuNoCancel(ApplyCompactMerkleUpdateHinted),
	} {
		loader := newPreparedLoader(from)
		root, err := apply(loader.lazyRoot(from), build.Update)
		if err != nil {
			t.Fatalf("%s lazy apply: %v", mode, err)
		}
		if root.HashKey() != to.HashKey() {
			t.Fatalf("%s lazy apply produced another state", mode)
		}

		// The root is handed over resident, so its own 1 bit costs no load.
		want := map[Hash]int{}
		for _, hash := range build.OldVisited {
			if hash != from.HashKey() {
				want[hash] = 1
			}
		}
		got := loader.snapshot()
		if len(got) != len(want) {
			t.Fatalf("%s lazy apply loaded %d cells, the bitmap opens %d", mode, len(got), len(want))
		}
		for hash, calls := range got {
			if want[hash] != calls {
				t.Fatalf("%s lazy apply loaded %x %d times, bitmap opens it %d times", mode, hash[:], calls, want[hash])
			}
		}
	}
}

func cmuDictValue(rnd *rand.Rand) *Cell {
	b := BeginCell()
	for bits := 1 + rnd.Intn(700); bits > 0; bits -= 64 {
		b.MustStoreUInt(rnd.Uint64()>>uint(64-min(bits, 64)), uint(min(bits, 64)))
	}
	if rnd.Intn(4) == 0 {
		b.MustStoreRef(BeginCell().MustStoreUInt(rnd.Uint64(), 64).EndCell())
	}
	return b.EndCell()
}

type cmuDictCase struct {
	from *Cell
	rs   *ReadSet
	to   *Cell
}

// newCMUDictCase is a dictionary-shaped state transition comparable to the
// reference corpus' dict cases: entries 256-bit keys with values of 1..700
// bits, then ops random sets (half of them of existing keys), deletes and
// lookups performed through the recording root.
func newCMUDictCase(tb testing.TB, entries, ops int, seed int64) cmuDictCase {
	tb.Helper()

	rnd := rand.New(rand.NewSource(seed))
	key := func() *Cell {
		return BeginCell().MustStoreUInt(rnd.Uint64(), 64).MustStoreUInt(rnd.Uint64(), 64).
			MustStoreUInt(rnd.Uint64(), 64).MustStoreUInt(rnd.Uint64(), 64).EndCell()
	}

	dict := NewDict(256)
	keys := make([]*Cell, entries)
	for i := range keys {
		keys[i] = key()
		if err := dict.Set(keys[i], cmuDictValue(rnd)); err != nil {
			tb.Fatal(err)
		}
	}
	from := BeginCell().MustStoreUInt(0x53544154, 32).MustStoreRef(dict.AsCell()).EndCell()

	rs := NewReadSet(from)
	root, err := rs.Root().BeginParse()
	if err != nil {
		tb.Fatal(err)
	}
	dictRoot, err := root.PeekRefCellAt(0)
	if err != nil {
		tb.Fatal(err)
	}
	next := dictRoot.AsDict(256)
	for i := 0; i < ops; i++ {
		switch op := rnd.Intn(10); {
		case op < 4:
			err = next.Set(keys[rnd.Intn(len(keys))], cmuDictValue(rnd))
		case op < 7:
			err = next.Set(key(), cmuDictValue(rnd))
		case op < 9:
			err = next.Delete(keys[rnd.Intn(len(keys))])
			if errors.Is(err, ErrNoSuchKeyInDict) {
				err = nil
			}
		default:
			_, err = next.LoadValue(keys[rnd.Intn(len(keys))])
			if errors.Is(err, ErrNoSuchKeyInDict) {
				err = nil
			}
		}
		if err != nil {
			tb.Fatal(err)
		}
	}
	to := BeginCell().MustStoreUInt(0x53544154, 32).MustStoreRef(next.AsCell()).EndCell()

	return cmuDictCase{from: from, rs: rs, to: to}
}

// TestCompactMerkleUpdateDictionary covers a bitmap of several chunks and the
// branch-parallel destination walk, which must not change a byte.
func TestCompactMerkleUpdateDictionary(t *testing.T) {
	c := newCMUDictCase(t, 6000, 600, 2026121101)

	build, err := c.rs.CreateCompactMerkleUpdateApplied(c.to, 0)
	if err != nil {
		t.Fatal(err)
	}
	if build.OldBits <= 2*compactMerkleUpdateChunkBits {
		t.Fatalf("bitmap of %d bits does not span three chunks", build.OldBits)
	}
	cmuCheckBuild(t, "sequential", c.from, c.to, build)
	cmuCheckLazyApply(t, c.from, c.to, build)

	for _, workers := range []int{2, 4, 8} {
		parallel, err := c.rs.CreateCompactMerkleUpdateApplied(c.to, build.MemoCells, workers)
		if err != nil {
			t.Fatal(err)
		}
		if parallel.Update.HashKey() != build.Update.HashKey() {
			t.Fatalf("update built by %d workers differs from the sequential one", workers)
		}
		if parallel.Applied.HashKey() != c.to.HashKey() {
			t.Fatalf("applied root built by %d workers differs", workers)
		}
	}

	stat := NewCompactMerkleUpdateRightStat(c.rs)
	if err = stat.AddRoot(c.to); err != nil {
		t.Fatal(err)
	}
	measure := cmuRightMeasure(t, build.Update)
	if stat.EstimateSize() < measure {
		t.Fatalf("estimate %d below the right side %d", stat.EstimateSize(), measure)
	}
	before := stat.EstimateSize()
	if err = stat.AddRoot(c.to); err != nil {
		t.Fatal(err)
	}
	if stat.EstimateSize() != before {
		t.Fatalf("adding the same root again moved the estimate from %d to %d", before, stat.EstimateSize())
	}
	t.Logf("bitmap %d bits, %d ones; right side measures %d bytes, estimated %d", build.OldBits, len(build.OldVisited), measure, before)
}

func TestCompactMerkleUpdateErrorClasses(t *testing.T) {
	c := newCMUDictCase(t, 300, 40, 2026121102)
	build, err := c.rs.CreateCompactMerkleUpdateApplied(c.to, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(build.OldVisited) < 3 {
		t.Fatal("case opens too few old cells")
	}
	update := build.Update
	victim := build.OldVisited[len(build.OldVisited)-1]

	classes := []error{ErrMerkleUpdateInvalid, ErrMerkleUpdateRootMismatch, ErrMerkleUpdateSourcePruned, ErrMerkleUpdateSourceLoad}
	only := func(name string, err, class error) {
		t.Helper()
		for _, other := range classes {
			if errors.Is(err, other) != (other == class) {
				t.Fatalf("%s: error %v: Is(%v) = %v", name, err, other, errors.Is(err, other))
			}
		}
	}

	t.Run("root mismatch", func(t *testing.T) {
		_, err := ApplyCompactMerkleUpdate(context.Background(), c.to, update)
		only("another root", err, ErrMerkleUpdateRootMismatch)
		_, err = ApplyAnyMerkleUpdate(context.Background(), c.to, update)
		only("another root, any", err, ErrMerkleUpdateRootMismatch)

		header, err := UnpackMerkleUpdateHeader(update)
		if err != nil {
			t.Fatal(err)
		}
		only("check old", header.CheckOldRoot(c.to), ErrMerkleUpdateRootMismatch)
		only("check new", header.CheckNewRoot(c.from), ErrMerkleUpdateRootMismatch)
		header.OldDepth++
		only("old depth", header.CheckOldRoot(c.from), ErrMerkleUpdateRootMismatch)

		classic, err := c.rs.CreateMerkleUpdate(c.to)
		if err != nil {
			t.Fatal(err)
		}
		_, err = ApplyAnyMerkleUpdate(context.Background(), c.to, classic)
		only("classic, another root", err, ErrMerkleUpdateRootMismatch)
	})

	t.Run("local load failure", func(t *testing.T) {
		loader := newPreparedLoader(c.from)
		loader.missing[victim] = true
		_, err := ApplyCompactMerkleUpdate(context.Background(), loader.lazyRoot(c.from), update)
		only("missing cell", err, ErrMerkleUpdateSourceLoad)
		if !errors.Is(err, ErrLazyRefNotFound) {
			t.Fatalf("loader error is not carried: %v", err)
		}
	})

	t.Run("incomplete previous state proof", func(t *testing.T) {
		visited := map[Hash]struct{}{}
		for _, hash := range build.OldVisited {
			visited[hash] = struct{}{}
		}
		delete(visited, victim)
		proof, err := c.from.CreateHashUsageProof(func(hash Hash) bool {
			_, ok := visited[hash]
			return ok
		})
		if err != nil {
			t.Fatal(err)
		}
		virtual, err := UnwrapProofVirtualized(proof, c.from.Hash())
		if err != nil {
			t.Fatal(err)
		}
		_, err = ApplyCompactMerkleUpdate(context.Background(), virtual, update)
		only("pruned 1 bit", err, ErrMerkleUpdateSourcePruned)
	})

	t.Run("invalid", func(t *testing.T) {
		body, err := MerkleUpdateNewRoot(update)
		if err != nil {
			t.Fatal(err)
		}
		bitmap, size := cmuReferenceBitmap(c.from, cmuHashSet(build.OldVisited))

		forge := func(bitmap []byte, size int) *Cell {
			forged, err := createCompactMerkleUpdate(c.from, c.to, bitmap, size, body)
			if err != nil {
				t.Fatal(err)
			}
			return forged
		}
		expect := func(name string, forged *Cell, reason string) {
			t.Helper()
			for _, apply := range []func(from, update *Cell) (*Cell, error){cmuNoCancel(ApplyCompactMerkleUpdate), cmuNoCancel(ApplyCompactMerkleUpdateHinted)} {
				_, err := apply(c.from, forged)
				only(name, err, ErrMerkleUpdateInvalid)
				if !strings.Contains(err.Error(), reason) {
					t.Fatalf("%s: %v, want %q", name, err, reason)
				}
			}
		}

		expect("surplus bit", forge(append(append([]byte(nil), bitmap...), 0), size+1), "extra bits in old_compact")
		expect("missing bit", forge(bitmap, size-1), "not enough bits in old_compact")

		closed := append([]byte(nil), bitmap...)
		closed[0] &^= 0x80
		expect("root not opened", forge(closed, 1), "unknown prunned branch")

		// A bitmap that opens every cell is accepted: the format has no
		// canonical-bitmap rule and none may be added here.
		all := map[Hash]struct{}{}
		var collect func(cell *Cell)
		collect = func(cell *Cell) {
			if _, ok := all[cell.HashKey()]; ok {
				return
			}
			all[cell.HashKey()] = struct{}{}
			for _, ref := range cell.rawRefs() {
				collect(ref)
			}
		}
		collect(c.from)
		padded, paddedSize := cmuReferenceBitmap(c.from, all)
		root, err := ApplyCompactMerkleUpdate(context.Background(), c.from, forge(padded, paddedSize))
		if err != nil || root.HashKey() != c.to.HashKey() {
			t.Fatalf("padded bitmap: %v", err)
		}
	})

	t.Run("bitmap cap", func(t *testing.T) {
		if _, err := packCompactOldBitmap(nil, CompactMerkleUpdateMaxOldBits+1); !errors.Is(err, ErrCompactMerkleUpdateTooBig) {
			t.Fatalf("generator over the cap: %v", err)
		}

		body, err := MerkleUpdateNewRoot(update)
		if err != nil {
			t.Fatal(err)
		}
		// The cap is checked while the container is unpacked, which is before
		// the old state is touched; at the cap the walk runs and finds the
		// surplus. Built directly: the generator refuses the first of these.
		zeros := make([]byte, CompactMerkleUpdateMaxOldBits/8+1)
		chunks := func(bits int) *Cell {
			dict := NewDict(32)
			for i := 0; i*compactMerkleUpdateChunkBits < bits; i++ {
				value := BeginCell().MustStoreUInt(uint64(i), 32)
				if err := value.storeBitRange(zeros, 0, uint(min(compactMerkleUpdateChunkBits, bits-i*compactMerkleUpdateChunkBits))); err != nil {
					t.Fatal(err)
				}
				if err := dict.Set(BeginCell().MustStoreUInt(uint64(i), 32).EndCell(), value.EndCell()); err != nil {
					t.Fatal(err)
				}
			}
			proof, err := CreateMerkleProof(body)
			if err != nil {
				t.Fatal(err)
			}
			header, err := update.BeginParse()
			if err != nil {
				t.Fatal(err)
			}
			return BeginCell().MustStoreSlice(header.MustLoadSlice(compactMerkleUpdateBits), compactMerkleUpdateBits).
				MustStoreRef(dict.AsCell()).MustStoreRef(proof).EndCell()
		}

		loader := newPreparedLoader(c.from)
		_, err = ApplyCompactMerkleUpdate(context.Background(), loader.lazyRoot(c.from), chunks(CompactMerkleUpdateMaxOldBits+1))
		only("over the cap", err, ErrMerkleUpdateInvalid)
		if !strings.Contains(err.Error(), "invalid old_compact format: too big old compact") || loader.loadCount() != 0 {
			t.Fatalf("over the cap: %v after %d loads", err, loader.loadCount())
		}
		_, err = ApplyCompactMerkleUpdate(context.Background(), c.from, chunks(CompactMerkleUpdateMaxOldBits))
		only("at the cap", err, ErrMerkleUpdateInvalid)
		if !strings.Contains(err.Error(), "extra bits in old_compact") {
			t.Fatalf("at the cap: %v", err)
		}
	})
}

func cmuHashSet(hashes []Hash) map[Hash]struct{} {
	set := make(map[Hash]struct{}, len(hashes))
	for _, hash := range hashes {
		set[hash] = struct{}{}
	}
	return set
}

// TestCompactMerkleUpdateHintedPrecondition shows what the precondition of
// the hinted apply is for: a right-side cell whose cached hash does not match
// its content is caught by the default apply and carried through by the
// hinted one.
func TestCompactMerkleUpdateHintedPrecondition(t *testing.T) {
	c := newCMUDictCase(t, 200, 30, 2026121103)
	update, err := c.rs.CreateCompactMerkleUpdate(c.to)
	if err != nil {
		t.Fatal(err)
	}

	// Copy the update cell by cell keeping every cached hash, then change the
	// content of one new leaf under them: the shape TrustedHashes parsing of
	// forged bytes produces.
	forgedLeaf := false
	copies := map[*Cell]*Cell{}
	var clone func(cell *Cell) *Cell
	clone = func(cell *Cell) *Cell {
		if done, ok := copies[cell]; ok {
			return done
		}
		cp := cell.copyWithOwnedData()
		for i, ref := range cell.rawRefs() {
			cp.setRef(i, clone(ref))
		}
		if !forgedLeaf && !cp.IsSpecial() && cp.refsCount() == 0 && cp.bitsSz >= 64 && cp.Level() == 0 && cell != update.refs[0] {
			cp.data[3] ^= 0x10
			forgedLeaf = true
		}
		copies[cell] = cp
		return cp
	}
	right := clone(update.refs[1])
	if !forgedLeaf {
		t.Fatal("no new leaf to forge")
	}
	forged := update.copyWithOwnedData()
	forged.setRef(1, right)

	if _, err = ApplyCompactMerkleUpdate(context.Background(), c.from, forged); !errors.Is(err, ErrMerkleUpdateInvalid) {
		t.Fatalf("default apply over a forged hash: %v", err)
	}
	root, err := ApplyCompactMerkleUpdateHinted(context.Background(), c.from, forged)
	if err != nil {
		t.Fatalf("hinted apply: %v", err)
	}
	if cmuSameTree(root, c.to) == nil {
		t.Fatal("forged content did not reach the hinted result")
	}
}

// TestCompactMerkleUpdateAppliedOwnership requires what the classic apply
// guarantees: a result cell is either the old state's own cell or owns its
// memory apart from the update it was rebuilt from.
func TestCompactMerkleUpdateAppliedOwnership(t *testing.T) {
	for _, spec := range []preparedSpec{
		{shape: shapeDict, size: 200, changes: 5, mutation: -1, seed: 7},
		{shape: shapeNestedProof, size: 40, changes: 5, mutation: -1, seed: 8},
		{shape: shapeDupDepths, size: 40, changes: 1, mutation: -1, seed: 9},
	} {
		from, target := preparedTree(t, spec)
		rs := NewReadSet(from)
		built, err := rs.CreateCompactMerkleUpdate(cmuRecordedTransition(t, rs.Root(), target))
		if err != nil {
			t.Fatal(err)
		}
		update, err := FromBOC(built.ToBOC())
		if err != nil {
			t.Fatal(err)
		}

		foreign := map[*Cell]struct{}{}
		payload := map[*byte]struct{}{}
		var index func(cell *Cell)
		index = func(cell *Cell) {
			if _, ok := foreign[cell]; ok {
				return
			}
			foreign[cell] = struct{}{}
			if len(cell.data) > 0 {
				payload[&cell.data[0]] = struct{}{}
			}
			if cell.meta != nil && cell.meta.viewOf != nil {
				index(cell.meta.viewOf)
			}
			for _, ref := range cell.rawRefs() {
				index(ref)
			}
		}
		index(update)

		for mode, apply := range map[string]func(from, update *Cell) (*Cell, error){
			"verified": cmuNoCancel(ApplyCompactMerkleUpdate), "hinted": cmuNoCancel(ApplyCompactMerkleUpdateHinted),
		} {
			root, err := apply(from, update)
			if err != nil {
				t.Fatal(err)
			}

			seen := map[*Cell]struct{}{}
			var check func(cell *Cell)
			check = func(cell *Cell) {
				if _, ok := seen[cell]; ok {
					return
				}
				seen[cell] = struct{}{}

				if _, ok := foreign[cell]; ok {
					t.Fatalf("%s %s: result holds a cell of the update", spec.shape, mode)
				}
				if len(cell.data) > 0 {
					if _, ok := payload[&cell.data[0]]; ok {
						t.Fatalf("%s %s: result cell shares its payload with the update", spec.shape, mode)
					}
				}
				if cell.meta != nil && cell.meta.viewOf != nil {
					check(cell.meta.viewOf)
				}
				for _, ref := range cell.rawRefs() {
					check(ref)
				}
			}
			check(root)
		}
	}
}

// TestMerkleUpdateHeaderThroughProof reads the header of an update that sits
// inside a virtualized block proof: the right MERKLE_PROOF child has to be in
// the proof, everything below it and the bitmap need not be.
func TestMerkleUpdateHeaderThroughProof(t *testing.T) {
	c := newCMUDictCase(t, 100, 20, 2026121104)
	compact, err := c.rs.CreateCompactMerkleUpdate(c.to)
	if err != nil {
		t.Fatal(err)
	}
	classic, err := c.rs.CreateMerkleUpdate(c.to)
	if err != nil {
		t.Fatal(err)
	}

	through := func(update *Cell, keep ...*Cell) (*Cell, error) {
		block := BeginCell().MustStoreUInt(0x11ef55aa, 32).MustStoreRef(update).EndCell()
		kept := map[Hash]struct{}{update.HashKey(): {}}
		for _, cell := range keep {
			kept[cell.HashKey()] = struct{}{}
		}
		proof, err := block.CreateHashUsageProof(func(hash Hash) bool {
			_, ok := kept[hash]
			return ok
		})
		if err != nil {
			t.Fatal(err)
		}
		virtual, err := UnwrapProofVirtualized(proof, block.Hash())
		if err != nil {
			t.Fatal(err)
		}
		slice, err := virtual.BeginParse()
		if err != nil {
			t.Fatal(err)
		}
		return slice.PeekRefCellAt(0)
	}

	want, err := UnpackMerkleUpdateHeader(compact)
	if err != nil {
		t.Fatal(err)
	}

	proven, err := through(compact, compact.refs[1])
	if err != nil {
		t.Fatal(err)
	}
	if !proven.IsVirtualized() {
		t.Fatal("update inside the proof is expected to be a virtualized view")
	}
	got, err := UnpackMerkleUpdateHeader(proven)
	if err != nil {
		t.Fatalf("header through a proof holding the right child: %v", err)
	}
	if got != want {
		t.Fatalf("header through a proof: %+v, want %+v", got, want)
	}
	raw, err := MerkleUpdateNewRoot(proven)
	if err != nil {
		t.Fatal(err)
	}
	if raw.HashKeyAt(0) != want.NewHash {
		t.Fatal("new root reached through the proof names another state")
	}

	pruned, err := through(compact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = UnpackMerkleUpdateHeader(pruned); !errors.Is(err, ErrMerkleUpdateInvalid) || !strings.Contains(err.Error(), "right child is not MerkleProof") {
		t.Fatalf("header through a proof that pruned the right child: %v", err)
	}

	// The classic header is in the update cell itself: its children may be
	// pruned.
	proven, err = through(classic)
	if err != nil {
		t.Fatal(err)
	}
	got, err = UnpackMerkleUpdateHeader(proven)
	if err != nil {
		t.Fatalf("classic header through a proof: %v", err)
	}
	want.Compact = false
	if got != want {
		t.Fatalf("classic header through a proof: %+v, want %+v", got, want)
	}
}

func TestCompactMerkleUpdateRightStat(t *testing.T) {
	leafCell := func(bits uint) *Cell { return BeginCell().MustStoreSlice(make([]byte, (bits+7)/8), bits).EndCell() }

	t.Run("shared leaf", func(t *testing.T) {
		// Reference test SharedLeaf: parent 2+2*3, leaf 2+1.
		leaf := leafCell(1)
		stat := NewCompactMerkleUpdateRightStat(NewReadSet(BeginCell().EndCell()))
		if err := stat.AddRoot(BeginCell().MustStoreRef(leaf).MustStoreRef(leaf).EndCell()); err != nil {
			t.Fatal(err)
		}
		if stat.EstimateSize() != 11 {
			t.Fatalf("estimate %d, want 11", stat.EstimateSize())
		}
	})

	t.Run("repeated root", func(t *testing.T) {
		// Reference test RepeatedRoot.
		old := BeginCell().MustStoreRef(BeginCell().EndCell()).EndCell()
		rs := NewReadSet(old)
		x := rs.Root()
		proof, err := CreateMerkleProof(x)
		if err != nil {
			t.Fatal(err)
		}

		stat := NewCompactMerkleUpdateRightStat(rs)
		if err = stat.AddRoot(proof); err != nil {
			t.Fatal(err)
		}
		below := stat.EstimateSize()
		if err = stat.AddRoot(x); err != nil {
			t.Fatal(err)
		}
		first := stat.EstimateSize()
		if first <= below {
			t.Fatalf("estimate %d did not grow from %d when the cell became a root", first, below)
		}
		if err = stat.AddRoot(x); err != nil {
			t.Fatal(err)
		}
		if stat.EstimateSize() != first {
			t.Fatalf("estimate moved from %d to %d on the same root", first, stat.EstimateSize())
		}
		if err = stat.AddRoot(nil); err != nil || stat.EstimateSize() != first {
			t.Fatalf("an absent root changed the estimate: %v", err)
		}
	})

	t.Run("lazy duplicates load once", func(t *testing.T) {
		// Reference test CellDb: a hash-equal double-reference DAG behind lazy
		// cells is 2^100 paths and 100 cells.
		cell := leafCell(8)
		for i := 0; i < 100; i++ {
			cell = BeginCell().MustStoreUInt(uint64(i), 16).MustStoreRef(cell).MustStoreRef(cell).EndCell()
		}
		loader := newPreparedLoader(cell)
		old := BeginCell().MustStoreUInt(1, 8).EndCell()

		stat := NewCompactMerkleUpdateRightStat(NewReadSet(old))
		if err := stat.AddRoot(BeginCell().MustStoreRef(loader.lazyRoot(cell)).EndCell()); err != nil {
			t.Fatal(err)
		}
		if loads := loader.loadCount(); loads > 100 {
			t.Fatalf("estimator loaded %d cells of a 101-cell DAG", loads)
		}
		for hash, calls := range loader.snapshot() {
			if calls != 1 {
				t.Fatalf("cell %x loaded %d times", hash[:], calls)
			}
		}
	})

	t.Run("tracked cells are not loaded", func(t *testing.T) {
		c := newCMUDictCase(t, 300, 0, 2026121105)
		loader := newPreparedLoader(c.from)
		rs := NewReadSet(loader.lazyRoot(c.from))
		root, err := rs.Root().BeginParse()
		if err != nil {
			t.Fatal(err)
		}
		dict, err := root.PeekRefCellAt(0)
		if err != nil {
			t.Fatal(err)
		}
		loads := loader.loadCount()

		stat := NewCompactMerkleUpdateRightStat(rs)
		if err = stat.AddRoot(BeginCell().MustStoreUInt(7, 8).MustStoreRef(dict).EndCell()); err != nil {
			t.Fatal(err)
		}
		if loader.loadCount() != loads {
			t.Fatalf("estimator loaded %d source cells", loader.loadCount()-loads)
		}
		// New root: 2+1+3, the reused dictionary: one pruned branch.
		if stat.EstimateSize() != 6+38 {
			t.Fatalf("estimate %d, want 44", stat.EstimateSize())
		}
	})

	t.Run("failures", func(t *testing.T) {
		old := BeginCell().MustStoreUInt(1, 8).EndCell()
		body := BeginCell().MustStoreUInt(2, 8).MustStoreRef(leafCell(300)).EndCell()
		proof, err := body.CreateHashUsageProof(func(Hash) bool { return false })
		if err != nil {
			t.Fatal(err)
		}
		virtual, err := UnwrapProofVirtualized(proof, body.Hash())
		if err != nil {
			t.Fatal(err)
		}
		slice, err := virtual.BeginParse()
		if err != nil {
			t.Fatal(err)
		}
		pruned, err := slice.PeekRefCellAt(0)
		if err != nil {
			t.Fatal(err)
		}
		stat := NewCompactMerkleUpdateRightStat(NewReadSet(old))
		if err = stat.AddRoot(pruned); !errors.Is(err, ErrCompactMerkleUpdateStatVirtualized) {
			t.Fatalf("virtualized cell: %v", err)
		}

		nested := leafCell(8)
		for i := 0; i < compactMerkleUpdateStatMaxDepth; i++ {
			if nested, err = CreateMerkleProof(nested); err != nil {
				t.Fatal(err)
			}
		}
		stat = NewCompactMerkleUpdateRightStat(NewReadSet(old))
		if err = stat.AddRoot(nested); !errors.Is(err, ErrCompactMerkleUpdateStatDepth) {
			t.Fatalf("Merkle depth %d: %v", compactMerkleUpdateStatMaxDepth, err)
		}
	})
}

// newCMUNestedCase is a transition whose new state holds the same new cell
// under a Merkle proof and outside it. The cell reuses old subtrees, so its
// built form has a level, and the second occurrence has to become a pruned
// branch naming the first.
func newCMUNestedCase(tb testing.TB) (cmuDictCase, *Cell) {
	tb.Helper()

	c := newCMUDictCase(tb, 2000, 150, 2026121106)
	slice, err := c.to.BeginParse()
	if err != nil {
		tb.Fatal(err)
	}
	dict, err := slice.PeekRefCellAt(0)
	if err != nil {
		tb.Fatal(err)
	}

	shared := BeginCell().MustStoreUInt(0xC0FFEE, 24).MustStoreRef(dict).EndCell()
	proof, err := CreateMerkleProof(shared)
	if err != nil {
		tb.Fatal(err)
	}
	c.to = BeginCell().MustStoreUInt(0x53544154, 32).MustStoreRef(dict).MustStoreRef(proof).MustStoreRef(shared).EndCell()
	return c, shared
}

func TestCompactMerkleUpdateRightToRight(t *testing.T) {
	c, shared := newCMUNestedCase(t)

	build, err := c.rs.CreateCompactMerkleUpdateApplied(c.to, 0)
	if err != nil {
		t.Fatal(err)
	}
	cmuCheckBuild(t, "nested", c.from, c.to, build)
	cmuCheckLazyApply(t, c.from, c.to, build)

	body, err := MerkleUpdateNewRoot(build.Update)
	if err != nil {
		t.Fatal(err)
	}
	// Reference order: the dictionary, the proof with the shared cell at Merkle
	// depth 1, then the shared cell again at depth 0.
	inProof, again := body.refs[1].refs[0], body.refs[2]
	if inProof.GetType() != OrdinaryCellType || inProof.Level() != 2 {
		t.Fatalf("first occurrence: type %v level %d", inProof.GetType(), inProof.Level())
	}
	if again.GetType() != PrunedCellType || again.Level() != 1 || again.HashKeyAt(0) != shared.HashKey() {
		t.Fatalf("second occurrence is not a pruned branch naming the first: type %v level %d", again.GetType(), again.Level())
	}
	for _, hash := range build.OldVisited {
		if hash == shared.HashKey() {
			t.Fatal("a cell of the new state was reported as an opened old cell")
		}
	}

	for _, workers := range []int{2, 4, 8} {
		parallel, err := c.rs.CreateCompactMerkleUpdateApplied(c.to, build.MemoCells, workers)
		if err != nil {
			t.Fatal(err)
		}
		if parallel.Update.HashKey() != build.Update.HashKey() {
			t.Fatalf("update built by %d workers differs from the sequential one", workers)
		}
	}
}
