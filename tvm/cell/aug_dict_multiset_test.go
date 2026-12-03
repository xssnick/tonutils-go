package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"testing"
)

// multisetOp is one update of a differential case: a nil value deletes.
type multisetOp struct {
	key   []byte
	value *Cell
}

type multisetOrder int

const (
	multisetRandomOrder multisetOrder = iota
	multisetAscendingOrder
	multisetDescendingOrder
)

func (o multisetOrder) String() string {
	switch o {
	case multisetAscendingOrder:
		return "ascending"
	case multisetDescendingOrder:
		return "descending"
	default:
		return "random"
	}
}

// Multiset must be indistinguishable from the two bulk passes it replaces and
// from the key-by-key loop. Every round below applies one mixed batch three
// ways — Multiset, DeleteManyByBytes followed by SetManyByBytes, and repeated
// Set/Delete — and compares the wrapped roots, which commit to every label,
// value and recombined augmentation.
func TestAugmentedMultisetMatchesBulkPasses(t *testing.T) {
	rnd := rand.New(rand.NewSource(2026111401))
	widths := []uint{1, 2, 3, 5, 7, 8, 9, 13, 16, 24, 31, 32, 64, 77, 256}
	for round := 0; round < 600; round++ {
		keyBits := widths[rnd.Intn(len(widths))]
		space := 1 << min(keyBits, 12)
		existingCount := rnd.Intn(min(96, space) + 1)
		existing := uniqueRawAugKeys(rnd, keyBits, existingCount)
		base := multisetSeedDict(t, keyBits, existing, rnd.Intn(2) == 0)

		ops := randomMultisetOps(rnd, keyBits, existing, min(64, space))
		order := multisetOrder(rnd.Intn(3))
		parallelism := 1 + rnd.Intn(4)
		name := fmt.Sprintf("round-%d-%s-existing-%d-ops-%d-%s-p%d",
			round, testNameBits(keyBits), existingCount, len(ops), order, parallelism)
		assertMultisetMatches(t, name, base, keyBits, ops, order, parallelism)
	}
}

func TestAugmentedMultisetEdgeCases(t *testing.T) {
	const keyBits = 64
	key := func(v uint64) []byte {
		return binary.BigEndian.AppendUint64(nil, v)
	}
	keys := func(values ...uint64) [][]byte {
		out := make([][]byte, len(values))
		for i, v := range values {
			out[i] = key(v)
		}
		return out
	}
	dense := make([]uint64, 300)
	for i := range dense {
		dense[i] = 0x1234_5678_9abc_0000 + uint64(i)
	}
	sparse := make([]uint64, 300)
	for i := range sparse {
		sparse[i] = uint64(i) << 55
	}

	for _, tc := range []struct {
		name     string
		existing [][]byte
		ops      func() []multisetOp
	}{
		{name: "empty-dict-inserts", ops: func() []multisetOp {
			return multisetSets(keys(5, 1, 9, 1<<63, 0, ^uint64(0)), 1)
		}},
		{name: "single-key-insert", ops: func() []multisetOp {
			return multisetSets(keys(42), 1)
		}},
		{name: "single-key-replace", existing: keys(42), ops: func() []multisetOp {
			return multisetSets(keys(42), 2)
		}},
		{name: "single-key-delete", existing: keys(42), ops: func() []multisetOp {
			return multisetDeletes(keys(42))
		}},
		{name: "single-key-delete-and-insert", existing: keys(42), ops: func() []multisetOp {
			return append(multisetDeletes(keys(42)), multisetSets(keys(43), 1)...)
		}},
		{name: "delete-everything", existing: keys(dense...), ops: func() []multisetOp {
			return multisetDeletes(keys(dense...))
		}},
		{name: "delete-everything-sparse", existing: keys(sparse...), ops: func() []multisetOp {
			return multisetDeletes(keys(sparse...))
		}},
		{name: "replace-everything", existing: keys(dense...), ops: func() []multisetOp {
			return multisetSets(keys(dense...), 3)
		}},
		{name: "delete-all-but-one", existing: keys(dense...), ops: func() []multisetOp {
			return multisetDeletes(keys(dense[1:]...))
		}},
		{name: "delete-one-side-insert-other", existing: keys(dense...), ops: func() []multisetOp {
			ops := multisetDeletes(keys(dense[:150]...))
			for i := range 150 {
				ops = append(ops, multisetSets(keys(dense[len(dense)-1]+1+uint64(i)), 4)...)
			}
			return ops
		}},
		{name: "delete-subtree-replace-sibling", existing: keys(dense...), ops: func() []multisetOp {
			ops := multisetDeletes(keys(dense[:128]...))
			return append(ops, multisetSets(keys(dense[128:256]...), 5)...)
		}},
		{name: "delete-and-reinsert-under-merged-edge", existing: keys(0b1000<<60, 0b1001<<60, 0b1100<<60), ops: func() []multisetOp {
			ops := multisetDeletes(keys(0b1100 << 60))
			return append(ops, multisetSets(keys(0b1101<<60, 0b1000<<60|1), 6)...)
		}},
		{name: "shared-prefix-last-bit", existing: keys(0xff00, 0xff02, 0xff04), ops: func() []multisetOp {
			ops := multisetSets(keys(0xff01, 0xff03, 0xff05), 7)
			return append(ops, multisetDeletes(keys(0xff02))...)
		}},
		{name: "batch-above-old-leaf", existing: keys(0xabcd_0000_0000_0000), ops: func() []multisetOp {
			// The old leaf's label outlives the batch's common prefix: the leaf
			// moves down beside freshly built keys and is itself replaced.
			return multisetSets(keys(0xabcd_0000_0000_0000, 0xabcd_8000_0000_0000, 0xabcd_0000_0000_0001), 8)
		}},
		{name: "batch-above-old-leaf-deleted", existing: keys(0xabcd_0000_0000_0000), ops: func() []multisetOp {
			ops := multisetDeletes(keys(0xabcd_0000_0000_0000))
			return append(ops, multisetSets(keys(0xabcd_8000_0000_0000, 0xabcd_0000_0000_0001), 9)...)
		}},
		{name: "batch-above-old-fork-deleted", existing: keys(0xab00, 0xab01), ops: func() []multisetOp {
			ops := multisetDeletes(keys(0xab00, 0xab01))
			return append(ops, multisetSets(keys(0xab80, 0xab02), 10)...)
		}},
		{name: "diverging-outside-dense-run", existing: keys(dense...), ops: func() []multisetOp {
			return multisetSets(keys(1, 2, 3, ^uint64(0)), 11)
		}},
	} {
		for _, order := range []multisetOrder{multisetAscendingOrder, multisetDescendingOrder, multisetRandomOrder} {
			for _, parallelism := range []int{1, 2, 16} {
				base := multisetSeedDict(t, keyBits, tc.existing, true)
				name := fmt.Sprintf("%s-%s-p%d", tc.name, order, parallelism)
				assertMultisetMatches(t, name, base, keyBits, tc.ops(), order, parallelism)
			}
		}
	}

	t.Run("delete-everything-is-canonical-empty", func(t *testing.T) {
		base := multisetSeedDict(t, keyBits, keys(dense...), false)
		if err := base.Multiset(multisetUpdates(multisetDeletes(keys(dense...)))); err != nil {
			t.Fatal(err)
		}
		empty, err := NewAugDict(keyBits, bulkSumAugmentation{})
		if err != nil {
			t.Fatal(err)
		}
		if !base.IsEmpty() || base.AsCell().HashKey() != empty.AsCell().HashKey() {
			t.Fatal("deleting every key did not give the canonical empty dictionary")
		}
	})
}

