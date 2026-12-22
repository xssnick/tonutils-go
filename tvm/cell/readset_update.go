package cell

import (
	"fmt"
	"sync"
	"sync/atomic"
)

// CreateMerkleUpdate builds the state update from the recorded source tree to the
// destination root the caller assembled.
//
// It replaces CellUsageTree.CreateMerkleUpdate. The destination walk decides
// whether a subtree may be replaced by a boundary onto the predecessor, and that
// decision is the one place the two implementations differ. The old one asked a
// path-keyed arena and then spent three indexes and a mark mode establishing
// whether the answer could be trusted, because a rebuilt cell inherits the trace of
// the path it came from. This one asks whether the subtree's hash was read. A hash
// is not inherited, so there is nothing left to disambiguate.
func (rs *ReadSet) CreateMerkleUpdate(to *Cell) (*Cell, error) {
	updateFrom, updateTo, _, _, err := rs.createMerkleUpdateRaw(to, false, 0, 1)
	if err != nil {
		return nil, err
	}
	return CreateMerkleUpdate(updateFrom, updateTo)
}

// CreateMerkleUpdateApplied returns the update together with the destination root
// as ApplyMerkleUpdate would rebuild it: every pruned subtree is the predecessor's
// own cell, so the new root shares memory with the resident state instead of
// duplicating it.
//
// Producing both here is what makes it cheap. Applying an update afterwards has to
// rediscover which source subtree stands behind each boundary by walking the whole
// source proof; the walk that decided to prune them already knew.
func (rs *ReadSet) CreateMerkleUpdateApplied(to *Cell) (*Cell, *Cell, error) {
	update, applied, _, err := rs.CreateMerkleUpdateAppliedSized(to, 0)
	return update, applied, err
}

// CreateMerkleUpdateAppliedSized is CreateMerkleUpdateApplied for a caller that
// can estimate how many cells the destination walk will memoise, and reports
// what it actually memoised so the caller can estimate the next one.
//
// The count is worth carrying because nothing else at hand predicts it. It is
// the size of the destination proof, which tracks how much of the state the
// block rewrote — across mainnet blocks it moved by an eighth while the read set
// moved by a factor of two — so sizing the memo from the record's size, the only
// figure this call used to have, asks for twice the table the walk fills.
//
// Capacity only. The memo holds cells for the duration of one walk and is
// dropped with it; the estimate cannot reach the produced update. parallelism
// is optional and defaults to one. Larger values bound branch workers exactly
// like augmented bulk dictionary mutations; small proofs remain sequential.
func (rs *ReadSet) CreateMerkleUpdateAppliedSized(
	to *Cell,
	memoHint int,
	parallelism ...int,
) (*Cell, *Cell, int, error) {
	workers, err := merkleUpdateParallelism(parallelism)
	if err != nil {
		return nil, nil, 0, err
	}
	updateFrom, updateTo, applied, memoUsed, err := rs.createMerkleUpdateRaw(to, true, memoHint, workers)
	if err != nil {
		return nil, nil, 0, err
	}
	update, err := CreateMerkleUpdate(updateFrom, updateTo)
	if err != nil {
		return nil, nil, 0, err
	}
	return update, applied, memoUsed, nil
}

func merkleUpdateParallelism(values []int) (int, error) {
	if len(values) == 0 {
		return 1, nil
	}
	if len(values) != 1 || values[0] <= 0 {
		return 0, fmt.Errorf("parallelism must be one positive value")
	}

	return values[0], nil
}

func (rs *ReadSet) createMerkleUpdateRaw(
	to *Cell,
	wantApplied bool,
	memoHint int,
	parallelism int,
) (*Cell, *Cell, *Cell, int, error) {
	dest, err := rs.buildMerkleUpdateDestination(to, wantApplied, false, memoHint, parallelism)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	updateFrom, err := rs.buildMerkleUpdateSource(dest)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	return updateFrom, dest.updateTo, dest.applied, dest.state.memoSize(), nil
}

