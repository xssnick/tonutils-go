package tvm

import (
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"math/rand"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	cellsliceop "github.com/xssnick/tonutils-go/tvm/op/cellslice"
	execop "github.com/xssnick/tonutils-go/tvm/op/exec"
	funcsop "github.com/xssnick/tonutils-go/tvm/op/funcs"
	stackop "github.com/xssnick/tonutils-go/tvm/op/stack"
	vmcore "github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

// A proof boundary is a pruned branch a validator reaches through a virtualized
// Merkle proof: content the collator left out. The reference raises VmVirtError
// the moment load_cell_slice_special meets one, and nothing in a transaction
// catches it, so the replay is abandoned as "proof incomplete". These tests pin
// that for the size walkers of a transaction, which used to count the boundary
// as a 288-bit leaf and carry on with a smaller message.

// proofBoundaryHidden is a subtree a proof can leave out: it has a child of its
// own, because a bare leaf is kept in a proof as is.
func proofBoundaryHidden(tag uint64) *cell.Cell {
	return cell.BeginCell().
		MustStoreUInt(0xB0DE, 16).
		MustStoreUInt(tag, 32).
		MustStoreRef(cell.BeginCell().MustStoreUInt(tag, 32).EndCell()).
		EndCell()
}

func proofBoundaryLeaf(tag uint64) *cell.Cell {
	return cell.BeginCell().MustStoreUInt(0x1EAF, 16).MustStoreUInt(tag, 32).EndCell()
}

// proofBoundaryVirtualize returns root as a validator sees it through a proof
// that covers everything except the subtrees rooted at hidden.
func proofBoundaryVirtualize(t testing.TB, root *cell.Cell, hidden ...*cell.Cell) *cell.Cell {
	t.Helper()

	skip := make(map[cell.Hash]struct{}, len(hidden))
	for _, h := range hidden {
		skip[h.HashKey()] = struct{}{}
	}

	builder := cell.NewMerkleProofBuilder(root)
	var touch func(c *cell.Cell)
	touch = func(c *cell.Cell) {
		if _, ok := skip[c.HashKey()]; ok {
			return
		}
		sl, err := c.BeginParse()
		if err != nil {
			t.Fatalf("touch proof cell: %v", err)
		}
		for sl.RefsNum() > 0 {
			ref, err := sl.LoadRefCell()
			if err != nil {
				t.Fatalf("load proof ref: %v", err)
			}
			touch(ref)
		}
	}
	touch(builder.Root())

	proof, err := builder.CreateProof()
	if err != nil {
		t.Fatalf("create proof: %v", err)
	}
	virtual, err := cell.UnwrapProofVirtualized(proof, root.Hash())
	if err != nil {
		t.Fatalf("virtualize proof: %v", err)
	}
	if virtual.HashKey() != root.HashKey() {
		t.Fatal("virtualized proof is a different tree")
	}

	// The fixture is only worth anything if exactly the hidden subtrees became
	// boundaries; a proof that kept one in full would test nothing.
	boundaries := 0
	seen := map[cell.Hash]struct{}{}
	var count func(c *cell.Cell)
	count = func(c *cell.Cell) {
		key := c.HashKey()
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		if transactionProofBoundary(c) {
			if _, ok := skip[key]; !ok {
				t.Fatalf("proof pruned %x, which was not asked for", key)
			}
			boundaries++
			return
		}
		for i := 0; i < int(c.RefsNum()); i++ {
			ref, err := c.PeekRef(i)
			if err != nil {
				t.Fatalf("peek virtual ref: %v", err)
			}
			count(ref)
		}
	}
	count(virtual)
	if boundaries != len(skip) {
		t.Fatalf("proof has %d boundaries, want %d", boundaries, len(skip))
	}
	return virtual
}

func assertProofBoundaryError(t testing.TB, err error) {
	t.Helper()

	if err == nil {
		t.Fatal("expected the virtualization error, got none")
	}
	if _, ok := vmerr.AsVirtualization(err); !ok {
		t.Fatalf("error = %v, want the virtualization error", err)
	}
	// This is the test a node applies to classify the failure.
	if code, ok := vmerr.ErrorCode(err); !ok || code != vmerr.CodeVirtualization {
		t.Fatalf("error code = %d (coded=%v), want %d", code, ok, vmerr.CodeVirtualization)
	}
}

func TestTransactionProofBoundaryPredicate(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	root := cell.BeginCell().MustStoreUInt(7, 8).MustStoreRef(hidden).MustStoreRef(proofBoundaryLeaf(2)).EndCell()
	virtual := proofBoundaryVirtualize(t, root, hidden)

	boundary, err := virtual.PeekRef(0)
	if err != nil {
		t.Fatal(err)
	}
	if !transactionProofBoundary(boundary) {
		t.Fatal("virtualized pruned branch is not reported as a proof boundary")
	}
	if transactionProofBoundary(virtual) {
		t.Fatal("virtualized ordinary cell is reported as a proof boundary")
	}
	kept, err := virtual.PeekRef(1)
	if err != nil {
		t.Fatal(err)
	}
	if transactionProofBoundary(kept) {
		t.Fatal("ordinary cell is reported as a proof boundary")
	}

	// The same pruned branch read without virtualization is content under a
	// Merkle cell, which the reference loads and counts.
	proof := mustUsageProofWithLoadedRoot(t, root)
	body, err := proof.PeekRef(0)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := body.PeekRef(0)
	if err != nil {
		t.Fatal(err)
	}
	if raw.GetType() != cell.PrunedCellType || raw.IsVirtualized() {
		t.Fatalf("fixture degenerated: type=%v virtualized=%v", raw.GetType(), raw.IsVirtualized())
	}
	if transactionProofBoundary(raw) {
		t.Fatal("pruned branch that is not virtualized is reported as a proof boundary")
	}
	if transactionProofBoundary(proof) {
		t.Fatal("Merkle proof cell is reported as a proof boundary")
	}
}

// The limited walk loads a cell before it counts it, exactly like
// CellStorageStat::add_used_storage: the cell that takes the count past the
// limit is still loaded, the one after it is not.
func TestTransactionMessageScanBoundaryFollowsReferenceLoadOrder(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	body := cell.BeginCell().
		MustStoreUInt(0xB0D1, 16).
		MustStoreRef(proofBoundaryLeaf(1)).
		MustStoreRef(proofBoundaryLeaf(2)).
		MustStoreRef(hidden).
		MustStoreRef(proofBoundaryLeaf(3)).
		EndCell()
	virtual := proofBoundaryVirtualize(t, body, hidden)
	inRef := transactionOutboundLayout{bodyInRef: true}

	full := transactionMessageScan{limit: transactionUsage{cells: math.MaxUint64, bits: math.MaxUint64}}
	fullStats, err := full.message(nil, body, inRef)
	if err != nil {
		t.Fatal(err)
	}
	if fullStats.usage.cells != 6 {
		t.Fatalf("full body has %d cells, want 6", fullStats.usage.cells)
	}

	for _, tc := range []struct {
		name     string
		limit    uint64
		boundary bool
		cells    uint64
	}{
		// body, leaf 1 and leaf 2 fit; the boundary is loaded next
		{name: "unlimited", limit: math.MaxUint64, boundary: true},
		{name: "boundary one past the limit", limit: 3, boundary: true},
		// leaf 2 takes the count to 3 > 2 and ends the walk before the boundary
		{name: "limit ends the walk first", limit: 2, cells: 3},
		{name: "limit ends the walk at the root", limit: 0, cells: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scan := transactionMessageScan{limit: transactionUsage{cells: tc.limit, bits: math.MaxUint64}}
			stats, err := scan.message(nil, virtual, inRef)
			if tc.boundary {
				assertProofBoundaryError(t, err)
				return
			}
			if err != nil {
				t.Fatalf("walk cut before the boundary failed: %v", err)
			}
			if stats.usage.cells != tc.cells {
				t.Fatalf("visited %d cells, want %d", stats.usage.cells, tc.cells)
			}
			if scan.boundary {
				t.Fatal("walk reports a boundary it never loaded")
			}
		})
	}

	// The same holds for the bit limit the reference applies since version 18.
	t.Run("bit limit ends the walk first", func(t *testing.T) {
		scan := transactionMessageScan{limit: transactionUsage{cells: math.MaxUint64, bits: uint64(body.BitsSize())}}
		if _, err := scan.message(nil, virtual, inRef); err != nil {
			t.Fatalf("walk cut before the boundary failed: %v", err)
		}
		if scan.usage.cells != 2 {
			t.Fatalf("visited %d cells, want 2", scan.usage.cells)
		}
	})

	// A deferring walk counts the boundary as the leaf it is stored as and
	// reports that it met one, leaving the verdict to the replay.
	t.Run("deferred", func(t *testing.T) {
		scan := transactionMessageScan{
			limit:         transactionUsage{cells: math.MaxUint64, bits: math.MaxUint64},
			deferBoundary: true,
		}
		stats, err := scan.message(nil, virtual, inRef)
		if err != nil {
			t.Fatal(err)
		}
		if !scan.boundary {
			t.Fatal("deferring walk did not record the boundary")
		}
		// body, three leaves and the boundary itself; its child is not there
		if stats.usage.cells != 5 {
			t.Fatalf("deferring walk counted %d cells, want 5", stats.usage.cells)
		}
	})

	// An inline body is not a cell the walk loads; its references are.
	t.Run("inline body", func(t *testing.T) {
		scan := transactionMessageScan{limit: transactionUsage{cells: math.MaxUint64, bits: math.MaxUint64}}
		_, err := scan.message(nil, virtual, transactionOutboundLayout{})
		assertProofBoundaryError(t, err)
	})
}