// A batch that deletes a leaf and inserts a key under its label builds the new
// leaf once, directly under the merged edge, and rebuilds the parent fork: two
// cells in all. The new key is not built under a fork and then pulled up.
func TestAugmentedMultisetBuildsMovedDownSurvivorOnce(t *testing.T) {
	const keyBits = 64
	key := func(v uint64) []byte {
		return binary.BigEndian.AppendUint64(nil, v)
	}
	ops := append(multisetDeletes([][]byte{key(1 << 63)}), multisetSets([][]byte{key(1<<63 | 1)}, 1)...)
	for _, loaded := range []bool{false, true} {
		base := multisetSeedDict(t, keyBits, [][]byte{key(0), key(1 << 63)}, loaded)
		assertMultisetMatches(t, fmt.Sprintf("loaded-%v", loaded), base, keyBits, ops, multisetAscendingOrder, 1)

		created := 0
		dict := base.Copy()
		dict.SetTrace(NewTrace(TraceHooks{OnCreate: func() { created++ }}))
		if err := dict.Multiset(multisetUpdates(ops)); err != nil {
			t.Fatal(err)
		}
		if created != 2 {
			t.Fatalf("loaded %v: Multiset created %d cells, want the new leaf and its parent", loaded, created)
		}
	}
}

// An untouched subtree is carried over as it is, even when its label is
// encoded validly but not canonically. The two bulk passes merge it up while
// deleting its neighbour and split it again while setting, which re-encodes
// it; Multiset keeps it, which is what setting before deleting gives.
func TestAugmentedMultisetKeepsNonCanonicalSibling(t *testing.T) {
	const keyBits = 2
	k00, k01, k10, k11 := []byte{0x00}, []byte{0x40}, []byte{0x80}, []byte{0xc0}
	canonical := multisetSeedDict(t, keyBits, [][]byte{k00, k10, k11}, false).RootCell()

	// The right child is the fork over 10 and 11. Its empty label, stored as
	// hml_short "00", is stored again as the equally valid hml_long "100".
	right := canonical.MustPeekRef(1)
	loader := right.MustBeginParse()
	if loader.MustLoadUInt(2) != 0 {
		t.Fatal("right child label is not the short empty form")
	}
	nonCanonical := BeginCell().MustStoreUInt(0b100, 3).MustStoreUInt(loader.MustLoadUInt(64), 64).
		MustStoreRef(right.MustPeekRef(0)).MustStoreRef(right.MustPeekRef(1)).EndCell()
	rootBuilder := canonical.ToBuilder()
	rootBuilder.refs[1] = nonCanonical
	root := rootBuilder.EndCell()

	updates := []multisetOp{{key: k00}, {key: k01, value: multisetValue(k01, 1)}}
	multiset := root.AsAugDict(keyBits, bulkSumAugmentation{})
	if err := multiset.Multiset(multisetUpdates(updates)); err != nil {
		t.Fatal(err)
	}
	if multiset.RootCell().MustPeekRef(1).HashKey() != nonCanonical.HashKey() {
		t.Fatal("Multiset rebuilt the untouched subtree")
	}

	setThenDelete := root.AsAugDict(keyBits, bulkSumAugmentation{})
	if _, err := setThenDelete.SetBuilderByBytesKeyWithMode(k01, updates[1].value.ToBuilder(), DictSetModeSet); err != nil {
		t.Fatal(err)
	}
	if err := setThenDelete.DeleteByBytesKey(k00); err != nil {
		t.Fatal(err)
	}
	if multiset.RootCell().HashKey() != setThenDelete.RootCell().HashKey() {
		t.Fatal("Multiset differs from setting before deleting")
	}

	passes := root.AsAugDict(keyBits, bulkSumAugmentation{})
	if err := passes.DeleteManyByBytes([][]byte{k00}); err != nil {
		t.Fatal(err)
	}
	if err := passes.SetManyByBytes([]AugmentedBytesEntry{{Key: k01, Value: updates[1].value}}); err != nil {
		t.Fatal(err)
	}
	if passes.RootCell().MustPeekRef(1).HashKey() == nonCanonical.HashKey() {
		t.Fatal("the bulk passes kept the non-canonical subtree; the case no longer separates them")
	}
}