// merkleUpdateDestination is the half of an update build both formats share:
// the source graph, and the destination proof body pruned onto it.
type merkleUpdateDestination struct {
	graph       *sourceGraph
	state       *merkleProofPruneBuildState
	arena       *proofCellArena
	updateTo    *Cell
	applied     *Cell
	parallelism int
	// nestedMerkle says the destination walk went below a Merkle cell of the
	// new state. Only the compact build records it.
	nestedMerkle atomic.Bool
	// deferred holds the hashes of source cells the compact destination walk
	// pruned below three nested Merkle cells, where no boundary exists. Empty
	// for any state that does not nest Merkle cells that deep.
	deferredMu sync.Mutex
	deferred   map[Hash]struct{}
}

// deferDeepBoundary records a source cell left unopened in the compact proof
// body in place of a boundary of level four.
func (d *merkleUpdateDestination) deferDeepBoundary(hash Hash) {
	d.deferredMu.Lock()
	if d.deferred == nil {
		d.deferred = map[Hash]struct{}{}
	}
	d.deferred[hash] = struct{}{}
	d.deferredMu.Unlock()
}

// buildMerkleUpdateDestination walks the source once and builds the
// destination proof body. compact selects the leaf rule of the compact format.
func (rs *ReadSet) buildMerkleUpdateDestination(
	to *Cell,
	wantApplied bool,
	compact bool,
	memoHint int,
	parallelism int,
) (*merkleUpdateDestination, error) {
	if rs == nil || rs.source == nil {
		return nil, fmt.Errorf("failed to build merkle update: no source tree")
	}
	if to == nil {
		return nil, fmt.Errorf("failed to build merkle update: destination is nil")
	}
	from := rs.source
	if from.Level() != 0 || to.Level() != 0 {
		return nil, fmt.Errorf("roots have non-zero level")
	}
	dest := &merkleUpdateDestination{}

	// Building an update must not widen the record: a cell recorded during this
	// call would grow the proof taken afterwards past the size the block was
	// already admitted against. That used to be enforced by muting the recorder
	// (IgnoreReads) around the whole call, which was sound while nothing else
	// could be reading — but the mute is a property of the set, not of this
	// goroutine, and a recorder running concurrently under a deferred-recording
	// window had its reads silently swallowed by it. Today the guarantee is
	// structural instead: both walks below descend through raw cell fields and
	// resolved table entries (recordedCell), never through a traced parse, so
	// there is no read here to mute. TestCreateMerkleUpdateDoesNotWidenTheRecord
	// pins that — if a traced parse ever gets back into these walks, that test
	// fails before a golden does.

	// Being recorded is not evidence that a subtree may be pruned onto. A cell the
	// transition rebuilt inherits the trace of the cell it was derived from and is
	// therefore recorded, even though the source tree never held it; pruning a
	// destination subtree onto such a hash emits a boundary the source proof cannot
	// expose, and applying the update then fails on an unknown pruned branch. So
	// the source is walked once, and only what it really contains may be pruned
	// onto — the same walk that later says which cells the source proof carries.
	graph, graphErr := rs.buildSourceGraph(parallelism)
	if graphErr != nil {
		return nil, graphErr
	}

	prune := func(_ *Cell, merkleDepth int, hash Hash) (*Cell, bool, error) {
		if compact && merkleDepth != 0 && !dest.nestedMerkle.Load() {
			dest.nestedMerkle.Store(true)
		}
		source, idx, known := graph.held(hash)
		if !known {
			return nil, false, nil
		}
		// A childless cell is never replaced by a boundary: a pruned branch carries
		// a hash and a depth, which is more than such a cell weighs, so leaving it
		// ordinary is the smaller update. That is a size trade and nothing more,
		// and it is only on offer for a cell whose children are already known.
		//
		// An unresolved predecessor reference is not such a cell. It reports no
		// references because a placeholder stands in for the subtree rather than
		// holding it — not because the subtree behind it is childless. So an
		// unresolved reference is pruned on the spot, which is precisely what a
		// boundary is for.
		//
		// The price of that is measured, not estimated. On the mainnet fixture a
		// store-shaped predecessor turns 213 childless cells into pruned
		// boundaries, and the block grows by 21,642 bytes — 30,816 B (+11.40% of
		// the block) with no filler accounts, 22,209 B at 10,000 accounts,
		// 21,642 B at 100,000. Three orders of magnitude above the couple of
		// dozen bytes this comment used to claim, and still the right trade:
		// believing the placeholder's report would spend 213 celldb reads on the
		// collation hot path to save that, and the read is the expensive half by
		// a wide margin.
		//
		// The reference decides identically, and for the same reason
		// (MerkleUpdate.cpp:228-240): its prune predicate gates the childless
		// check behind cell->is_loaded(), so only a loaded cell with
		// size_refs() == 0 suppresses the boundary; an unloaded ExtCell falls to
		// get_tree_node() and is pruned without ever being loaded.
		//
		// The count is the invariant, not the byte delta — the delta moves 42%
		// along the filler axis above while the 213 does not move at all — and
		// the count is what the collator's regression test pins. One consequence
		// has to be stated because it is easy to build a broken gate on: a block
		// collated over a lazy parent has a different RootHash and FileHash from
		// the same block collated over a resident one, since MerkleUpdate hashes
		// its children at level 1, i.e. by their pruned representation. Both
		// blocks are valid and each validates under either parent shape, so
		// anything that recollates and compares hashes must fix the parent shape
		// first.
		//
		// The compact format narrows the exception the way its reference
		// builder does (CompactMerkleUpdate.cpp:261-266): a loaded childless
		// cell stays whole only when a boundary would not be smaller, that is
		// with at most 280 data bits, or when it has a level of its own.
		if !source.IsLazy() && source.refsCount() == 0 &&
			(!compact || source.bitsSz <= compactMerkleUpdateLeafBits || source.Level() > 0) {
			return nil, false, nil
		}
		appliedSource := graph.markBoundary(idx, wantApplied)
		if !wantApplied {
			return nil, true, nil
		}
		return appliedSource, true, nil
	}

	// Both proofs end up inside the same update, so they are built from one arena
	// and released together with it.
	arena := &proofCellArena{}
	buildState := &merkleProofPruneBuildState{
		shouldPrune:   prune,
		wantApplied:   wantApplied,
		resolveLoaded: rs.recordedCell,
		arena:         arena,
		// The classic callback never declines a resident leaf, so the flag is
		// inert there. The compact one does, for a leaf of more than 280 bits,
		// and that leaf must become a boundary rather than be kept whole.
		pruneUnloadedLeaves: compact,
	}
	if compact {
		// The reference compact builder memoises by hash alone, so it does not
		// descend a cell it meets again at another Merkle depth and never
		// reaches what lies below it there. This walk memoises by hash and
		// depth and does descend; a boundary it cannot cut down there must not
		// fail a build the reference completes. The relink pass, which applies
		// the reference rule, fails the build if such a position survives it.
		buildState.deferDeepBoundary = dest.deferDeepBoundary
	}
	// The caller's estimate when there is one; the record's size otherwise, which
	// is the ceiling this walk used to be sized at unconditionally — it cannot
	// visit more cells than were read, but on a mainnet block it visits about a
	// third of them.
	memoSize := rs.Size()
	if memoHint > 0 {
		memoSize = memoHint
	}
	if memoSize < proofParallelMinCells {
		parallelism = 1
	}
	graph.parallel = parallelism > 1
	buildState.memoHint = memoSize
	buildState.parallelism = parallelism
	if parallelism > 1 {
		buildState.parallel = newProofParallelCache(memoSize)
		// See CreateHashUsageProofResolvedSizedParallel: one entry slab for the
		// whole walk, where the per-branch hints only plan workers.
		buildState.built.slab = newProofBuildSlab(memoSize)
	} else {
		buildState.built.init(memoSize)
	}
	// Both proofs prune the same subtree roots — that is what makes them a pair —
	// so the boundaries the destination walk builds are handed to the source walk
	// instead of being built a second time.
	//
	// Sized against the memo rather than the record: these are the boundaries of
	// the destination proof, a subset of what that walk memoises, and measured
	// over four block shapes they were 0.36-0.40 of it while the record was three
	// times the size of either. Half the memo covers the measured spread with room
	// left and is never reached, so the map is never rehashed.
	//
	// The compact format has no source proof to hand them to.
	if buildState.parallel == nil && !compact {
		buildState.prunedShared = make(map[proofBodyKey]*Cell, memoSize/2+1)
	}
	updateTo, applied, err := buildState.build(to, to.Level())
	if err != nil {
		return nil, fmt.Errorf("failed to build merkle update destination proof: %w", err)
	}

	dest.graph, dest.state, dest.arena = graph, buildState, arena
	dest.updateTo, dest.applied, dest.parallelism = updateTo, applied, parallelism
	return dest, nil
}