// After the limit ends the StateInit walk, the reference still starts the body
// walk, and that loads the body's first unseen cell before finding the count
// already over the limit.
func TestTransactionMessageScanLoadsOneCellPerPartPastTheLimit(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	init := &tlb.StateInit{
		Code: transactionTestCellChain(4),
		Data: cell.BeginCell().MustStoreUInt(0xDA7A, 16).EndCell(),
	}

	boundaryFirst := cell.BeginCell().MustStoreUInt(1, 8).MustStoreRef(hidden).MustStoreRef(proofBoundaryLeaf(1)).EndCell()
	boundarySecond := cell.BeginCell().MustStoreUInt(2, 8).MustStoreRef(proofBoundaryLeaf(1)).MustStoreRef(hidden).EndCell()

	// StateInit inline: its four code cells exceed the limit of two on the third.
	layout := transactionOutboundLayout{}
	limit := transactionUsage{cells: 2, bits: math.MaxUint64}

	scan := transactionMessageScan{limit: limit}
	_, err := scan.message(init, proofBoundaryVirtualize(t, boundaryFirst, hidden), layout)
	assertProofBoundaryError(t, err)

	scan = transactionMessageScan{limit: limit}
	stats, err := scan.message(init, proofBoundaryVirtualize(t, boundarySecond, hidden), layout)
	if err != nil {
		t.Fatalf("boundary behind the first body cell must not be loaded: %v", err)
	}
	// three code cells, then the one body cell the second walk loads
	if stats.usage.cells != 4 {
		t.Fatalf("visited %d cells, want 4", stats.usage.cells)
	}
}

func TestTransactionSendBoundaryCheck(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	body := cell.BeginCell().
		MustStoreUInt(0xB0D1, 16).
		MustStoreRef(proofBoundaryLeaf(1)).
		MustStoreRef(hidden).
		EndCell()
	virtual := proofBoundaryVirtualize(t, body, hidden)
	inRef := transactionOutboundLayout{bodyInRef: true}

	// body and the leaf fit under a limit of two, so the boundary is loaded
	assertProofBoundaryError(t, transactionSendBoundaryCheck(2, nil, virtual, nil, inRef))
	assertProofBoundaryError(t, transactionSendBoundaryCheck(math.MaxUint64, nil, virtual, nil, inRef))
	// the leaf ends the walk under a limit of one
	if err := transactionSendBoundaryCheck(1, nil, virtual, nil, inRef); err != nil {
		t.Fatalf("boundary behind the cell limit: %v", err)
	}
	// a full tree never fails, whatever the limit
	for _, limit := range []uint64{0, 1, 2, math.MaxUint64} {
		if err := transactionSendBoundaryCheck(limit, nil, body, nil, inRef); err != nil {
			t.Fatalf("full body under limit %d: %v", limit, err)
		}
	}

	// Below version 10 the extra-currency dictionary is the third part of the
	// size, walked after the body and counted root included.
	extraHidden := proofBoundaryHidden(2)
	extra := cell.BeginCell().MustStoreUInt(0xE, 4).MustStoreRef(proofBoundaryLeaf(7)).MustStoreRef(extraHidden).EndCell()
	virtualExtra := proofBoundaryVirtualize(t, extra, extraHidden)
	plainBody := cell.BeginCell().MustStoreUInt(0xB0D2, 16).MustStoreRef(proofBoundaryLeaf(9)).EndCell()

	assertProofBoundaryError(t, transactionSendBoundaryCheck(math.MaxUint64, nil, plainBody, virtualExtra, inRef))
	// body, its leaf, the dictionary root and its leaf: the boundary is fifth
	assertProofBoundaryError(t, transactionSendBoundaryCheck(4, nil, plainBody, virtualExtra, inRef))
	if err := transactionSendBoundaryCheck(3, nil, plainBody, virtualExtra, inRef); err != nil {
		t.Fatalf("extra-currency boundary behind the cell limit: %v", err)
	}
	// The body walk already ended over the limit; the dictionary walk loads
	// its root, which here is the boundary itself.
	boundaryRoot := proofBoundaryVirtualize(t, cell.BeginCell().MustStoreRef(extraHidden).EndCell(), extraHidden)
	extraIsBoundary, err := boundaryRoot.PeekRef(0)
	if err != nil {
		t.Fatal(err)
	}
	assertProofBoundaryError(t, transactionSendBoundaryCheck(0, nil, plainBody, extraIsBoundary, inRef))
}

func TestTransactionUsageCollectorBoundary(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	body := cell.BeginCell().
		MustStoreUInt(0xB0D1, 16).
		MustStoreRef(proofBoundaryLeaf(1)).
		MustStoreRef(hidden).
		EndCell()
	virtual := proofBoundaryVirtualize(t, body, hidden)

	want, err := newTransactionUsageCollector().addCell(body, false)
	if err != nil {
		t.Fatal(err)
	}
	if want.cells != 4 {
		t.Fatalf("full body has %d cells, want 4", want.cells)
	}

	_, err = newTransactionUsageCollector().addCell(virtual, false)
	assertProofBoundaryError(t, err)
	// with the root skipped the boundary is still a referenced cell
	_, err = newTransactionUsageCollector().addCell(virtual, true)
	assertProofBoundaryError(t, err)

	deferring := newTransactionUsageCollector()
	deferring.deferBoundary = true
	got, err := deferring.addCell(virtual, false)
	if err != nil {
		t.Fatalf("deferring collector: %v", err)
	}
	boundary, err := virtual.PeekRef(1)
	if err != nil {
		t.Fatal(err)
	}
	leaf := proofBoundaryLeaf(1)
	if got.cells != 3 || got.bits != uint64(body.BitsSize()+leaf.BitsSize()+boundary.BitsSize()) {
		t.Fatalf("deferring collector usage = %+v", got)
	}
}

// proofBoundaryReferenceWalk is CellStorageStat::add_used_storage as the
// reference runs it for a send action, written out independently of the
// walkers under test: a cell is deduplicated, loaded — which is where a proof
// boundary aborts — and only then counted against the limit, and the limit
// ends the walk of the current message part only.
type proofBoundaryReferenceWalk struct {
	limit    uint64
	cells    uint64
	seen     map[cell.Hash]struct{}
	boundary bool
}

func (w *proofBoundaryReferenceWalk) part(t testing.TB, refs ...*cell.Cell) {
	for _, ref := range refs {
		if w.boundary || !w.visit(t, ref) {
			return
		}
	}
}