// Multiset builds only the final tree. A survivor that would overflow a cell
// under the longer label the deletes alone give it, and fits again once the
// sets split that label, does not fail the batch, while DeleteMany alone does.
func TestAugmentedMultisetSkipsIntermediateTree(t *testing.T) {
	const keyBits = 256
	rnd := rand.New(rand.NewSource(2026111408))
	a := make([]byte, 32)
	_, _ = rnd.Read(a)
	a[1] &^= 0x20  // bit 10
	a[25] &^= 0x80 // bit 200
	b, c := slices.Clone(a), slices.Clone(a)
	b[1] |= 0x20
	c[25] |= 0x80

	// a's leaf carries a 245-bit label beside its 700-bit value and 64-bit
	// extra; alone at the root its label would take 256 bits and its encoding
	// 12 more, 1031 bits in all.
	large := make([]byte, 88)
	_, _ = rnd.Read(large)
	base, err := NewAugDict(keyBits, bulkSumAugmentation{})
	if err != nil {
		t.Fatal(err)
	}
	// b goes first: a alone would not fit.
	if _, err = base.SetBuilderByBytesKeyWithMode(b, BeginCell().MustStoreUInt(1, 8), DictSetModeSet); err != nil {
		t.Fatal(err)
	}
	if _, err = base.SetBuilderByBytesKeyWithMode(a, BeginCell().MustStoreSlice(large, 700), DictSetModeSet); err != nil {
		t.Fatal(err)
	}

	deletesOnly := base.Copy()
	if err = deletesOnly.DeleteManyByBytes([][]byte{b}); err == nil {
		t.Fatal("deleting b alone fit a; the case no longer builds an overflowing intermediate tree")
	}

	multiset := base.Copy()
	if err = multiset.Multiset([]DictBulkKV{{Key: b}, {Key: c, Value: BeginCell().MustStoreUInt(2, 8)}}); err != nil {
		t.Fatalf("Multiset: %v", err)
	}
	setThenDelete := base.Copy()
	if _, err = setThenDelete.SetBuilderByBytesKeyWithMode(c, BeginCell().MustStoreUInt(2, 8), DictSetModeSet); err != nil {
		t.Fatal(err)
	}
	if err = setThenDelete.DeleteByBytesKey(b); err != nil {
		t.Fatal(err)
	}
	if multiset.AsCell().HashKey() != setThenDelete.AsCell().HashKey() {
		t.Fatal("Multiset differs from setting before deleting")
	}
}

// A batch large enough to fork must give one result whatever the worker budget,
// and must never run more callbacks at once than that budget.
func TestAugmentedMultisetParallelMatchesSequentialAndBoundsWorkers(t *testing.T) {
	const keyBits = 64
	rnd := rand.New(rand.NewSource(2026111402))
	existing := uniqueRawAugKeys(rnd, keyBits, 4096)
	ops := randomMultisetOps(rnd, keyBits, existing, 3000)

	var want Hash
	for _, workers := range []int{1, 2, 3, 8, 16} {
		probe := &parallelProbeAugmentation{}
		dict, err := NewAugDict(keyBits, probe)
		if err != nil {
			t.Fatal(err)
		}
		if err = dict.Multiset(multisetUpdates(multisetSets(existing, 0))); err != nil {
			t.Fatal(err)
		}

		probe.reset()
		if err = dict.Multiset(multisetUpdates(ops), workers); err != nil {
			t.Fatalf("Multiset with %d workers: %v", workers, err)
		}
		got := probe.max.Load()
		if got > int32(workers) {
			t.Fatalf("Multiset with %d workers ran %d callbacks at once", workers, got)
		}
		if workers == 1 && got != 1 {
			t.Fatalf("sequential Multiset ran %d callbacks at once", got)
		}

		root := dict.AsCell().HashKey()
		if workers == 1 {
			want = root
			continue
		}
		if root != want {
			t.Fatalf("root with %d workers = %x, sequential = %x", workers, root[:8], want[:8])
		}
	}

	// The same batch against the two-pass path closes the loop.
	base := multisetSeedDict(t, keyBits, existing, false)
	assertMultisetMatches(t, "against-bulk-passes", base, keyBits, ops, multisetRandomOrder, 8)
}

