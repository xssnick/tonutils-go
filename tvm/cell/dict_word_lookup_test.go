package cell

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"math/rand"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
)

// wordLookupRand is the randomness the differential trees are built from:
// math/rand in the randomized tests, the fuzzer's bytes in the fuzz target.
type wordLookupRand interface {
	Intn(n int) int
	Uint64() uint64
}

// wordLookupBytes draws decisions from fuzz input. Exhausted input reads as
// zero, which keeps every generated tree finite.
type wordLookupBytes struct {
	data []byte
}

func (b *wordLookupBytes) next() byte {
	if len(b.data) == 0 {
		return 0
	}
	v := b.data[0]
	b.data = b.data[1:]
	return v
}

func (b *wordLookupBytes) Intn(n int) int {
	v := int(b.next())
	if n > 256 {
		v = v<<8 | int(b.next())
	}
	return v % n
}

func (b *wordLookupBytes) Uint64() uint64 {
	var v uint64
	for i := 0; i < 8; i++ {
		v = v<<8 | uint64(b.next())
	}
	return v
}

var errWordLookupMissing = errors.New("word lookup test: cell is not stored")

var wordLookupSentinels = []error{
	ErrNoSuchKeyInDict,
	ErrInvalidDictForkNode,
	ErrLabelExceedsKeyBits,
	ErrDictHasSpecialCells,
	ErrLazyRefNotFound,
	ErrLazyRefMismatch,
	ErrTooBigValue,
	errWordLookupMissing,
}

// wordLookupLoader serves lazy placeholders the way a cell DB does and counts
// loads, so the walks are compared on dereferences too.
type wordLookupLoader struct {
	mu    sync.Mutex
	cells map[Hash]*Cell
	loads int
}

func (l *wordLookupLoader) load(hash Hash) (*Cell, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.loads++
	c, ok := l.cells[hash]
	if !ok {
		return nil, errWordLookupMissing
	}
	return c, nil
}

func (l *wordLookupLoader) loadCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.loads
}

func (l *wordLookupLoader) store(c *Cell) {
	l.mu.Lock()
	l.cells[c.HashKey()] = c
	l.mu.Unlock()
}

// storeDecoded registers c and its ordinary descendants as decoded DB cells
// whose references are lazy placeholders again. Special, traced and virtual
// cells are left out, so reaching them through the loader fails.
func (l *wordLookupLoader) storeDecoded(c *Cell) {
	if c.IsSpecial() || c.meta != nil {
		return
	}

	l.store(cellWithLazyRefsFromCell(c, l.load))
	for _, ref := range c.rawRefs() {
		l.storeDecoded(ref)
	}
}

// wordLookupResolver resolves library cells to the node they stand for and
// rejects every other special cell.
type wordLookupResolver struct {
	mu    sync.Mutex
	cells map[Hash]*Cell
}

func (r *wordLookupResolver) ResolveDictNodeCell(c *Cell) (*Cell, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	target, ok := r.cells[c.HashKey()]
	if !ok {
		return nil, errWordLookupMissing
	}
	return target, nil
}

// wordLookupTree builds dictionaries with randomly chosen, possibly
// non-canonical label encodings and optional node mutations covering every
// node kind the word walk hands over: malformed labels and forks, special,
// lazy, decoded-with-lazy-refs, traced and virtualized cells.
type wordLookupTree struct {
	rnd   wordLookupRand
	keySz uint
	// forkBits bounds the payload stored after fork labels, as augmented
	// forks carry their extra there.
	forkBits int
	// mutate mutates a node with chance 1/mutate; zero disables mutations.
	mutate int

	loader     *wordLookupLoader
	resolver   *wordLookupResolver
	trace      *Trace
	traceLoads atomic.Int64
}

func newWordLookupTree(rnd wordLookupRand, keySz uint, forkBits, mutate int) *wordLookupTree {
	g := &wordLookupTree{
		rnd:      rnd,
		keySz:    keySz,
		forkBits: forkBits,
		mutate:   mutate,
		loader:   &wordLookupLoader{cells: map[Hash]*Cell{}},
		resolver: &wordLookupResolver{cells: map[Hash]*Cell{}},
	}
	g.trace = NewTrace(TraceHooks{OnLoad: func(*Cell) { g.traceLoads.Add(1) }})
	return g
}