func (w *proofBoundaryReferenceWalk) visit(t testing.TB, c *cell.Cell) bool {
	key := c.HashKey()
	if _, ok := w.seen[key]; ok {
		return true
	}
	w.seen[key] = struct{}{}
	if c.GetType() == cell.PrunedCellType && c.IsVirtualized() {
		w.boundary = true
		return false
	}
	w.cells++
	if w.cells > w.limit {
		return false
	}
	for i := 0; i < int(c.RefsNum()); i++ {
		ref, err := c.PeekRef(i)
		if err != nil {
			t.Fatalf("reference walk: %v", err)
		}
		if !w.visit(t, ref) {
			return false
		}
	}
	return true
}

func proofBoundaryCellRefs(t testing.TB, c *cell.Cell) []*cell.Cell {
	t.Helper()

	refs := make([]*cell.Cell, c.RefsNum())
	for i := range refs {
		ref, err := c.PeekRef(i)
		if err != nil {
			t.Fatal(err)
		}
		refs[i] = ref
	}
	return refs
}

// proofBoundaryRandomTree grows a tree of distinct cells that sometimes shares
// an already built subtree, and reports every cell a proof is able to prune.
func proofBoundaryRandomTree(rng *rand.Rand, next *uint64, depth int, built, prunable *[]*cell.Cell) *cell.Cell {
	if len(*built) > 0 && rng.Intn(6) == 0 {
		return (*built)[rng.Intn(len(*built))]
	}

	*next++
	b := cell.BeginCell().MustStoreUInt(0x7EE, 12).MustStoreUInt(*next, 32)
	refs := 0
	if depth > 0 {
		refs = rng.Intn(4)
	}
	for i := 0; i < refs; i++ {
		b.MustStoreRef(proofBoundaryRandomTree(rng, next, depth-1, built, prunable))
	}
	c := b.EndCell()
	*built = append(*built, c)
	if refs > 0 {
		*prunable = append(*prunable, c)
	}
	return c
}

func proofBoundaryReaches(from *cell.Cell, target cell.Hash) bool {
	if from.HashKey() == target {
		return true
	}
	for i := 0; i < int(from.RefsNum()); i++ {
		if proofBoundaryReaches(from.MustPeekRef(i), target) {
			return true
		}
	}
	return false
}

func proofBoundarySendResult(r *transactionSendActionResult) string {
	msgHash := "nil"
	if r.msgCell != nil {
		msgHash = fmt.Sprintf("%x", r.msgCell.Hash())
	}
	return fmt.Sprintf("code=%d skipped=%v ignored=%v invalid=%v bounce=%v delete=%v clear=%v packing=%v usage=%+v scanned=%+v fine=%s failFine=%s fwd=%s actionFees=%s debit=%s msg=%s",
		r.resultCode, r.skipped, r.ignored, r.invalid, r.bounceOnFail, r.deleteAccount, r.clearMsgBalance, r.packingFailed,
		r.usage, r.scanned, r.actionFine, r.failActionFine, r.totalFwdFees, r.totalActionFees, r.debit.grams, msgHash)
}

// proofBoundaryReferenceMessage is what the generator knows about an out_msg:
// which optional parts it has and which of its fields make the reference give
// up on it early.
type proofBoundaryReferenceMessage struct {
	root     *cell.Cell
	external bool
	layout   transactionOutboundLayout
	// hasExtra, hasInit and hasLibraries tell which references the root
	// carries; an inline body adds bodyRefs of its own.
	hasExtra     bool
	hasInit      bool
	hasLibraries bool
	bodyRefs     int

	invalidExtraFlags  bool
	invalidSource      bool
	invalidDestination bool

	// maxExtraCurrencies is the configured limit of the extra-currency filter
	// and sizeLimit the cell limit the reference hands its size stat.
	maxExtraCurrencies int
	sizeLimit          uint64
}

// proofBoundaryReferenceSend replays the cell loads of the reference for one
// action_send_msg, from the scheme validation of the action list to the size
// of the message, and stops wherever the reference stops. It is written from
// the reference source and shares nothing with the walkers under test:
//
//   - prepare_action_phase and try_action_send_msg (crypto/block/transaction.cpp);
//   - validate_message_relaxed_libs (crypto/block/block-parse.cpp);
//   - TLB::validate_ref_internal (crypto/tl/tlblib.cpp) and the validators
//     generated for OutListNode, MessageRelaxed, MessageRelaxedLite,
//     StateInitWithLibs and Hashmap of crypto/block/block.tlb;
//   - CurrencyCollection::validate_normalize_extra_currencies (crypto/block/block.cpp)
//     and DictionaryFixed::dict_filter (crypto/vm/dict.cpp);
//   - CellStorageStat::add_used_storage (crypto/vm/boc.cpp), which is
//     proofBoundaryReferenceWalk.
//
// Every load goes through load_cell_slice, which raises VmVirtError on a
// pruned branch of the proof. Nothing in the action phase catches it.
type proofBoundaryReferenceSend struct {
	t        testing.TB
	version  uint32
	boundary bool
	// sized tells that the reference went as far as the size of the message.
	sized bool
	walk  proofBoundaryReferenceWalk
}

func (r *proofBoundaryReferenceSend) load(c *cell.Cell) bool {
	if c.GetType() == cell.PrunedCellType && c.IsVirtualized() {
		r.boundary = true
		return false
	}
	return true
}

// label is HmLabel::validate_skip for a node with n key bits left: the length
// of the label, with the slice moved past it.
func (r *proofBoundaryReferenceSend) label(sl *cell.Slice, n uint) (uint, bool) {
	long, err := sl.LoadBoolBit()
	if err != nil {
		return 0, false
	}
	if !long {
		// hml_short$0 len:(Unary ~n) s:(n * Bit)
		var length uint
		for {
			more, err := sl.LoadBoolBit()
			if err != nil {
				return 0, false
			}
			if !more {
				break
			}
			length++
		}
		if length > n || sl.SkipBits(length) != nil {
			return 0, false
		}
		return length, true
	}

	same, err := sl.LoadBoolBit()
	if err != nil {
		return 0, false
	}
	if same {
		// hml_same$11 v:Bit n:(#<= m)
		if sl.SkipBits(1) != nil {
			return 0, false
		}
	}
	// fetch_uint_leq reads as many bits as the upper bound takes
	length, err := sl.LoadUInt(uint(bits.Len(n)))
	if err != nil || uint(length) > n {
		return 0, false
	}
	if !same && sl.SkipBits(uint(length)) != nil {
		// hml_long$10 n:(#<= m) s:(n * Bit)
		return 0, false
	}
	return uint(length), true
}

// validateHashmap is TLB::validate_ref_internal for (Hashmap n X): a cell is
// charged before it is loaded and is not loaded once the budget is spent, a
// special cell is not a Hashmap, the left subtree is validated before the
// right one, and the node must end where its scheme does. It reports whether
// validation went through.
func (r *proofBoundaryReferenceSend) validateHashmap(ops *int, c *cell.Cell, n uint, leaf func(*cell.Slice) bool) bool {
	if *ops <= 0 {
		return false
	}
	*ops--
	if !r.load(c) || c.IsSpecial() {
		return false
	}

	sl := c.MustBeginParse()
	length, ok := r.label(sl, n)
	if !ok {
		return false
	}
	if length == n {
		// hmn_leaf
		return leaf(sl) && sl.BitsLeft() == 0 && sl.RefsNum() == 0
	}
	// hmn_fork
	for side := 0; side < 2; side++ {
		child, err := sl.LoadRefCell()
		if err != nil || !r.validateHashmap(ops, child, n-length-1, leaf) {
			return false
		}
	}
	return sl.BitsLeft() == 0 && sl.RefsNum() == 0
}

// simple_lib$_ public:Bool root:^Cell = SimpleLib
func proofBoundaryReferenceSimpleLib(sl *cell.Slice) bool {
	return sl.SkipBits(1) == nil && sl.RefsNum() >= 1 && sl.MustLoadRef() != nil
}

// var_uint$_ {n:#} len:(#< n) value:(uint (len * 8)) = VarUInteger n, n = 32
func proofBoundaryReferenceVarUInteger32(sl *cell.Slice) bool {
	length, err := sl.LoadUInt(5)
	return err == nil && sl.SkipBits(uint(length)*8) == nil
}