func TestAugmentedMultisetForkRule(t *testing.T) {
	for _, tc := range []struct {
		parallelism int
		left, right int
		want        bool
	}{
		{parallelism: 1, left: 4096, right: 4096},
		{parallelism: 8, left: augMultisetParallelMinKeys - 1, right: 4096},
		{parallelism: 8, left: 4096, right: augMultisetParallelMinKeys - 1},
		{parallelism: 8, left: augMultisetParallelMinKeys, right: augMultisetParallelMinKeys, want: true},
		{parallelism: 2, left: 4096, right: 300, want: true},
	} {
		state := augmentedMutationState{parallelism: tc.parallelism}
		if got := state.shouldForkMultiset(tc.left, tc.right); got != tc.want {
			t.Fatalf("shouldForkMultiset(%d, %d) with parallelism %d = %v, want %v",
				tc.left, tc.right, tc.parallelism, got, tc.want)
		}
	}
}

// Lazily loaded, traced dictionaries take the same descent as resident ones.
// The path recorder behind the trace is not safe for concurrent callbacks, so
// this case runs on one worker.
func TestAugmentedMultisetLazyTracedMatchesResident(t *testing.T) {
	const keyBits = 32
	rnd := rand.New(rand.NewSource(2026111403))
	existing := uniqueRawAugKeys(rnd, keyBits, 400)
	resident := multisetSeedDict(t, keyBits, existing, false)
	ops := randomMultisetOps(rnd, keyBits, existing, 300)

	want := resident.Copy()
	if err := want.Multiset(multisetUpdates(ops)); err != nil {
		t.Fatal(err)
	}
	lazy, _, recorder := bulkLoadedLazyDict(t, resident, nil)
	if err := lazy.Multiset(multisetUpdates(ops)); err != nil {
		t.Fatalf("lazy Multiset: %v", err)
	}
	if lazy.AsCell().HashKey() != want.AsCell().HashKey() {
		t.Fatal("lazy traced root differs from the resident one")
	}
	if len(recorder.path) == 0 {
		t.Fatal("lazy Multiset reported no loads to the dictionary trace")
	}
}