// keys returns up to n distinct keys, either uniform or clustered under a
// shared prefix so that the trie gets long labels.
func (g *wordLookupTree) keys(n int) []uint64 {
	if g.keySz < 16 {
		n = min(n, 1<<g.keySz)
	}

	base := g.rnd.Uint64() >> (64 - g.keySz)
	clustered := g.rnd.Intn(2) == 0
	seen := make(map[uint64]struct{}, n)
	keys := make([]uint64, 0, n)
	for attempts := 0; len(keys) < n && attempts < 4*n; attempts++ {
		key := g.rnd.Uint64() >> (64 - g.keySz)
		if clustered {
			key = base&^0xFFF | key&0xFFF
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys
}

// lookups returns the keys plus near misses that diverge from a present key
// at a random bit, and a few random keys.
func (g *wordLookupTree) lookups(keys []uint64, extra int) []uint64 {
	out := slices.Clone(keys)
	for i := 0; i < extra; i++ {
		key := g.rnd.Uint64() >> (64 - g.keySz)
		if len(keys) != 0 && g.rnd.Intn(2) == 0 {
			key = keys[g.rnd.Intn(len(keys))]
			if g.keySz != 0 {
				key ^= 1 << g.rnd.Intn(int(g.keySz))
			}
		}
		out = append(out, key)
	}
	return out
}

func (g *wordLookupTree) root(keys []uint64) *Cell {
	if len(keys) == 0 {
		return nil
	}

	aligned := make([]uint64, len(keys))
	for i, key := range keys {
		aligned[i] = key << (64 - g.keySz)
	}
	slices.Sort(aligned)
	return g.build(aligned, 0)
}

// build stores the trie of left-aligned sorted keys below bit pos.
func (g *wordLookupTree) build(keys []uint64, pos uint) *Cell {
	remaining := g.keySz - pos
	labelLen := remaining
	if len(keys) > 1 {
		labelLen = uint(bits.LeadingZeros64((keys[0] ^ keys[len(keys)-1]) << pos))
	}

	b := BeginCell()
	g.storeLabel(b, keys[0]<<pos, labelLen, remaining)
	if len(keys) == 1 {
		g.storeRandomBits(b, uint(g.rnd.Intn(97)))
		for i := g.rnd.Intn(3); i > 0; i-- {
			b.MustStoreRef(g.valueRef())
		}
		return g.mutateNode(b.EndCell(), remaining)
	}

	split := pos + labelLen
	at, _ := slices.BinarySearchFunc(keys, true, func(key uint64, _ bool) int {
		if key<<split>>63 == 0 {
			return -1
		}
		return 1
	})
	left := g.build(keys[:at], split+1)
	right := g.build(keys[at:], split+1)
	if g.forkBits > 0 {
		g.storeRandomBits(b, uint(g.rnd.Intn(g.forkBits+1)))
	}
	b.MustStoreRef(left).MustStoreRef(right)
	return g.mutateNode(b.EndCell(), remaining)
}

// storeLabel stores the labelLen leading bits of label in a randomly chosen
// valid encoding: canonical, hml_short, hml_long or hml_same.
func (g *wordLookupTree) storeLabel(b *Builder, label uint64, labelLen, remaining uint) {
	lenBits := uint(bits.Len(remaining))
	value := label >> (64 - labelLen)
	same := labelLen == 0 || value == 0 || value == ^uint64(0)>>(64-labelLen)

	choice := g.rnd.Intn(4)
	if choice == 3 && !same {
		choice = 1 + g.rnd.Intn(2)
	}

	switch choice {
	case 0:
		if err := storeDictLabel(b, BeginCell().MustStoreUInt(value, labelLen).ToSlice(), remaining); err != nil {
			panic(err)
		}
	case 1:
		b.MustStoreUInt(0, 1)
		if err := b.StoreSameBit(true, labelLen); err != nil {
			panic(err)
		}
		b.MustStoreUInt(0, 1).MustStoreUInt(value, labelLen)
	case 2:
		b.MustStoreUInt(0b10, 2).MustStoreUInt(uint64(labelLen), lenBits).MustStoreUInt(value, labelLen)
	default:
		bit := value & 1
		if labelLen == 0 {
			bit = uint64(g.rnd.Intn(2))
		}
		b.MustStoreUInt(0b11, 2).MustStoreUInt(bit, 1).MustStoreUInt(uint64(labelLen), lenBits)
	}
}

func (g *wordLookupTree) storeRandomBits(b *Builder, n uint) {
	for n > 0 {
		chunk := min(n, 64)
		b.MustStoreUInt(g.rnd.Uint64()>>(64-chunk), chunk)
		n -= chunk
	}
}

// valueRef is a leaf value reference. With mutations enabled it is sometimes
// a pruned branch, which lifts the leaf and its ancestors to level 1 so that
// virtualized views of them reach the walks.
func (g *wordLookupTree) valueRef() *Cell {
	if g.mutate == 0 || g.rnd.Intn(4) != 0 {
		return g.smallCell()
	}

	pruned, err := CreatePrunedBranch(BeginCell().MustStoreUInt(1, 1).MustStoreRef(g.smallCell()).EndCell(), 1, 0)
	if err != nil {
		panic(err)
	}
	return pruned
}

func (g *wordLookupTree) smallCell() *Cell {
	return BeginCell().MustStoreUInt(uint64(g.rnd.Intn(256)), 8).EndCell()
}

func wordLookupCell(data []byte, size uint, refs []*Cell) *Cell {
	b := BeginCell().MustStoreSlice(data, size)
	for _, ref := range refs {
		b.MustStoreRef(ref)
	}
	return b.EndCell()
}

func (g *wordLookupTree) mutateNode(c *Cell, remaining uint) *Cell {
	if g.mutate == 0 || g.rnd.Intn(g.mutate) != 0 {
		return c
	}

	size := c.BitsSize()
	refs := slices.Clone(c.rawRefs())
	switch g.rnd.Intn(14) {
	case 0:
		if size == 0 {
			return c
		}
		b := c.ToBuilder()
		i := uint(g.rnd.Intn(int(size)))
		b.data[i/8] ^= 0x80 >> (i % 8)
		return b.EndCell()
	case 1:
		return wordLookupCell(c.data, uint(g.rnd.Intn(int(size)+1)), refs)
	case 2:
		b := c.ToBuilder()
		g.storeRandomBits(b, min(uint(1+g.rnd.Intn(16)), 1023-size))
		return b.EndCell()
	case 3:
		if len(refs) == 0 {
			return c
		}
		return wordLookupCell(c.data, size, refs[:len(refs)-1])
	case 4:
		if len(refs) == 4 {
			return c
		}
		return wordLookupCell(c.data, size, append(refs, g.smallCell()))
	case 5:
		return g.oversizedLabel(remaining, refs)
	case 6:
		pruned, err := CreatePrunedBranch(c, 1, 0)
		if err != nil {
			panic(err)
		}
		return pruned
	case 7:
		lib, err := BeginCell().MustStoreUInt(uint64(LibraryCellType), 8).MustStoreSlice(c.Hash(), 256).EndCellSpecial(true)
		if err != nil {
			panic(err)
		}
		g.resolver.mu.Lock()
		g.resolver.cells[lib.HashKey()] = c
		g.resolver.mu.Unlock()
		return lib
	case 8, 9, 10:
		// A lazy placeholder resolving to the resident node, to its decoded
		// form with lazy references, or to nothing.
		switch g.rnd.Intn(3) {
		case 0:
			g.loader.store(c)
		case 1:
			g.loader.storeDecoded(c)
		}
		lazy, err := createLazyPrunedRef(lazyRefFromCell(c), g.loader.load)
		if err != nil {
			panic(err)
		}
		return lazy
	case 11:
		for _, ref := range refs {
			g.loader.storeDecoded(ref)
		}
		return cellWithLazyRefsFromCell(c, g.loader.load)
	case 12:
		return c.WithTrace(g.trace)
	default:
		if c.Level() > 0 {
			return c.Virtualize(0)
		}
		b := BeginCell()
		g.storeRandomBits(b, uint(g.rnd.Intn(80)))
		for _, ref := range refs {
			b.MustStoreRef(ref)
		}
		return b.EndCell()
	}
}

// oversizedLabel builds a node whose label claims more bits than remain.
func (g *wordLookupTree) oversizedLabel(remaining uint, refs []*Cell) *Cell {
	lenBits := uint(bits.Len(remaining))
	maxLen := uint(1)<<lenBits - 1

	b := BeginCell()
	switch {
	case maxLen <= remaining || g.rnd.Intn(3) == 0:
		b.MustStoreUInt(0, 1)
		if err := b.StoreSameBit(true, remaining+1); err != nil {
			panic(err)
		}
		b.MustStoreUInt(0, 1)
	case g.rnd.Intn(2) == 0:
		labelLen := remaining + 1 + uint(g.rnd.Intn(int(maxLen-remaining)))
		b.MustStoreUInt(0b10, 2).MustStoreUInt(uint64(labelLen), lenBits)
	default:
		labelLen := remaining + 1 + uint(g.rnd.Intn(int(maxLen-remaining)))
		b.MustStoreUInt(0b11, 2).MustStoreUInt(uint64(g.rnd.Intn(2)), 1).MustStoreUInt(uint64(labelLen), lenBits)
	}
	g.storeRandomBits(b, uint(g.rnd.Intn(64)))
	for _, ref := range refs {
		b.MustStoreRef(ref)
	}
	return b.EndCell()
}

// randomNode builds an arbitrary cell tree, mostly not a dictionary at all.
func (g *wordLookupTree) randomNode(depth int) *Cell {
	b := BeginCell()
	g.storeRandomBits(b, uint(g.rnd.Intn(80)))
	if depth > 0 {
		for i := g.rnd.Intn(5); i > 0; i-- {
			b.MustStoreRef(g.randomNode(depth - 1))
		}
	}
	return g.mutateNode(b.EndCell(), uint(g.rnd.Intn(int(g.keySz)+1)))
}

type wordLookupResult struct {
	value Slice
	err   error
	panic any
}

func wordLookupCall(fn func(*Slice) error) (res wordLookupResult) {
	defer func() {
		res.panic = recover()
	}()

	res.err = fn(&res.value)
	return res
}

// sameWordLookupValue compares result views. A walk through a virtualized
// node allocates a fresh view of each child, so two views of one raw cell at
// one level are the same result.
func sameWordLookupValue(a, b Slice) bool {
	if a.cell != b.cell && a.cell != nil && b.cell != nil &&
		a.cell.IsVirtualized() && b.cell.IsVirtualized() &&
		a.cell.rawCell() == b.cell.rawCell() && a.cell.meta.viewLevel == b.cell.meta.viewLevel {
		b.cell = a.cell
	}
	return a == b
}

func sameWordLookupResult(a, b wordLookupResult) bool {
	if fmt.Sprint(a.panic) != fmt.Sprint(b.panic) || !sameWordLookupValue(a.value, b.value) {
		return false
	}
	if a.err == nil || b.err == nil {
		return a.err == nil && b.err == nil
	}
	if a.err.Error() != b.err.Error() {
		return false
	}
	for _, target := range wordLookupSentinels {
		if errors.Is(a.err, target) != errors.Is(b.err, target) {
			return false
		}
	}
	return true
}

// genericWordLookup is the reference: the generic walk with the key rendered
// by the Builder path of the uint lookups.
func genericWordLookup(root *Cell, trace *Trace, keySz uint, key uint64, walk dictWalk, value *Slice) error {
	if root == nil {
		return ErrNoSuchKeyInDict
	}

	var keyBuilder Builder
	if err := initUintKeyBuilder(key, keySz, &keyBuilder); err != nil {
		return err
	}
	keyCell := Cell{data: keyBuilder.data[:keyBuilder.usedBytes()], bitsSz: uint16(keyBuilder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return findKeyGenericInto(root, CombineTraces(root.Trace(), trace), &keySlice, value, walk)
}

type wordLookupCase struct {
	name string
	word func(*Slice) error
	ref  func(*Slice) error
}

// checkWordLookup runs every lookup entry point for key and compares it with
// the generic walk: value view, error text and sentinels, panics, lazy loads
// and trace notifications.
func checkWordLookup(tb testing.TB, g *wordLookupTree, root *Cell, key uint64) {
	tb.Helper()

	keySz := g.keySz
	generic := func(trace *Trace, walk dictWalk) func(*Slice) error {
		return func(value *Slice) error {
			return genericWordLookup(root, trace, keySz, key, walk, value)
		}
	}

	keyCell := BeginCell().MustStoreUInt(key, keySz).EndCell()
	prefixBits := uint(g.rnd.Intn(9))
	prefixed := BeginCell().MustStoreUInt(0, prefixBits).MustStoreUInt(key, keySz).MustStoreUInt(1, 1).EndCell()
	var keyBytes [8]byte
	binary.BigEndian.PutUint64(keyBytes[:], key<<(64-keySz))

	plain := root.AsDict(keySz)
	traced := root.AsDictWithTrace(keySz, g.trace)
	aug := root.AsAugDict(keySz, testMetricAugmentation{})
	cases := []wordLookupCase{
		{name: "uint", word: func(v *Slice) error { return plain.LoadValueByUintKeyInto(key, v) }, ref: generic(nil, dictWalk{})},
		{name: "int", word: func(v *Slice) error {
			return plain.LoadValueByIntKeyInto(new(big.Int).SetUint64(key), v)
		}, ref: generic(nil, dictWalk{})},
		{name: "cell", word: func(v *Slice) error { return plain.LoadValueInto(keyCell, v) }, ref: generic(nil, dictWalk{})},
		{name: "bytes", word: func(v *Slice) error { return plain.LoadValueByBytesKeyInto(keyBytes[:], v) }, ref: generic(nil, dictWalk{})},
		{name: "slice", word: func(v *Slice) error {
			keySlice := prefixed.MustBeginParse()
			keySlice.MustLoadUInt(prefixBits)
			return plain.LoadValueBySliceKeyInto(keySlice, v)
		}, ref: generic(nil, dictWalk{})},
		{name: "resolver", word: func(v *Slice) error {
			value, err := plain.LoadValueWithResolver(keyCell, g.resolver)
			if err != nil {
				return err
			}
			*v = *value
			return nil
		}, ref: generic(nil, dictWalk{resolver: g.resolver})},
		{name: "traced", word: func(v *Slice) error { return traced.LoadValueByUintKeyInto(key, v) }, ref: generic(g.trace, dictWalk{})},
		{name: "lenient", word: func(v *Slice) error {
			keySlice := keyCell.MustBeginParse()
			d := Dictionary{keySz: keySz, root: root}
			return d.findKeySliceInto(keySlice, v, dictWalk{lenient: true})
		}, ref: generic(nil, dictWalk{lenient: true})},
		{name: "aug-uint", word: func(v *Slice) error { return aug.LoadValueByUintKeyInto(key, v) }, ref: func(v *Slice) error {
			var valueExtra Slice
			if err := genericWordLookup(root, nil, keySz, key, dictWalk{lenient: true}, &valueExtra); err != nil {
				return err
			}
			return aug.decomposeValueExtraInto(&valueExtra, v, nil)
		}},
		{name: "aug-extra", word: func(v *Slice) error {
			var value Slice
			return aug.LoadValueExtraByUintKeyInto(key, &value, v)
		}, ref: func(v *Slice) error {
			var valueExtra, value Slice
			if err := genericWordLookup(root, nil, keySz, key, dictWalk{lenient: true}, &valueExtra); err != nil {
				return err
			}
			return aug.decomposeValueExtraInto(&valueExtra, &value, v)
		}},
	}

	for _, c := range cases {
		loads, traceLoads := g.loader.loadCount(), g.traceLoads.Load()
		got := wordLookupCall(c.word)
		wordLoads, wordTraceLoads := g.loader.loadCount()-loads, g.traceLoads.Load()-traceLoads

		loads, traceLoads = g.loader.loadCount(), g.traceLoads.Load()
		want := wordLookupCall(c.ref)
		refLoads, refTraceLoads := g.loader.loadCount()-loads, g.traceLoads.Load()-traceLoads

		if !sameWordLookupResult(got, want) || wordLoads != refLoads || wordTraceLoads != refTraceLoads {
			tb.Fatalf("%s lookup of %d-bit key %#x diverges:\nword:    value=%+v err=%v panic=%v loads=%d traced=%d\ngeneric: value=%+v err=%v panic=%v loads=%d traced=%d",
				c.name, keySz, key,
				got.value, got.err, got.panic, wordLoads, wordTraceLoads,
				want.value, want.err, want.panic, refLoads, refTraceLoads)
		}
	}
}

func TestDictWordLookupMatchesGenericWalk(t *testing.T) {
	rnd := rand.New(rand.NewSource(20261114))
	keySizes := []uint{0, 1, 2, 3, 5, 7, 8, 9, 15, 16, 17, 31, 32, 33, 47, 48, 56, 62, 63, 64}
	mutations := []int{0, 0, 3, 8, 32}

	for iter := 0; iter < 800; iter++ {
		keySz := keySizes[iter%len(keySizes)]
		g := newWordLookupTree(rnd, keySz, rnd.Intn(2)*40, mutations[rnd.Intn(len(mutations))])
		keys := g.keys(rnd.Intn(96))

		var root *Cell
		switch rnd.Intn(8) {
		case 0:
			root = g.randomNode(4)
		case 1:
			// The whole tree as decoded DB cells under a lazy root.
			root = g.root(keys)
			if root != nil && !root.IsSpecial() && root.meta == nil {
				g.loader.storeDecoded(root)
				root = cellWithLazyRefsFromCell(root, g.loader.load)
			}
		case 2:
			// A virtualized root, as proofs present one.
			root = g.root(keys)
			if root != nil && root.Level() > 0 {
				root = root.Virtualize(0)
			}
		default:
			root = g.root(keys)
		}

		for _, key := range g.lookups(keys, 24) {
			checkWordLookup(t, g, root, key)
		}
	}
}

// TestDictWordLookupLargeTrees covers deep tries of the order book's 64-bit
// keys, canonical and with random label encodings, plain and with fork extras.
func TestDictWordLookupLargeTrees(t *testing.T) {
	rnd := rand.New(rand.NewSource(2026111402))
	for _, forkBits := range []int{0, 32} {
		g := newWordLookupTree(rnd, 64, forkBits, 0)
		keys := g.keys(4096)
		root := g.root(keys)
		for _, key := range g.lookups(keys, 1024) {
			checkWordLookup(t, g, root, key)
		}
	}

	dict := NewDict(64)
	aug, err := NewAugDict(64, testMetricAugmentation{})
	if err != nil {
		t.Fatal(err)
	}
	g := newWordLookupTree(rnd, 64, 0, 0)
	keys := g.keys(4096)
	for i, key := range keys {
		// testMetricAugmentation sums value widths in 16 bits.
		value := BeginCell().MustStoreUInt(uint64(i)&0xFF, 8)
		if err = dict.SetBuilderByUintKey(key, value); err != nil {
			t.Fatal(err)
		}
		if err = aug.Set(BeginCell().MustStoreUInt(key, 64).EndCell(), value.EndCell()); err != nil {
			t.Fatal(err)
		}
	}
	for _, root := range []*Cell{dict.AsCell(), aug.root} {
		for _, key := range g.lookups(keys, 1024) {
			checkWordLookup(t, g, root, key)
		}
	}
}

// TestDictWordLookupEdgeNodes pins hand-built nodes on both sides of every
// bound the word walk checks.
func TestDictWordLookupEdgeNodes(t *testing.T) {
	leaf := func(b *Builder) *Cell { return b.EndCell() }
	fork := func(b *Builder, refs int) *Cell {
		for i := 0; i < refs; i++ {
			b.MustStoreRef(BeginCell().MustStoreUInt(0, 2).EndCell())
		}
		return b.EndCell()
	}
	short := func(labelLen uint, label uint64) *Builder {
		b := BeginCell().MustStoreUInt(0, 1)
		if err := b.StoreSameBit(true, labelLen); err != nil {
			t.Fatal(err)
		}
		return b.MustStoreUInt(0, 1).MustStoreUInt(label, labelLen)
	}

	cases := []struct {
		name  string
		keySz uint
		root  *Cell
	}{
		{name: "empty cell", keySz: 8, root: leaf(BeginCell())},
		{name: "one bit", keySz: 8, root: leaf(BeginCell().MustStoreUInt(0, 1))},
		{name: "short unterminated", keySz: 8, root: leaf(BeginCell().MustStoreUInt(0b0111, 4))},
		{name: "short 62 of 64", keySz: 64, root: leaf(short(62, 0x2AAAAAAAAAAAAAAA))},
		{name: "short 63 of 64", keySz: 64, root: leaf(short(63, 0x2AAAAAAAAAAAAAAA))},
		{name: "short 64 of 64", keySz: 64, root: leaf(short(64, 0xAAAAAAAAAAAAAAAA))},
		// The unary run of a 64-bit label fills the first data word, so a
		// misread length would turn this leaf into a lenient fork.
		{name: "short 64 of 64 with refs", keySz: 64, root: fork(short(64, 0), 2)},
		{name: "short 63 of 64 with refs", keySz: 64, root: fork(short(63, 0), 2)},
		{name: "short 9 of 8", keySz: 8, root: leaf(short(9, 0xAA))},
		{name: "short label cut", keySz: 8, root: leaf(BeginCell().MustStoreUInt(0b0111_0_10, 7))},
		{name: "long 65 of 64", keySz: 64, root: leaf(BeginCell().MustStoreUInt(0b10, 2).MustStoreUInt(65, 7).MustStoreUInt(0, 64).MustStoreUInt(0, 1))},
		{name: "long length cut", keySz: 64, root: leaf(BeginCell().MustStoreUInt(0b10, 2).MustStoreUInt(5, 4))},
		{name: "long label cut", keySz: 64, root: leaf(BeginCell().MustStoreUInt(0b10, 2).MustStoreUInt(64, 7).MustStoreUInt(0, 63))},
		{name: "long label over word", keySz: 64, root: leaf(BeginCell().MustStoreUInt(0b10, 2).MustStoreUInt(64, 7).MustStoreUInt(0xAAAAAAAAAAAAAAAA, 64).MustStoreUInt(7, 3))},
		{name: "same 65 of 64", keySz: 64, root: leaf(BeginCell().MustStoreUInt(0b111, 3).MustStoreUInt(65, 7))},
		{name: "same length cut", keySz: 64, root: leaf(BeginCell().MustStoreUInt(0b110, 3).MustStoreUInt(1, 6))},
		{name: "same ones", keySz: 64, root: leaf(BeginCell().MustStoreUInt(0b111, 3).MustStoreUInt(64, 7).MustStoreUInt(5, 3))},
		{name: "zero-bit key leaf", keySz: 0, root: leaf(BeginCell().MustStoreUInt(0, 2).MustStoreUInt(3, 2))},
		{name: "fork no refs", keySz: 8, root: fork(BeginCell().MustStoreUInt(0, 2), 0)},
		{name: "fork one ref", keySz: 8, root: fork(BeginCell().MustStoreUInt(0, 2), 1)},
		{name: "fork three refs", keySz: 8, root: fork(BeginCell().MustStoreUInt(0, 2), 3)},
		{name: "fork with payload", keySz: 8, root: fork(BeginCell().MustStoreUInt(0, 2).MustStoreUInt(5, 3), 2)},
		{name: "fork leaf at wrong depth", keySz: 2, root: fork(BeginCell().MustStoreUInt(0, 2), 2)},
		{name: "fork label mismatch with payload", keySz: 8, root: fork(short(1, 1).MustStoreUInt(5, 3), 2)},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newWordLookupTree(rand.New(rand.NewSource(int64(len(c.name)))), c.keySz, 0, 0)
			keys := []uint64{0, 1, 2, 0x55, 0xAA}
			if c.keySz < 64 {
				keys = append(keys, 1<<c.keySz-1)
			} else {
				keys = append(keys, 0xAAAAAAAAAAAAAAAA, 0x5555555555555555, ^uint64(0), 0x2AAAAAAAAAAAAAAA<<1)
			}
			for _, key := range keys {
				if c.keySz < 64 {
					key &= 1<<c.keySz - 1
				}
				checkWordLookup(t, g, c.root, key)
			}
		})
	}
}

// TestDictDataWord compares the word read with a bit-by-bit read at every
// offset of short and long data, aligned and unaligned.
func TestDictDataWord(t *testing.T) {
	rnd := rand.New(rand.NewSource(2026111404))
	for size := 0; size <= 18; size++ {
		data := make([]byte, size)
		for i := range data {
			data[i] = byte(rnd.Intn(256))
		}

		for bit := uint(0); bit <= uint(size)*8; bit++ {
			var want uint64
			for j := uint(0); j < 64; j++ {
				if at := bit + j; at < uint(size)*8 && data[at/8]&(0x80>>(at%8)) != 0 {
					want |= 1 << (63 - j)
				}
			}
			if got := dictDataWord(data, bit); got != want {
				t.Fatalf("data %x bit %d: got %016x, want %016x", data, bit, got, want)
			}
		}
	}
}

// TestDictWordLookupConcurrentReaders runs the word walk from many goroutines
// over one tree mixing resident, decoded-with-lazy-refs and traced nodes.
func TestDictWordLookupConcurrentReaders(t *testing.T) {
	rnd := rand.New(rand.NewSource(2026111403))
	g := newWordLookupTree(rnd, 64, 16, 6)
	keys := g.keys(2048)
	root := g.root(keys)
	lookups := g.lookups(keys, 512)

	type expected struct {
		value Slice
		err   error
	}
	want := make([]expected, len(lookups))
	for i, key := range lookups {
		want[i].err = genericWordLookup(root, nil, 64, key, dictWalk{lenient: true}, &want[i].value)
	}

	const readers = 8
	var wg sync.WaitGroup
	errs := make(chan error, readers)
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func(offset int) {
			defer wg.Done()

			d := Dictionary{keySz: 64, root: root}
			for n := 0; n < len(lookups); n++ {
				i := (n + offset*97) % len(lookups)
				var value Slice
				var keyBytes [8]byte
				binary.BigEndian.PutUint64(keyBytes[:], lookups[i])
				keyCell := Cell{data: keyBytes[:], bitsSz: 64}
				keySlice := Slice{cell: &keyCell, bitEnd: 64}
				err := d.findKeySliceInto(&keySlice, &value, dictWalk{lenient: true})
				if !sameWordLookupValue(value, want[i].value) || fmt.Sprint(err) != fmt.Sprint(want[i].err) {
					errs <- fmt.Errorf("key %#x: value=%+v err=%v, want value=%+v err=%v", lookups[i], value, err, want[i].value, want[i].err)
					return
				}
			}
		}(r)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// FuzzDictWordLookup builds dictionaries and arbitrary cell trees from the
// input, with mutations of every node kind, and compares each lookup entry
// point with the generic walk.
func FuzzDictWordLookup(f *testing.F) {
	f.Add([]byte{64, 0, 0, 40, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
	f.Add([]byte{16, 1, 3, 90, 0xFF, 0x00, 0xAA, 0x55, 1, 2, 3, 4, 5, 6, 7, 8})
	f.Add([]byte{8, 0, 1, 7, 9, 9, 9, 9, 9, 9, 9, 9, 9, 9})
	f.Add([]byte{33, 1, 2, 30, 0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90})
	f.Add([]byte{0, 0, 0, 1})

	f.Fuzz(func(t *testing.T, data []byte) {
		src := &wordLookupBytes{data: data}
		keySz := uint(src.Intn(65))
		g := newWordLookupTree(src, keySz, src.Intn(2)*24, src.Intn(8))

		var root *Cell
		var keys []uint64
		if src.Intn(4) == 0 {
			root = g.randomNode(3)
		} else {
			keys = g.keys(src.Intn(48))
			root = g.root(keys)
		}

		for _, key := range g.lookups(keys, 8) {
			checkWordLookup(t, g, root, key)
		}
	})
}