// filter is DictionaryFixed::dict_filter as validate_normalize_extra_currencies
// drives it: a node is loaded when it is visited, the left subtree goes first,
// and the first entry over the limit ends the walk with an error.
func (r *proofBoundaryReferenceSend) filter(c *cell.Cell, n uint, count *int, limit int) bool {
	if !r.load(c) || c.IsSpecial() {
		return false
	}

	sl := c.MustBeginParse()
	length, ok := r.label(sl, n)
	if !ok {
		return false
	}
	if length == n {
		*count++
		return *count <= limit && proofBoundaryReferenceVarUInteger32(sl)
	}
	if sl.RefsNum() != 2 {
		return false
	}
	return r.filter(sl.MustLoadRef().MustToCell(), n-length-1, count, limit) &&
		r.filter(sl.MustLoadRef().MustToCell(), n-length-1, count, limit)
}

// parts splits the references of a loaded message root by what they belong to.
func (r *proofBoundaryReferenceSend) parts(m *proofBoundaryReferenceMessage) (extra *cell.Cell, init, body []*cell.Cell) {
	refs := proofBoundaryCellRefs(r.t, m.root)
	if m.hasExtra {
		extra, refs = refs[0], refs[1:]
	}
	if m.hasInit {
		n := 1
		if !m.layout.stateInitInRef {
			// code, data and the library dictionary of an inline StateInit
			n = 2
			if m.hasLibraries {
				n = 3
			}
		}
		init, refs = refs[:n], refs[n:]
	}
	n := 1
	if !m.layout.bodyInRef {
		n = m.bodyRefs
	}
	return extra, init, refs[:n]
}

// validateMessage is the scheme validation of an out_msg reference, as
// MessageRelaxed (lite false) or MessageRelaxedLite: the root, the typed
// extra-currency dictionary of a MessageRelaxed, a referenced StateInit and a
// referenced body, each charged to the same budget before it is loaded.
func (r *proofBoundaryReferenceSend) validateMessage(ops *int, m *proofBoundaryReferenceMessage, lite bool) bool {
	if *ops <= 0 {
		return false
	}
	*ops--
	if !r.load(m.root) {
		return false
	}

	extra, init, body := r.parts(m)
	if extra != nil && !lite && !r.validateHashmap(ops, extra, 32, proofBoundaryReferenceVarUInteger32) {
		return false
	}
	if m.hasInit && m.layout.stateInitInRef {
		if *ops <= 0 {
			return false
		}
		*ops--
		if !r.load(init[0]) {
			return false
		}
	}
	if m.layout.bodyInRef {
		if *ops <= 0 {
			return false
		}
		*ops--
		if !r.load(body[0]) {
			return false
		}
	}
	return true
}

func (r *proofBoundaryReferenceSend) run(m *proofBoundaryReferenceMessage) {
	// prepare_action_phase: below version 18 every node of the list is
	// validated as OutListNode before any action runs. The node root takes
	// the first of the 1024 cells.
	if r.version < 18 {
		ops := 1024 - 1
		if !r.validateMessage(&ops, m, false) {
			return
		}
	}

	// try_action_send_msg
	if r.version >= 18 {
		ops := 1024
		if !r.validateMessage(&ops, m, true) {
			return
		}
	}
	// type_unpack_cell
	if !r.load(m.root) {
		return
	}
	extra, init, body := r.parts(m)

	// validate_message_relaxed_libs: StateInitWithLibs below version 18,
	// StateInitNullLibs since. A referenced StateInit is validated through
	// validate_ref, which charges and loads its root; an inline one through
	// validate_csr, with the whole budget left for the dictionary.
	if m.hasInit {
		ops := 1024
		stateInit := init
		if m.layout.stateInitInRef {
			ops--
			if !r.load(init[0]) {
				return
			}
			stateInit = proofBoundaryCellRefs(r.t, init[0])
		}
		if m.hasLibraries {
			if r.version >= 18 {
				// library:BoolFalse
				return
			}
			if !r.validateHashmap(&ops, stateInit[2], 256, proofBoundaryReferenceSimpleLib) {
				return
			}
		}
	}

	if !m.external {
		// block::tlb::t_CurrencyCollection.validate_csr(info.value)
		if r.version < 18 && extra != nil {
			ops := 1024
			if !r.validateHashmap(&ops, extra, 32, proofBoundaryReferenceVarUInteger32) {
				return
			}
		}
		// result code 45
		if r.version >= 12 && m.invalidExtraFlags {
			return
		}
	}
	// result code 35, then 36
	if m.invalidSource || m.invalidDestination {
		return
	}

	// validate_normalize_extra_currencies, with extra_currency_v2
	if !m.external && r.version >= 10 && extra != nil {
		count := 0
		if m.maxExtraCurrencies == 0 || !r.filter(extra, 32, &count, m.maxExtraCurrencies) {
			return
		}
	}

	// The size of the message: StateInit, body and, without
	// extra_currency_v2, the extra currencies. The limit ends one part only.
	r.sized = true
	r.walk = proofBoundaryReferenceWalk{limit: m.sizeLimit, seen: map[cell.Hash]struct{}{}}
	r.walk.part(r.t, init...)
	if !r.walk.boundary {
		r.walk.part(r.t, body...)
	}
	if !r.walk.boundary && !m.external && r.version < 10 && extra != nil {
		r.walk.part(r.t, extra)
	}
	r.boundary = r.walk.boundary
}

// proofBoundaryPrunable lists the cells below root that a proof can leave out:
// every cell with a reference of its own.
func proofBoundaryPrunable(root *cell.Cell) []*cell.Cell {
	var out []*cell.Cell
	seen := map[cell.Hash]struct{}{}
	var visit func(c *cell.Cell)
	visit = func(c *cell.Cell) {
		for i := 0; i < int(c.RefsNum()); i++ {
			ref := c.MustPeekRef(i)
			if _, ok := seen[ref.HashKey()]; ok {
				continue
			}
			seen[ref.HashKey()] = struct{}{}
			if ref.RefsNum() > 0 {
				out = append(out, ref)
			}
			visit(ref)
		}
	}
	visit(root)
	return out
}