// buildMerkleUpdateSource builds the source proof body of a classic update
// over the boundaries the destination walk marked.
func (rs *ReadSet) buildMerkleUpdateSource(dest *merkleUpdateDestination) (*Cell, error) {
	graph, buildState, arena, parallelism := dest.graph, dest.state, dest.arena, dest.parallelism
	from := rs.source

	kept := graph.boundaryAncestors()
	sourceState := &proofBodyBuildState{
		arena:          arena,
		prunedShared:   buildState.prunedShared,
		prunedParallel: buildState.parallel,
	}
	if len(kept) > 0 {
		sourceState.cells = make(map[Hash]*Cell, len(kept))
		for _, idx := range kept {
			held := graph.nodes[idx].cell
			sourceState.cacheLoaded(held.HashKey(), held)
		}
	}
	sourceState.memoHint = len(kept)
	// The branch worker is withheld when the source handed the walk unresolved
	// placeholders, and this is a correctness gate rather than a tuning one.
	// Forking gives the branch its own build memo, so a subtree reached from
	// both sides is built twice; over a resident source the two builds agree and
	// the split is free, but over a lazy one they do not — a cell rebuilt from a
	// placeholder is not the cell rebuilt from the resolved instance, and the
	// source proof then depends on where the split happened to fall. Measured on
	// the mainnet fixture over a store-shaped predecessor, that made the update's
	// OLD side take three different values under three memo topologies while the
	// destination side, the collated data and the boundary set were identical.
	//
	// Residency is not a property of the block — the same predecessor is lazy or
	// resident depending on what earlier work materialized — so a block must not
	// be a function of it. The sequential build is the one both shapes agree on
	// and is what the pre-parallel implementation produced.
	//
	// It costs nothing where it applies, and the fork is kept where it pays.
	// Measured on the heavy mainnet collation as a paired A/B — the arms
	// alternate inside one process, because whole-collation timing on a loaded
	// host cannot resolve a change this size and separate series read as noise —
	// against the build_state_update stage rather than the whole build:
	//
	//	resident      2.70-2.76 ms forked against 3.29-3.30 ms sequential (+20-22%)
	//	store-shaped  3.55-3.56 ms forked against 3.50-3.56 ms sequential (-1.4..-0.2%)
	//
	// So the branch worker is worth a fifth of the stage over a resident source
	// and nothing at all over a lazy one, which is what makes this gate free.
	// The asymmetry is the pruning: over a store-shaped predecessor the childless
	// boundaries are pruned rather than rebuilt, so the source body has far less
	// left to split.
	//
	// The state update issues no cell loads of its own — counted over a
	// store-shaped predecessor, all 16,093 loads at repeat=1 and 22,004 at
	// repeat=3 came from execution and none from below createMerkleUpdateRaw —
	// so nothing here is overlapping I/O, and sequencing it cannot expose one.
	if parallelism > 1 && len(kept) >= proofParallelMinCells && !graph.sawLazyInstance() {
		sourceState.parallelism = parallelism
		sourceState.built = make(map[proofBodyKey]*Cell, 16)
	} else {
		sourceState.parallelism = 1
		sourceState.prepareBuiltCache()
	}
	updateFrom, err := buildRecordedProofBody(from, sourceState, from.Level())
	if err != nil {
		return nil, fmt.Errorf("failed to build merkle update source proof: %w", err)
	}
	return updateFrom, nil
}