func TestAugmentedMultisetRejectsBadInput(t *testing.T) {
	const keyBits = 13
	existing := [][]byte{{0x10, 0x00}, {0x20, 0x00}, {0x30, 0x08}}
	value := func(v uint64) *Builder {
		return BeginCell().MustStoreUInt(v, 16)
	}

	for _, tc := range []struct {
		name    string
		updates []DictBulkKV
		is      error
	}{
		{name: "short-key", updates: []DictBulkKV{{Key: []byte{0x40, 0}, Value: value(1)}, {Key: []byte{0x50}, Value: value(1)}}},
		{name: "duplicate-sets", updates: []DictBulkKV{{Key: []byte{0x40, 0}, Value: value(1)}, {Key: []byte{0x40, 0}, Value: value(2)}}},
		{name: "duplicate-padding", updates: []DictBulkKV{{Key: []byte{0x40, 0x00}, Value: value(1)}, {Key: []byte{0x40, 0x07}, Value: value(2)}}},
		{name: "duplicate-set-and-delete", updates: []DictBulkKV{{Key: []byte{0x10, 0}}, {Key: []byte{0x10, 0}, Value: value(2)}}},
		{name: "duplicate-in-descending-run", updates: []DictBulkKV{{Key: []byte{0x60, 0}, Value: value(1)}, {Key: []byte{0x50, 0}, Value: value(1)}, {Key: []byte{0x50, 0}, Value: value(1)}}},
		{name: "missing-delete", updates: []DictBulkKV{{Key: []byte{0x11, 0}}, {Key: []byte{0x40, 0}, Value: value(1)}}, is: ErrNoSuchKeyInDict},
		{name: "missing-delete-beside-existing-leaf", updates: []DictBulkKV{{Key: []byte{0x30, 0x10}}}, is: ErrNoSuchKeyInDict},
		{name: "missing-delete-under-existing-fork", updates: []DictBulkKV{{Key: []byte{0x10, 0}}, {Key: []byte{0x18, 0}}}, is: ErrNoSuchKeyInDict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dict := multisetSeedDict(t, keyBits, existing, false)
			before := dict.AsCell().HashKey()
			err := dict.Multiset(tc.updates)
			if err == nil {
				t.Fatal("bad batch accepted")
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Fatalf("error %v, want %v", err, tc.is)
			}
			if dict.AsCell().HashKey() != before {
				t.Fatal("failed batch changed the dictionary")
			}

			// The two-pass path rejects the same batch.
			var sets []AugmentedBytesEntry
			var deletes [][]byte
			for _, update := range tc.updates {
				if update.Value == nil {
					deletes = append(deletes, update.Key)
					continue
				}
				sets = append(sets, AugmentedBytesEntry{Key: update.Key, Value: update.Value.EndCell()})
			}
			old := multisetSeedDict(t, keyBits, existing, false)
			if old.DeleteManyByBytes(deletes) == nil && old.SetManyByBytes(sets) == nil && !deletesAndSetsShareKey(tc.updates, keyBits) {
				t.Fatal("two-pass path accepted the batch")
			}
		})
	}

	t.Run("delete-from-empty", func(t *testing.T) {
		dict, err := NewAugDict(keyBits, bulkSumAugmentation{})
		if err != nil {
			t.Fatal(err)
		}
		if err = dict.Multiset([]DictBulkKV{{Key: []byte{0x10, 0}}}); !errors.Is(err, ErrNoSuchKeyInDict) {
			t.Fatalf("delete from empty: %v", err)
		}
		if !dict.IsEmpty() {
			t.Fatal("failed delete changed the dictionary")
		}
	})

	t.Run("parallelism", func(t *testing.T) {
		dict := multisetSeedDict(t, keyBits, existing, false)
		for _, parallelism := range [][]int{{0}, {-1}, {2, 3}} {
			if err := dict.Multiset([]DictBulkKV{{Key: []byte{0x40, 0}, Value: value(1)}}, parallelism...); err == nil {
				t.Fatalf("parallelism %v accepted", parallelism)
			}
		}
	})

	t.Run("read-only", func(t *testing.T) {
		dict := multisetSeedDict(t, keyBits, existing, false)
		readOnly, err := dict.AsCell().MustBeginParse().LoadAugDict(keyBits, ReadOnlyAugmentation{SkipExtraFn: bulkSumAugmentation{}.SkipExtra}, false)
		if err != nil {
			t.Fatal(err)
		}
		if err = readOnly.Multiset([]DictBulkKV{{Key: []byte{0x40, 0}, Value: value(1)}}); !errors.Is(err, ErrAugmentationSemanticsUnavailable) {
			t.Fatalf("read-only Multiset: %v", err)
		}
		if err = readOnly.Multiset(nil); err != nil {
			t.Fatalf("empty batch on a read-only dictionary: %v", err)
		}
	})
}

// deletesAndSetsShareKey reports a batch naming one key in both a delete and a
// set: two separate passes accept it, a single pass rejects it as a duplicate.
func deletesAndSetsShareKey(updates []DictBulkKV, keyBits uint) bool {
	for i := range updates {
		for j := range updates {
			if (updates[i].Value == nil) != (updates[j].Value == nil) &&
				compareDictBulkKeys(updates[i].Key, updates[j].Key, keyBits) == 0 {
				return true
			}
		}
	}
	return false
}

func TestAugmentedMultisetSortOrders(t *testing.T) {
	rnd := rand.New(rand.NewSource(2026111404))
	for _, keyBits := range []uint{3, 8, 13, 64} {
		keys := uniqueRawAugKeys(rnd, keyBits, min(300, 1<<min(keyBits, 12)))
		want := make([]DictBulkKV, len(keys))
		for i, key := range keys {
			want[i] = DictBulkKV{Key: key}
		}
		sortDictBulkItems(want, keyBits)

		for _, order := range []multisetOrder{multisetAscendingOrder, multisetDescendingOrder, multisetRandomOrder} {
			got := slices.Clone(want)
			switch order {
			case multisetDescendingOrder:
				slices.Reverse(got)
			case multisetRandomOrder:
				rnd.Shuffle(len(got), func(i, j int) { got[i], got[j] = got[j], got[i] })
			}
			sortAugMultisetUpdates(got, keyBits)
			for i := range got {
				if !bytes.Equal(got[i].Key, want[i].Key) {
					t.Fatalf("%d bits %s: position %d holds %x, want %x", keyBits, order, i, got[i].Key, want[i].Key)
				}
			}
		}
	}
}