// The whole send action against the reference, over random messages, layouts,
// limits and global versions: the scheme validation of the action list, the
// validation of the message and of its StateInit libraries, the filter of its
// extra currencies, the early exits on an invalid source, destination or
// extra_flags, and the size walk. Two things have to hold for a message seen
// through a proof with a pruned subtree:
//
//   - if the reference loads the boundary, the action fails with the
//     virtualization error and no result code;
//   - if the reference stops before the boundary — an early exit, a spent
//     validation budget, the limit of the filter or the cell limit of the size
//     walk — nothing is loaded, and the outcome is the one a full state gives,
//     bit for bit: an honest collator leaves that subtree out of its proof,
//     and a validator must still agree with it.
//
// The second half is why the unlimited walks below version 18 cannot simply
// fail on a boundary.
func TestTransactionSendActionProofBoundaryMatchesReferenceWalk(t *testing.T) {
	rng := rand.New(rand.NewSource(0x232ca4f5))
	versions := []uint32{3, 4, 9, 10, 12, 13, 15, 17, 18, uint32(vmcore.MaxSupportedGlobalVersion)}
	extDst := address.NewAddressExt(0, 16, []byte{0xAB, 0xCD})
	otherSrc := address.MustParseRawAddr("0:1111111111111111111111111111111111111111111111111111111111111111")
	// a masterchain address must be 256 bits long
	badDst := address.NewAddressVar(0, address.MasterchainID, 255, tonopsTestAddr.Data())
	currencyIDs := []uint32{3, 7, 9, 0x40000001, 0x80000001, 0x80000003, 0xC0000005}

	// One fine per cell, so that the balance is the number of cells the
	// account can pay fines for.
	prices, err := tlb.ToCell(&tlb.ConfigMsgForwardPrices{LumpPrice: 1, CellPrice: 4 << 16, FirstFrac: 1 << 15})
	if err != nil {
		t.Fatal(err)
	}

	var next uint64
	aborted, cut := 0, 0
	// what ended the reference before the boundary, and which dictionary held
	// the boundary it loaded
	var cutEarlyExit, cutBehindFilter, abortedLibraries, abortedCurrencies int
	for iteration := 0; iteration < 6000; iteration++ {
		version := versions[rng.Intn(len(versions))]
		external := rng.Intn(4) == 0

		var built, prunable []*cell.Cell
		body := proofBoundaryRandomTree(rng, &next, 3, &built, &prunable)
		var init *tlb.StateInit
		var libraries *cell.Dictionary
		if rng.Intn(2) == 0 {
			init = &tlb.StateInit{
				Code: proofBoundaryRandomTree(rng, &next, 2, &built, &prunable),
				Data: proofBoundaryRandomTree(rng, &next, 2, &built, &prunable),
			}
			if rng.Intn(2) == 0 {
				libraries = cell.NewDict(256)
				for i := 1 + rng.Intn(4); i > 0; i-- {
					next++
					lib := cell.BeginCell().MustStoreUInt(0x11B, 12).MustStoreUInt(next, 32).EndCell()
					value := cell.BeginCell().MustStoreBoolBit(rng.Intn(2) == 0).MustStoreRef(lib).EndCell()
					if err = libraries.Set(cell.BeginCell().MustStoreSlice(lib.Hash(), 256).EndCell(), value); err != nil {
						t.Fatal(err)
					}
				}
				init.Lib = libraries
			}
		}

		// Extra currencies the account holds, in a dictionary of up to five
		// entries against a limit of up to four.
		var extra *cell.Dictionary
		held := map[uint32]*big.Int{}
		if !external && rng.Intn(2) == 0 {
			extra = cell.NewDict(32)
			for _, pick := range rng.Perm(len(currencyIDs))[:1+rng.Intn(5)] {
				id := currencyIDs[pick]
				key := cell.BeginCell().MustStoreUInt(uint64(id), 32).EndCell()
				if err = extra.Set(key, cell.BeginCell().MustStoreVarUInt(uint64(1+rng.Intn(1000)), 32).EndCell()); err != nil {
					t.Fatal(err)
				}
				held[id] = big.NewInt(1_000_000)
			}
		}
		maxExtraCurrencies := rng.Intn(5)

		// A field that makes the reference give up on the message before it
		// walks anything but the libraries.
		src, dst, extraFlags := address.NewAddressNone(), tonopsTestAddr, uint64(0)
		var invalidSource, invalidDestination, invalidExtraFlags bool
		switch rng.Intn(8) {
		case 0:
			src, invalidSource = otherSrc, true
		case 1:
			if !external {
				dst, invalidDestination = badDst, true
			}
		case 2:
			if !external {
				extraFlags, invalidExtraFlags = 4, true
			}
		}

		layout := transactionOutboundLayout{stateInitInRef: rng.Intn(2) == 0, bodyInRef: rng.Intn(2) == 0}
		amount := uint64(rng.Intn(40))
		mode := uint8(rng.Intn(4))
		var msgCell *cell.Cell
		if external {
			msgCell, err = transactionExternalOutMessageToCell(&tlb.ExternalMessageOut{
				SrcAddr:   src,
				DstAddr:   extDst,
				StateInit: init,
				Body:      body,
			}, layout)
		} else {
			msgCell, err = transactionInternalMessageToCell(&tlb.InternalMessage{
				IHRDisabled:     true,
				SrcAddr:         src,
				DstAddr:         dst,
				Amount:          tlb.FromNanoTONU(amount),
				ExtraCurrencies: extra,
				IHRFee:          tlb.FromNanoTONU(extraFlags),
				StateInit:       init,
				Body:            body,
			}, layout)
		}
		if err != nil {
			t.Fatalf("iteration %d: build message: %v", iteration, err)
		}
		layout, err = transactionOutboundMessageLayout(msgCell)
		if err != nil {
			t.Fatalf("iteration %d: message layout: %v", iteration, err)
		}
		list := cell.BeginCell().
			MustStoreRef(cell.BeginCell().EndCell()).
			MustStoreUInt(0x0ec3c86d, 32).
			MustStoreUInt(uint64(mode), 8).
			MustStoreRef(msgCell).
			EndCell()

		// One or two unrelated subtrees are left out of the proof, anywhere
		// below the message root: a node of either dictionary, a referenced
		// StateInit or body, or a cell only the size walk reaches.
		candidates := proofBoundaryPrunable(msgCell)
		var hidden []*cell.Cell
		for _, candidate := range rng.Perm(len(candidates)) {
			c := candidates[candidate]
			nested := false
			for _, h := range hidden {
				nested = nested || proofBoundaryReaches(h, c.HashKey()) || proofBoundaryReaches(c, h.HashKey())
			}
			if nested {
				continue
			}
			hidden = append(hidden, c)
			if len(hidden) == 1+rng.Intn(2) {
				break
			}
		}
		if len(hidden) == 0 {
			continue
		}
		virtual := proofBoundaryVirtualize(t, list, hidden...)

		cfg := transactionTestConfigWithParams(t, map[uint32]*cell.Cell{
			tlb.ConfigParamGlobalVersion:               transactionTestGlobalVersionCell(t, version),
			tlb.ConfigParamMsgForwardPricesBasechain:   prices,
			tlb.ConfigParamMsgForwardPricesMasterchain: prices,
		})
		cfg.sizeLimits.maxMsgExtraCurrencies = uint64(maxExtraCurrencies)
		cfg.sizeLimits.maxMsgCells = uint64(rng.Intn(14))
		if rng.Intn(4) == 0 {
			cfg.sizeLimits.maxMsgCells = 1 << 13
		}
		balance := int64(rng.Intn(14))
		if rng.Intn(2) == 0 {
			balance = 1_000_000_000
		}
		special := rng.Intn(8) == 0

		// The list is validated and the action taken off it the way the
		// action phase does both.
		run := func(actions *cell.Cell) (string, error) {
			loaded, err := transactionLoadActions(actions, version, false)
			if err != nil {
				return "", err
			}
			if loaded.resultCode != 0 || len(loaded.actions) != 1 || loaded.actions[0].skipped {
				return fmt.Sprintf("list code=%d actions=%d skipped=%d", loaded.resultCode, len(loaded.actions), loaded.skippedActions), nil
			}
			action := loaded.actions[0].action
			if node := loaded.actions[0].node; node != nil {
				var parsed tlb.OutList
				if err = transactionParseCellExact(&parsed, node); err != nil {
					return "", fmt.Errorf("parse the action: %w", err)
				}
				action = parsed.Out
			}
			funds := &transactionCurrencyBalance{grams: big.NewInt(balance), extra: map[uint32]*big.Int{}}
			for id, value := range held {
				funds.extra[id] = new(big.Int).Set(value)
			}
			res, err := transactionProcessSendAction(transactionUsage{},
				&transactionRuntimeAccount{addr: tonopsTestAddr, isSpecial: special},
				action.(tlb.ActionSendMsg),
				uint64(transactionTestLogicalTime),
				uint32(tonopsTestTime.Unix()),
				cfg,
				version,
				funds,
				transactionZeroCurrencyBalance(),
				big.NewInt(0),
				big.NewInt(0),
			)
			if err != nil {
				return "", err
			}
			return proofBoundarySendResult(res), nil
		}
		describe := fmt.Sprintf("iteration %d: v%d external=%v mode=%d special=%v layout=%+v maxCells=%d balance=%d amount=%d libraries=%v extra=%v maxExtra=%d invalid src/dst/flags=%v/%v/%v hidden=%d",
			iteration, version, external, mode, special, layout, cfg.sizeLimits.maxMsgCells, balance, amount,
			libraries != nil, extra != nil, maxExtraCurrencies, invalidSource, invalidDestination, invalidExtraFlags, len(hidden))

		full, err := run(list)
		if err != nil {
			t.Fatalf("%s: full state: %v", describe, err)
		}

		// The limit the reference hands its size stat: the message limit,
		// lowered to the cells the available funds can pay a fine for. An
		// internal message that does not pay its fees separately can only
		// spend its own value on that.
		limit := cfg.sizeLimits.maxMsgCells
		if version >= 4 && !special {
			funds := uint64(balance)
			if !external && mode&1 == 0 && amount < funds {
				funds = amount
			}
			if funds < limit {
				limit = funds
			}
		}
		if version >= 18 && cfg.sizeLimits.maxTotalMsgCells < limit {
			limit = cfg.sizeLimits.maxTotalMsgCells
		}

		reference := proofBoundaryReferenceSend{t: t, version: version}
		reference.run(&proofBoundaryReferenceMessage{
			root:               virtual.MustPeekRef(1),
			external:           external,
			layout:             layout,
			hasExtra:           extra != nil,
			hasInit:            init != nil,
			hasLibraries:       libraries != nil,
			bodyRefs:           int(body.RefsNum()),
			invalidExtraFlags:  invalidExtraFlags,
			invalidSource:      invalidSource,
			invalidDestination: invalidDestination,
			maxExtraCurrencies: maxExtraCurrencies,
			sizeLimit:          limit,
		})

		inDictionary := func(dict *cell.Dictionary) bool {
			if dict == nil {
				return false
			}
			for _, h := range hidden {
				if proofBoundaryReaches(dict.AsCell(), h.HashKey()) {
					return true
				}
			}
			return false
		}

		got, err := run(virtual)
		if reference.boundary {
			if err == nil {
				t.Fatalf("%s: the reference loads a proof boundary, but the action returned %s", describe, got)
			}
			assertProofBoundaryError(t, err)
			aborted++
			if !reference.sized && inDictionary(libraries) {
				abortedLibraries++
			}
			if !reference.sized && inDictionary(extra) {
				abortedCurrencies++
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: the reference never loads the boundary, but the action failed: %v", describe, err)
		}
		if full != got {
			t.Fatalf("%s: outcome on the proof differs from the full state\nfull:  %s\nproof: %s", describe, full, got)
		}
		cut++
		if !reference.sized {
			if invalidSource || invalidDestination || invalidExtraFlags {
				cutEarlyExit++
			} else if inDictionary(extra) {
				cutBehindFilter++
			}
		}
	}

	// Both halves have to be exercised for the test to mean anything, and so
	// does every loader in front of the size walk.
	t.Logf("%d sends aborted on a loaded boundary (%d in the libraries, %d in the extra currencies), %d matched the full state (%d behind an early exit, %d behind the filter)",
		aborted, abortedLibraries, abortedCurrencies, cut, cutEarlyExit, cutBehindFilter)
	if aborted < 200 || cut < 200 {
		t.Fatalf("fixture is lopsided: %d aborted, %d cut", aborted, cut)
	}
	if abortedLibraries < 50 || abortedCurrencies < 50 || cutEarlyExit < 50 || cutBehindFilter < 20 {
		t.Fatalf("fixture is lopsided: %d aborted in the libraries, %d in the extra currencies, %d cut behind an early exit, %d behind the filter",
			abortedLibraries, abortedCurrencies, cutEarlyExit, cutBehindFilter)
	}
}

// The size of an inbound external message is computed with no limit, so a
// boundary anywhere below the message root fails its preparation.
func TestPrepareMessageExternalProofBoundary(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	for _, tc := range []struct {
		name string
		body *cell.Cell
	}{
		{
			name: "inline body",
			body: cell.BeginCell().MustStoreUInt(0xB0D1, 16).MustStoreRef(hidden).EndCell(),
		},
		{
			// four references cannot share the message root with the body bit
			name: "referenced body",
			body: cell.BeginCell().
				MustStoreSlice(make([]byte, 100), 800).
				MustStoreRef(proofBoundaryLeaf(1)).
				MustStoreRef(proofBoundaryLeaf(2)).
				MustStoreRef(proofBoundaryLeaf(3)).
				MustStoreRef(cell.BeginCell().MustStoreUInt(7, 8).MustStoreRef(hidden).EndCell()).
				EndCell(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msgCell, err := tlb.ToCell(&tlb.ExternalMessage{DstAddr: tonopsTestAddr, Body: tc.body})
			if err != nil {
				t.Fatal(err)
			}
			full, err := PrepareMessage(msgCell)
			if err != nil {
				t.Fatalf("prepare full message: %v", err)
			}
			if full.externalStats == nil || full.externalStats.boundary {
				t.Fatalf("full message stats = %+v", full.externalStats)
			}

			_, err = PrepareMessage(proofBoundaryVirtualize(t, msgCell, hidden))
			assertProofBoundaryError(t, err)
		})
	}
}

// The bounce phase sizes the bounced body with no limit. With the full-body
// bounce format that body is the inbound one, references and all.
func TestTransactionBounceMessageUsageProofBoundary(t *testing.T) {
	cfg := transactionTestConfigWithGlobalVersion(t, uint32(vmcore.MaxSupportedGlobalVersion))
	hidden := proofBoundaryHidden(1)
	body := cell.BeginCell().MustStoreUInt(0xB0D1, 16).MustStoreRef(proofBoundaryLeaf(1)).MustStoreRef(hidden).EndCell()

	inbound := func(t *testing.T, extraFlags uint64, virtual bool) *tlb.InternalMessage {
		t.Helper()

		msgCell, err := tlb.ToCell(&tlb.InternalMessage{
			IHRDisabled: true,
			Bounce:      true,
			SrcAddr:     tonopsTestAddr,
			DstAddr:     tonopsTestAddr,
			Amount:      tlb.FromNanoTONU(1_000_000_000),
			IHRFee:      tlb.FromNanoTONU(extraFlags),
			Body:        body,
		})
		if err != nil {
			t.Fatal(err)
		}
		if virtual {
			msgCell = proofBoundaryVirtualize(t, msgCell, hidden)
		}
		var msg tlb.Message
		if err = transactionParseCell(&msg, msgCell); err != nil {
			t.Fatal(err)
		}
		return msg.AsInternal()
	}
	usage := func(t *testing.T, in *tlb.InternalMessage) (transactionUsage, error) {
		t.Helper()

		bounceBody, err := transactionBuildBounceBody(in, cfg, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonNoGas}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return transactionBounceMessageUsage(in, bounceBody, cfg)
	}

	// extra flags 3: new bounce format carrying the whole original body
	want, err := usage(t, inbound(t, 3, false))
	if err != nil {
		t.Fatal(err)
	}
	// the original body, its leaf, the hidden subtree and its child, plus the
	// original-info cell of the format
	if want.cells != 5 {
		t.Fatalf("full bounce size = %+v, want 5 cells", want)
	}
	_, err = usage(t, inbound(t, 3, true))
	assertProofBoundaryError(t, err)

	// extra flags 1: only the root bits of the original body are bounced, so
	// nothing below it is loaded and the proof may leave it out.
	trimmedFull, err := usage(t, inbound(t, 1, false))
	if err != nil {
		t.Fatal(err)
	}
	trimmedProof, err := usage(t, inbound(t, 1, true))
	if err != nil {
		t.Fatalf("bounce that carries no references loaded a boundary: %v", err)
	}
	if trimmedFull != trimmedProof {
		t.Fatalf("trimmed bounce size on the proof = %+v, on the full state %+v", trimmedProof, trimmedFull)
	}
}

// A library being installed is sized by the same walk. A boundary inside it
// abandons the emulation; a pruned branch that really is part of the library,
// under a Merkle proof cell, is counted like the reference counts it.
func TestTransactionChangeLibraryProofBoundary(t *testing.T) {
	const version = 13
	cfg := transactionTestConfigWithGlobalVersion(t, version)
	install := func(lib *cell.Cell) (*transactionChangeLibraryActionResult, error) {
		return transactionProcessChangeLibraryAction(tlb.ActionChangeLibrary{
			Mode:   1,
			LibRef: tlb.LibRefRef{Library: lib},
		}, nil, cfg, version, false)
	}

	hidden := proofBoundaryHidden(1)
	lib := cell.BeginCell().MustStoreUInt(0x11B, 12).MustStoreRef(proofBoundaryLeaf(1)).MustStoreRef(hidden).EndCell()

	full, err := install(lib)
	if err != nil {
		t.Fatal(err)
	}
	if full.resultCode != 0 || full.nextLibraries == nil {
		t.Fatalf("installing a full library = %+v", full)
	}

	_, err = install(proofBoundaryVirtualize(t, lib, hidden))
	assertProofBoundaryError(t, err)

	withProof := cell.BeginCell().MustStoreUInt(0x11C, 12).MustStoreRef(mustUsageProofWithLoadedRoot(t, lib)).EndCell()
	stored, err := install(withProof)
	if err != nil {
		t.Fatalf("installing a library that holds a Merkle proof: %v", err)
	}
	if stored.resultCode != 0 || stored.nextLibraries == nil {
		t.Fatalf("installing a library that holds a Merkle proof = %+v", stored)
	}
}

func proofBoundaryEmulate(t *testing.T, account *cell.Cell, msgCell *cell.Cell, version uint32) (*TransactionExecutionResult, error) {
	t.Helper()

	return testEmulateTransaction(NewTVM(), &tlb.ShardAccount{
		Account:       account,
		LastTransHash: make([]byte, 32),
	}, msgCell, testTxParams{
		Address:     tonopsTestAddr,
		Now:         uint32(tonopsTestTime.Unix()),
		BlockLT:     transactionTestLogicalTime,
		LogicalTime: transactionTestLogicalTime,
		RandSeed:    append([]byte(nil), tonopsTestSeed...),
		Config:      transactionTestConfigWithGlobalVersion(t, version),
	})
}

func proofBoundaryInboundInternal(t *testing.T, body *cell.Cell, bounce bool, extraFlags uint64) *cell.Cell {
	t.Helper()

	msgCell, err := tlb.ToCell(&tlb.InternalMessage{
		IHRDisabled: true,
		Bounce:      bounce,
		SrcAddr:     tonopsTestAddr,
		DstAddr:     tonopsTestAddr,
		Amount:      tlb.FromNanoTONU(1_000_000_000),
		IHRFee:      tlb.FromNanoTONU(extraFlags),
		CreatedLT:   1,
		Body:        body,
	})
	if err != nil {
		t.Fatal(err)
	}
	return msgCell
}

// The contract asks XLOADQ whether a cell of its data is loadable and throws
// 77 if not. On the full state it is, and the transaction succeeds. A proof
// that prunes that cell used to make XLOADQ answer false, so the replay
// produced a different, perfectly well-formed transaction a collator could
// have claimed. Now the load aborts the emulation: no transaction at all, and
// an error the node classifies as an incomplete proof.
func TestEmulateTransactionXLoadProofBoundaryIsFatal(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	data := cell.BeginCell().MustStoreUInt(0xDA7A, 16).MustStoreRef(hidden).EndCell()
	newData := cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)

	for _, tc := range []struct {
		name string
		op   *cell.Builder
		// tail runs after the load, with the loaded cell (and the XLOADQ flag)
		// on the stack
		tail []*cell.Builder
	}{
		{
			name: "XLOADQ",
			op:   cellsliceop.XLOADQ().Serialize(),
			tail: []*cell.Builder{
				cell.BeginCell().MustStoreUInt(0xF2E000|77, 24), // THROWIFNOT 77
				stackop.DROP().Serialize(),
			},
		},
		{
			name: "XLOAD",
			op:   cellsliceop.XLOAD().Serialize(),
			tail: []*cell.Builder{stackop.DROP().Serialize()},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builders := []*cell.Builder{
				stackop.DROP().Serialize(),
				stackop.DROP().Serialize(),
				stackop.DROP().Serialize(),
				stackop.DROP().Serialize(),
				stackop.DROP().Serialize(),
				execop.PUSHCTR(4).Serialize(),
				cellsliceop.CTOS().Serialize(),
				cellsliceop.PLDREFIDX(0).Serialize(),
				tc.op,
			}
			builders = append(builders, tc.tail...)
			builders = append(builders, stackop.PUSHREF(newData).Serialize(), execop.POPCTR(4).Serialize())
			code := codeFromBuilders(t, builders...)
			account := buildTransactionTestShardAccount(t, tonopsTestAddr, code, data, walletSendTestBalance, uint32(tonopsTestTime.Unix())).Account

			for _, version := range []uint32{5, 13, uint32(vmcore.MaxSupportedGlobalVersion)} {
				full, err := proofBoundaryEmulate(t, account, inbound, version)
				if err != nil {
					t.Fatalf("v%d full state: %v", version, err)
				}
				if full.ExitCode != 0 || full.TransactionCell == nil {
					t.Fatalf("v%d full state: exit %d", version, full.ExitCode)
				}

				res, err := proofBoundaryEmulate(t, proofBoundaryVirtualize(t, account, hidden), inbound, version)
				if res != nil {
					t.Fatalf("v%d: a transaction came out of a proof that lacks a loaded cell: exit %d", version, res.ExitCode)
				}
				assertProofBoundaryError(t, err)
			}
		})
	}
}

// The same abort ends a tick-tock transaction, which shares the compute phase.
func TestEmulateTickTockTransactionProofBoundaryIsFatal(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	data := cell.BeginCell().MustStoreUInt(0xDA7A, 16).MustStoreRef(hidden).EndCell()
	code := codeFromBuilders(t,
		execop.PUSHCTR(4).Serialize(),
		cellsliceop.CTOS().Serialize(),
		cellsliceop.PLDREFIDX(0).Serialize(),
		cellsliceop.XLOADQ().Serialize(),
	)
	account := buildTransactionTestShardAccount(t, tonopsTestAddr, code, data, walletSendTestBalance, uint32(tonopsTestTime.Unix())).Account
	params := testTxParams{
		Address:     tonopsTestAddr,
		Now:         uint32(tonopsTestTime.Unix()),
		BlockLT:     transactionTestLogicalTime,
		LogicalTime: transactionTestLogicalTime,
		RandSeed:    append([]byte(nil), tonopsTestSeed...),
		Config:      transactionTestConfigWithGlobalVersion(t, uint32(vmcore.MaxSupportedGlobalVersion)),
	}

	full, err := testEmulateTickTockTransaction(NewTVM(), &tlb.ShardAccount{Account: account, LastTransHash: make([]byte, 32)}, false, params)
	if err != nil {
		t.Fatalf("full state: %v", err)
	}
	if full.ExitCode != 0 {
		t.Fatalf("full state: exit %d", full.ExitCode)
	}

	res, err := testEmulateTickTockTransaction(NewTVM(), &tlb.ShardAccount{
		Account:       proofBoundaryVirtualize(t, account, hidden),
		LastTransHash: make([]byte, 32),
	}, false, params)
	if res != nil {
		t.Fatalf("a tick-tock transaction came out of a proof that lacks a loaded cell: exit %d", res.ExitCode)
	}
	assertProofBoundaryError(t, err)
}