func assertMultisetMatches(
	t *testing.T,
	name string,
	base *AugmentedDictionary,
	keyBits uint,
	ops []multisetOp,
	order multisetOrder,
	parallelism int,
) {
	t.Helper()

	ordered := slices.Clone(ops)
	switch order {
	case multisetAscendingOrder, multisetDescendingOrder:
		slices.SortFunc(ordered, func(a, b multisetOp) int {
			return compareDictBulkKeys(a.key, b.key, keyBits)
		})
		if order == multisetDescendingOrder {
			slices.Reverse(ordered)
		}
	default:
		rand.New(rand.NewSource(int64(len(ops)))).Shuffle(len(ordered), func(i, j int) {
			ordered[i], ordered[j] = ordered[j], ordered[i]
		})
	}

	multiset := base.Copy()
	if err := multiset.Multiset(multisetUpdates(ordered), parallelism); err != nil {
		t.Fatalf("%s: Multiset: %v", name, err)
	}

	var sets []AugmentedBytesEntry
	var deletes [][]byte
	for _, op := range ordered {
		if op.value == nil {
			deletes = append(deletes, op.key)
			continue
		}
		sets = append(sets, AugmentedBytesEntry{Key: op.key, Value: op.value})
	}
	passes := base.Copy()
	if err := passes.DeleteManyByBytes(deletes, parallelism); err != nil {
		t.Fatalf("%s: DeleteManyByBytes: %v", name, err)
	}
	if err := passes.SetManyByBytes(sets, parallelism); err != nil {
		t.Fatalf("%s: SetManyByBytes: %v", name, err)
	}

	repeated := base.Copy()
	for _, op := range ordered {
		var err error
		if op.value == nil {
			err = repeated.DeleteByBytesKey(op.key)
		} else {
			_, err = repeated.SetBuilderByBytesKeyWithMode(op.key, op.value.ToBuilder(), DictSetModeSet)
		}
		if err != nil {
			t.Fatalf("%s: repeated update: %v", name, err)
		}
	}

	want := passes.AsCell().HashKey()
	if got := multiset.AsCell().HashKey(); got != want {
		t.Fatalf("%s: Multiset root %x, bulk passes %x", name, got[:8], want[:8])
	}
	if got := repeated.AsCell().HashKey(); got != want {
		t.Fatalf("%s: repeated root %x, bulk passes %x", name, got[:8], want[:8])
	}
	if got, want := multiset.GetRootExtra().HashKey(), passes.GetRootExtra().HashKey(); got != want {
		t.Fatalf("%s: root extra differs", name)
	}
}

// multisetSeedDict builds a dictionary holding keys. A loaded one comes back
// through its serialized form, so it neither owns its nodes nor arms an arena.
func multisetSeedDict(tb testing.TB, keyBits uint, keys [][]byte, loaded bool) *AugmentedDictionary {
	tb.Helper()

	dict, err := NewAugDict(keyBits, bulkSumAugmentation{})
	if err != nil {
		tb.Fatal(err)
	}
	for _, key := range keys {
		if _, err = dict.SetBuilderByBytesKeyWithMode(key, multisetValue(key, 0).ToBuilder(), DictSetModeSet); err != nil {
			tb.Fatal(err)
		}
	}
	if !loaded {
		return dict
	}

	wrapped, err := dict.ToCell()
	if err != nil {
		tb.Fatal(err)
	}
	decoded, err := FromBOC(wrapped.ToBOC())
	if err != nil {
		tb.Fatal(err)
	}
	reloaded, err := decoded.MustBeginParse().LoadAugDict(keyBits, bulkSumAugmentation{}, false)
	if err != nil {
		tb.Fatal(err)
	}
	return reloaded
}

// randomMultisetOps mixes replaces and deletes of existing keys with inserts
// of fresh ones. Some rounds delete heavily, so whole subtrees disappear.
func randomMultisetOps(rnd *rand.Rand, keyBits uint, existing [][]byte, maxOps int) []multisetOp {
	deleteShare := []int{0, 10, 50, 90, 100}[rnd.Intn(5)]
	touched := rnd.Intn(len(existing) + 1)
	perm := rnd.Perm(len(existing))
	ops := make([]multisetOp, 0, maxOps)
	for _, i := range perm[:touched] {
		if len(ops) == maxOps {
			break
		}
		if rnd.Intn(100) < deleteShare {
			ops = append(ops, multisetOp{key: existing[i]})
			continue
		}
		ops = append(ops, multisetOp{key: existing[i], value: multisetValue(existing[i], uint64(1+rnd.Intn(3)))})
	}

	used := make(map[string]struct{}, len(existing))
	for _, key := range existing {
		used[string(multisetKeyBits(key, keyBits))] = struct{}{}
	}
	fresh := rnd.Intn(maxOps - len(ops) + 1)
	for attempts := 0; fresh > 0 && attempts < 64*maxOps; attempts++ {
		key := uniqueRawAugKeys(rnd, keyBits, 1)[0]
		id := string(multisetKeyBits(key, keyBits))
		if _, seen := used[id]; seen {
			continue
		}
		used[id] = struct{}{}
		ops = append(ops, multisetOp{key: key, value: multisetValue(key, 7)})
		fresh--
	}
	return ops
}

func multisetKeyBits(key []byte, keyBits uint) []byte {
	out := slices.Clone(key[:(keyBits+7)/8])
	if rem := keyBits % 8; rem != 0 {
		out[len(out)-1] &= byte(0xFF << (8 - rem))
	}
	return out
}

// multisetValue varies its size and references by key and generation, so the
// summed augmentation differs across the tree.
func multisetValue(key []byte, generation uint64) *Cell {
	b := BeginCell().MustStoreUInt(generation, 8).MustStoreSlice(key, uint(len(key))*8)
	if (int(key[0])+int(generation))%3 == 0 {
		b.MustStoreRef(BeginCell().MustStoreUInt(generation, 32).EndCell())
	}
	return b.EndCell()
}