// A message dry run is the SmartContract flow of the reference, which catches
// VmVirtError and reports it as an exit code. That stays as it was.
func TestEmulateInternalMessageKeepsVirtualizationExitCode(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	data := cell.BeginCell().MustStoreUInt(0xDA7A, 16).MustStoreRef(hidden).EndCell()
	code := codeFromBuilders(t,
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		stackop.DROP().Serialize(),
		execop.PUSHCTR(4).Serialize(),
		cellsliceop.CTOS().Serialize(),
		cellsliceop.PLDREFIDX(0).Serialize(),
		cellsliceop.XLOADQ().Serialize(),
	)

	res, err := NewTVM().EmulateInternalMessage(code, proofBoundaryVirtualize(t, data, hidden), cell.BeginCell().EndCell(), internalMessageTestAmount, EmulateInternalMessageConfig{
		Address:  tonopsTestAddr,
		Now:      uint32(tonopsTestTime.Unix()),
		Balance:  new(big.Int).Set(tonopsTestBalance),
		RandSeed: append([]byte(nil), tonopsTestSeed...),
		Config:   transactionTestConfigWithGlobalVersion(t, uint32(vmcore.MaxSupportedGlobalVersion)),
	})
	if err != nil {
		t.Fatalf("dry run failed instead of reporting the exit code: %v", err)
	}
	if res.ExitCode != ^int64(vmerr.CodeVirtualization) {
		t.Fatalf("dry run exit = %d, want %d", res.ExitCode, ^int64(vmerr.CodeVirtualization))
	}
}

// The contract sends a message it keeps in its data without ever loading it,
// then replaces the data, so the message body is read by the action phase
// alone. A proof that prunes part of that body used to yield a transaction
// with a smaller message and lower fees; now the action phase abandons the
// emulation instead of reporting a result code.
func TestEmulateTransactionSendProofBoundaryIsFatal(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	body := cell.BeginCell().
		MustStoreSlice(make([]byte, 100), 800).
		MustStoreRef(proofBoundaryLeaf(1)).
		MustStoreRef(hidden).
		EndCell()
	outMsg := buildTransactionOutboundInternalCellWithBody(t, 1_000_000, body)
	data := cell.BeginCell().MustStoreUInt(0xDA7A, 16).MustStoreRef(outMsg).EndCell()
	newData := cell.BeginCell().MustStoreUInt(0xBEEF, 16).EndCell()
	inbound := proofBoundaryInboundInternal(t, cell.BeginCell().EndCell(), false, 0)

	for _, mode := range []uint8{0, 2} {
		code := codeFromBuilders(t,
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			stackop.DROP().Serialize(),
			execop.PUSHCTR(4).Serialize(),
			cellsliceop.CTOS().Serialize(),
			cellsliceop.PLDREFIDX(0).Serialize(),
			stackop.PUSHINT(new(big.Int).SetUint64(uint64(mode))).Serialize(),
			funcsop.SENDRAWMSG().Serialize(),
			stackop.PUSHREF(newData).Serialize(),
			execop.POPCTR(4).Serialize(),
		)
		account := buildTransactionTestShardAccount(t, tonopsTestAddr, code, data, walletSendTestBalance, uint32(tonopsTestTime.Unix())).Account

		// 3 and 9 have no action fine and extra currencies in the size, 13
		// and 17 walk without a limit, 18 and later walk once under it.
		for _, version := range []uint32{3, 9, 13, 17, 18, uint32(vmcore.MaxSupportedGlobalVersion)} {
			full, err := proofBoundaryEmulate(t, account, inbound, version)
			if err != nil {
				t.Fatalf("v%d mode %d full state: %v", version, mode, err)
			}
			if full.ExitCode != 0 || len(full.OutMessages) != 1 {
				t.Fatalf("v%d mode %d full state: exit %d, %d messages", version, mode, full.ExitCode, len(full.OutMessages))
			}

			// Mode 2 asks to skip a message that cannot be sent; a proof that
			// cannot answer the question is not such a message.
			res, err := proofBoundaryEmulate(t, proofBoundaryVirtualize(t, account, hidden), inbound, version)
			if res != nil {
				t.Fatalf("v%d mode %d: a transaction came out of a proof that lacks part of the sent message", version, mode)
			}
			assertProofBoundaryError(t, err)
		}
	}
}

// A failed transaction bounces the inbound message, and the full-body bounce
// format sizes the original body. The inbound message of a validator comes
// out of a queue proof, so a collator can prune it too.
func TestEmulateTransactionBounceProofBoundaryIsFatal(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	body := cell.BeginCell().MustStoreUInt(0xB0D1, 16).MustStoreRef(proofBoundaryLeaf(1)).MustStoreRef(hidden).EndCell()
	account := buildTransactionTestShardAccount(t, tonopsTestAddr, makeTransactionStackUnderflowCode(t), cell.BeginCell().EndCell(), walletSendTestBalance, uint32(tonopsTestTime.Unix())).Account
	version := uint32(vmcore.MaxSupportedGlobalVersion)

	inbound := proofBoundaryInboundInternal(t, body, true, 3)
	full, err := proofBoundaryEmulate(t, account, inbound, version)
	if err != nil {
		t.Fatalf("full state: %v", err)
	}
	if full.ExitCode == 0 || len(full.OutMessages) != 1 {
		t.Fatalf("full state did not bounce: exit %d, %d messages", full.ExitCode, len(full.OutMessages))
	}

	res, err := proofBoundaryEmulate(t, account, proofBoundaryVirtualize(t, inbound, hidden), version)
	if res != nil {
		t.Fatal("a transaction came out of a proof that lacks part of the bounced body")
	}
	assertProofBoundaryError(t, err)
}

// A node reads its proofs and its state lazily, so the boundary usually sits
// behind a lazy placeholder that looks pruned whatever it stands for. Every
// walker has to judge the cell the placeholder materializes into.
func TestTransactionProofBoundaryBehindLazyPlaceholders(t *testing.T) {
	hidden := proofBoundaryHidden(1)
	body := cell.BeginCell().
		MustStoreUInt(0xB0D1, 16).
		MustStoreRef(proofBoundaryLeaf(1)).
		MustStoreRef(cell.BeginCell().MustStoreUInt(7, 8).MustStoreRef(hidden).EndCell()).
		EndCell()

	// the proof body as stored: its pruned branch is real, level 1 and not
	// virtualized until the reader virtualizes the tree it was unwrapped from
	builder := cell.NewMerkleProofBuilder(body)
	var touch func(c *cell.Cell)
	touch = func(c *cell.Cell) {
		if c.HashKey() == hidden.HashKey() {
			return
		}
		sl, err := c.BeginParse()
		if err != nil {
			t.Fatal(err)
		}
		for sl.RefsNum() > 0 {
			ref, err := sl.LoadRefCell()
			if err != nil {
				t.Fatal(err)
			}
			touch(ref)
		}
	}
	touch(builder.Root())
	proof, err := builder.CreateProof()
	if err != nil {
		t.Fatal(err)
	}
	rawBody, err := cell.UnwrapProof(proof, body.Hash())
	if err != nil {
		t.Fatal(err)
	}

	lazy := lazyParityWrapReload(t, rawBody)
	if !lazy.IsLazy() {
		t.Skip("lazy BOC loader materialized the reference eagerly")
	}
	virtual := lazy.Virtualize(0)
	if !virtual.IsLazy() || !virtual.IsVirtualized() {
		t.Fatalf("fixture degenerated: lazy=%v virtualized=%v", virtual.IsLazy(), virtual.IsVirtualized())
	}
	if virtual.HashKey() != body.HashKey() {
		t.Fatal("lazy virtualized body is a different tree")
	}

	scan := transactionMessageScan{limit: transactionUsage{cells: math.MaxUint64, bits: math.MaxUint64}}
	_, err = scan.message(nil, virtual, transactionOutboundLayout{bodyInRef: true})
	assertProofBoundaryError(t, err)

	_, err = transactionMessageStats(cell.BeginCell().MustStoreRef(virtual).EndCell(), false)
	assertProofBoundaryError(t, err)

	_, err = newTransactionUsageCollector().addCell(virtual, false)
	assertProofBoundaryError(t, err)

	_, err = transactionCellStatsForRoots(false, virtual)
	assertProofBoundaryError(t, err)

	assertProofBoundaryError(t, transactionSendBoundaryCheck(math.MaxUint64, nil, virtual, nil, transactionOutboundLayout{bodyInRef: true}))

	// The lazy placeholders of ordinary cells are not boundaries: the same
	// tree, lazy but complete, is walked to the end.
	complete := lazyParityWrapReload(t, body)
	if !complete.IsLazy() {
		t.Skip("lazy BOC loader materialized the reference eagerly")
	}
	scan = transactionMessageScan{limit: transactionUsage{cells: math.MaxUint64, bits: math.MaxUint64}}
	stats, err := scan.message(nil, complete, transactionOutboundLayout{bodyInRef: true})
	if err != nil {
		t.Fatalf("complete lazy body: %v", err)
	}
	if stats.usage.cells != 5 {
		t.Fatalf("complete lazy body has %d cells, want 5", stats.usage.cells)
	}
	usage, err := newTransactionUsageCollector().addCell(complete, false)
	if err != nil || usage.cells != 5 {
		t.Fatalf("collector over a complete lazy body = %+v, %v", usage, err)
	}
}