func multisetSets(keys [][]byte, generation uint64) []multisetOp {
	ops := make([]multisetOp, len(keys))
	for i, key := range keys {
		ops[i] = multisetOp{key: key, value: multisetValue(key, generation)}
	}
	return ops
}

func multisetDeletes(keys [][]byte) []multisetOp {
	ops := make([]multisetOp, len(keys))
	for i, key := range keys {
		ops[i] = multisetOp{key: key}
	}
	return ops
}

func multisetUpdates(ops []multisetOp) []DictBulkKV {
	updates := make([]DictBulkKV, len(ops))
	for i, op := range ops {
		updates[i].Key = op.key
		if op.value != nil {
			updates[i].Value = op.value.ToBuilder()
		}
	}
	return updates
}

// BenchmarkAugmentedMultisetVersusBulkPasses replays an order-book shaped
// freeze: 64-bit price keys, a mix of replaced, inserted and deleted levels on
// a large side, keys already in order. The passes variant is the
// DeleteManyByBytes + SetManyByUint pair with one finalized value cell per
// level that Multiset replaces.
func BenchmarkAugmentedMultisetVersusBulkPasses(b *testing.B) {
	const (
		keyBits  = 64
		existing = 50_000
		batch    = 4096
	)
	rnd := rand.New(rand.NewSource(2026111405))
	prices := make([]uint64, 0, existing)
	for len(prices) < existing {
		prices = append(prices, 1_000_000+uint64(rnd.Intn(4*existing)))
	}
	slices.Sort(prices)
	prices = slices.Compact(prices)

	value := func(dst *Builder, price uint64) *Builder {
		*dst = Builder{}
		return dst.MustStoreUInt(price&0xffff, 16).MustStoreUInt(price, 64).MustStoreSlice(make([]byte, 32), 256)
	}
	base, err := NewAugDict(keyBits, bulkSumAugmentation{})
	if err != nil {
		b.Fatal(err)
	}
	var scratch Builder
	for _, price := range prices {
		if _, err = base.SetBuilderByUintKeyWithMode(price, value(&scratch, price), DictSetModeSet); err != nil {
			b.Fatal(err)
		}
	}
	wrapped := base.AsCell()
	loaded, err := wrapped.MustBeginParse().LoadAugDict(keyBits, bulkSumAugmentation{}, false)
	if err != nil {
		b.Fatal(err)
	}

	// Every fourth touched level is deleted, every eighth is new.
	type level struct {
		price  uint64
		delete bool
	}
	start := rnd.Intn(len(prices) - 2*batch)
	levels := make([]level, 0, batch)
	for i := 0; len(levels) < batch; i++ {
		price := prices[start+i]
		switch i % 8 {
		case 0:
			levels = append(levels, level{price: price, delete: true})
		case 4:
			levels = append(levels, level{price: price, delete: true})
		case 7:
			levels = append(levels, level{price: price + 1})
		default:
			levels = append(levels, level{price: price})
		}
	}
	levels = slices.CompactFunc(levels, func(a, b level) bool { return a.price == b.price })

	for _, parallelism := range []int{1, 8} {
		b.Run(fmt.Sprintf("multiset-p%d", parallelism), func(b *testing.B) {
			keys := make([]byte, 8*len(levels))
			values := make([]Builder, len(levels))
			updates := make([]DictBulkKV, len(levels))
			b.ReportAllocs()
			for b.Loop() {
				for i, l := range levels {
					key := keys[i*8 : i*8+8]
					binary.BigEndian.PutUint64(key, l.price)
					updates[i] = DictBulkKV{Key: key}
					if !l.delete {
						updates[i].Value = value(&values[i], l.price)
					}
				}
				dict := loaded.Copy()
				if err := dict.Multiset(updates, parallelism); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("passes-p%d", parallelism), func(b *testing.B) {
			keys := make([]byte, 8*len(levels))
			var builder Builder
			b.ReportAllocs()
			for b.Loop() {
				var deletes [][]byte
				var sets []AugmentedUintEntry
				for i, l := range levels {
					if l.delete {
						key := keys[i*8 : i*8+8]
						binary.BigEndian.PutUint64(key, l.price)
						deletes = append(deletes, key)
						continue
					}
					sets = append(sets, AugmentedUintEntry{Key: l.price, Value: value(&builder, l.price).EndCell()})
				}
				dict := loaded.Copy()
				if err := dict.DeleteManyByBytes(deletes, parallelism); err != nil {
					b.Fatal(err)
				}
				if err := dict.SetManyByUint(sets, parallelism); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Wide batches fork the fresh-subtree build and the move-down of an old node
// whose label outlives the batch prefix; both must match the sequential result.
func TestAugmentedMultisetParallelShapes(t *testing.T) {
	const keyBits = 64
	rnd := rand.New(rand.NewSource(2026111406))
	key := func(v uint64) []byte {
		return binary.BigEndian.AppendUint64(nil, v)
	}

	fresh := uniqueRawAugKeys(rnd, keyBits, 2000)
	empty := multisetSeedDict(t, keyBits, nil, false)
	for _, workers := range []int{1, 8} {
		assertMultisetMatches(t, fmt.Sprintf("build-p%d", workers), empty, keyBits,
			multisetSets(fresh, 1), multisetRandomOrder, workers)
	}

	// Every old key sits under one long label, the batch spans the whole key
	// space: the old root moves down beside a freshly built half, on either
	// side of the new fork.
	for _, half := range []struct {
		old, fresh uint64
	}{
		{old: 0x1234_5678_0000_0000, fresh: 0x8000_0000_0000_0000},
		{old: 0xf234_5678_0000_0000, fresh: 0},
	} {
		existing := make([][]byte, 600)
		for i := range existing {
			existing[i] = key(half.old + uint64(i)*7)
		}
		ops := multisetDeletes(existing[:200])
		ops = append(ops, multisetSets(existing[200:400], 2)...)
		for range 600 {
			ops = append(ops, multisetSets([][]byte{key(half.fresh + uint64(rnd.Int63n(1<<62)))}, 3)...)
		}
		slices.SortFunc(ops, func(a, b multisetOp) int { return bytes.Compare(a.key, b.key) })
		ops = slices.CompactFunc(ops, func(a, b multisetOp) bool { return bytes.Equal(a.key, b.key) })
		for _, loaded := range []bool{false, true} {
			base := multisetSeedDict(t, keyBits, existing, loaded)
			for _, workers := range []int{1, 2, 8} {
				assertMultisetMatches(t, fmt.Sprintf("move-down-%x-loaded-%v-p%d", half.old>>60, loaded, workers),
					base, keyBits, ops, multisetAscendingOrder, workers)
			}
		}
	}
}

// A dictionary holding a pruned subtree is malformed for writing wherever a
// write has to open it. Multiset must accept and reject exactly the batches
// the two bulk passes accept and reject, and agree with them when it accepts.
func TestAugmentedMultisetPrunedSubtreeParity(t *testing.T) {
	const keyBits = 16
	rnd := rand.New(rand.NewSource(2026111407))
	accepted, rejected := 0, 0
	for round := 0; round < 300; round++ {
		existing := uniqueRawAugKeys(rnd, keyBits, 8+rnd.Intn(56))
		resident := multisetSeedDict(t, keyBits, existing, false)
		root := pruneRandomAugSubtree(t, resident.RootCell(), keyBits, rnd)
		ops := randomMultisetOps(rnd, keyBits, existing, 1+rnd.Intn(12))

		multiset := root.AsAugDict(keyBits, bulkSumAugmentation{})
		multisetErr := multiset.Multiset(multisetUpdates(ops))

		var sets []AugmentedBytesEntry
		var deletes [][]byte
		for _, op := range ops {
			if op.value == nil {
				deletes = append(deletes, op.key)
				continue
			}
			sets = append(sets, AugmentedBytesEntry{Key: op.key, Value: op.value})
		}
		passes := root.AsAugDict(keyBits, bulkSumAugmentation{})
		passesErr := passes.DeleteManyByBytes(deletes)
		if passesErr == nil {
			passesErr = passes.SetManyByBytes(sets)
		}

		if (multisetErr == nil) != (passesErr == nil) {
			t.Fatalf("round %d: Multiset error %v, bulk passes error %v", round, multisetErr, passesErr)
		}
		if multisetErr != nil {
			rejected++
			continue
		}
		accepted++
		if multiset.IsEmpty() != passes.IsEmpty() ||
			!multiset.IsEmpty() && multiset.RootCell().HashKey() != passes.RootCell().HashKey() {
			t.Fatalf("round %d: Multiset and bulk passes built different roots", round)
		}
	}
	if accepted == 0 || rejected == 0 {
		t.Fatalf("pruned rounds: %d accepted, %d rejected; both outcomes must be exercised", accepted, rejected)
	}
}

// pruneRandomAugSubtree replaces one random non-root node of the tree by its
// pruned twin and rebuilds the path above it.
func pruneRandomAugSubtree(t *testing.T, root *Cell, keyBits uint, rnd *rand.Rand) *Cell {
	t.Helper()

	var walk func(c *Cell, remaining uint) *Cell
	walk = func(c *Cell, remaining uint) *Cell {
		node, err := parseFixedDictNode(c, remaining)
		if err != nil {
			t.Fatal(err)
		}
		if node.isLeaf(remaining) {
			return prunedTwinForTest(t, c)
		}
		bit := rnd.Intn(2)
		child, err := node.ref(bit)
		if err != nil {
			t.Fatal(err)
		}
		childRemaining := node.nextKeyBits(remaining)
		replaced := prunedTwinForTest(t, child)
		if rnd.Intn(3) != 0 {
			replaced = walk(child, childRemaining)
		}
		b := c.ToBuilder()
		b.refs[bit] = replaced
		return b.EndCell()
	}

	node, err := parseFixedDictNode(root, keyBits)
	if err != nil {
		t.Fatal(err)
	}
	if node.isLeaf(keyBits) {
		return root
	}
	return walk(root, keyBits)
}
