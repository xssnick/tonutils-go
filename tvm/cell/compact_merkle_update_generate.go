package cell

import (
	"encoding/binary"
	"fmt"
)

// compactMerkleUpdateLeafBits is the widest childless cell a compact update
// keeps whole instead of pruning: a pruned branch is 8+16+256 bits of its own.
const compactMerkleUpdateLeafBits = 8 + 16 + 256

// CompactMerkleUpdateBuild is a generated compact update together with what
// the block producer needs around it.
type CompactMerkleUpdateBuild struct {
	Update *Cell
	// Applied is the new state root as applying Update to the source rebuilds
	// it: every pruned subtree is the source's own cell. Nil unless requested.
	Applied *Cell
	// MemoCells is how many cells the destination walk memoised, the figure to
	// hand back as memoHint for the next build of the same shape.
	MemoCells int
	// OldBits is the length of the old-state bitmap in bits.
	OldBits int
	// OldVisited lists the hashes of the old-state cells whose bitmap bit is 1,
	// in bitmap order. Applying the update loads exactly these cells, so a
	// proof of the previous state that is meant to validate the update must
	// carry every one of them unpruned.
	OldVisited []Hash
}

// CreateCompactMerkleUpdate builds the compact state update from the recorded
// source tree to the destination root.
func (rs *ReadSet) CreateCompactMerkleUpdate(to *Cell) (*Cell, error) {
	build, err := rs.createCompactMerkleUpdate(to, false, 0, 1)
	return build.Update, err
}

// CreateCompactMerkleUpdateApplied is CreateCompactMerkleUpdate that also
// returns the applied destination root, the bitmap length and the old-state
// cells the bitmap opens. memoHint and parallelism are those of
// CreateMerkleUpdateAppliedSized; the two formats share the source graph and
// the destination walk and differ only in what stands for the old state.
//
// The right side follows the reference builder: a destination subtree the
// source holds becomes a pruned branch, except a loaded childless cell of at
// most 280 bits or of non-zero level, which is kept whole; a cell met again at
// another Merkle depth whose built form has a level becomes a pruned branch
// naming its first occurrence. The bitmap opens the strict ancestors of the
// subtrees pruned onto, one path per subtree. Like the classic update, the
// bytes depend on which source cells were resident, and on nothing else that
// is not part of the two states and the record.
//
// A *CompactMerkleUpdateTooBigError (errors.Is ErrCompactMerkleUpdateTooBig)
// carrying the bitmap length is returned when the bitmap would exceed
// CompactMerkleUpdateMaxOldBits; nothing bounds that during the build, so a
// producer has to treat it as "this block cannot be produced as is".
func (rs *ReadSet) CreateCompactMerkleUpdateApplied(
	to *Cell,
	memoHint int,
	parallelism ...int,
) (CompactMerkleUpdateBuild, error) {
	workers, err := merkleUpdateParallelism(parallelism)
	if err != nil {
		return CompactMerkleUpdateBuild{}, err
	}
	return rs.createCompactMerkleUpdate(to, true, memoHint, workers)
}

func (rs *ReadSet) createCompactMerkleUpdate(
	to *Cell,
	wantApplied bool,
	memoHint int,
	parallelism int,
) (CompactMerkleUpdateBuild, error) {
	dest, err := rs.buildMerkleUpdateDestination(to, wantApplied, true, memoHint, parallelism)
	if err != nil {
		return CompactMerkleUpdateBuild{}, err
	}

	body := dest.updateTo
	if dest.nestedMerkle.Load() {
		if body, err = compactMerkleUpdateRelink(body, dest.deferred, dest.arena); err != nil {
			return CompactMerkleUpdateBuild{}, fmt.Errorf("failed to build merkle update destination proof: %w", err)
		}
	}

	bitmap := dest.graph.compactOldBitmap()
	update, err := createCompactMerkleUpdate(rs.source, to, bitmap.bits, bitmap.size, body)
	if err != nil {
		return CompactMerkleUpdateBuild{}, err
	}

	return CompactMerkleUpdateBuild{
		Update:     update,
		Applied:    dest.applied,
		MemoCells:  dest.state.memoSize(),
		OldBits:    bitmap.size,
		OldVisited: bitmap.visited,
	}, nil
}

// createCompactMerkleUpdate assembles the update cell from the old-state
// bitmap and the destination proof body.
func createCompactMerkleUpdate(from, to *Cell, bitmap []byte, bitmapBits int, body *Cell) (*Cell, error) {
	oldCompact, err := packCompactOldBitmap(bitmap, bitmapBits)
	if err != nil {
		return nil, err
	}
	proof, err := CreateMerkleProof(body)
	if err != nil {
		return nil, err
	}

	var header [compactMerkleUpdateBits / 8]byte
	header[0] = compactMerkleUpdateTag
	copy(header[1:], from.getHash(0))
	copy(header[1+hashSize:], to.getHash(0))
	binary.BigEndian.PutUint16(header[1+2*hashSize:], from.getDepth(0))
	binary.BigEndian.PutUint16(header[1+2*hashSize+depthSize:], to.getDepth(0))

	builder := BeginCell()
	if err = builder.StoreSlice(header[:], compactMerkleUpdateBits); err != nil {
		return nil, fmt.Errorf("failed to store compact merkle update header: %w", err)
	}
	if err = builder.StoreRef(oldCompact); err != nil {
		return nil, fmt.Errorf("failed to store old compact ref: %w", err)
	}
	if err = builder.StoreRef(proof); err != nil {
		return nil, fmt.Errorf("failed to store new state proof ref: %w", err)
	}

	return finalizeCellFromBuilder(builder, false)
}

// packCompactOldBitmap chunks the bitmap into the Hashmap 32 the format
// stores: key i, value i:uint32 followed by up to 950 bits, every chunk but the
// last one full.
func packCompactOldBitmap(bitmap []byte, bitmapBits int) (*Cell, error) {
	if bitmapBits > CompactMerkleUpdateMaxOldBits {
		return nil, &CompactMerkleUpdateTooBigError{Bits: bitmapBits}
	}

	chunks := (bitmapBits + compactMerkleUpdateChunkBits - 1) / compactMerkleUpdateChunkBits
	items := make([]DictBulkKV, chunks)
	keys := make([]byte, 4*chunks)
	for i := range items {
		key := keys[4*i : 4*i+4]
		binary.BigEndian.PutUint32(key, uint32(i))

		off := i * compactMerkleUpdateChunkBits
		value := BeginCell()
		if err := value.StoreUInt(uint64(i), 32); err != nil {
			return nil, fmt.Errorf("failed to store old compact chunk index: %w", err)
		}
		if err := value.storeBitRange(bitmap, uint(off), uint(min(compactMerkleUpdateChunkBits, bitmapBits-off))); err != nil {
			return nil, fmt.Errorf("failed to store old compact chunk: %w", err)
		}
		items[i] = DictBulkKV{Key: key, Value: value}
	}

	dict, err := NewDictFromItems(32, items)
	if err != nil {
		return nil, fmt.Errorf("failed to build old_compact: %w", err)
	}

	return dict.AsCell(), nil
}

// compactOldBitmap is the old-state half of a compact update as the source
// graph yields it.
type compactOldBitmap struct {
	graph *sourceGraph
	// seen has one bit per graph node. Nodes are unique per hash, so this is
	// the walk's "each distinct hash once".
	seen    []uint64
	bits    []byte
	size    int
	visited []Hash
}

// compactOldBitmap walks the source the way applying the update will: in
// pre-order, every distinct subtree once, one bit each, descending exactly
// where the bit is 1. The bit is whether the node is a strict ancestor of a
// subtree the destination pruned onto, which is what the classic format ships
// as the body cells of its source proof.
//
// No cell is touched: a 1 node was read, so its references are the graph's
// edges, and a 0 node is not descended.
func (g *sourceGraph) compactOldBitmap() compactOldBitmap {
	kept := g.boundaryAncestors()
	walk := compactOldBitmap{
		graph:   g,
		seen:    make([]uint64, (len(g.nodes)+63)/64),
		bits:    make([]byte, 0, len(kept)/2+8),
		visited: make([]Hash, 0, len(kept)),
	}
	walk.visit(int32(len(g.nodes) - 1))

	return walk
}

func (w *compactOldBitmap) visit(idx int32) {
	word, bit := &w.seen[idx>>6], uint64(1)<<(idx&63)
	if *word&bit != 0 {
		return
	}
	*word |= bit

	node := &w.graph.nodes[idx]
	if w.size&7 == 0 {
		w.bits = append(w.bits, 0)
	}
	if !node.kept {
		w.size++
		return
	}
	w.bits[w.size>>3] |= 0x80 >> (w.size & 7)
	w.size++
	w.visited = append(w.visited, node.cell.HashKey())

	for _, child := range w.graph.edges[node.firstRef : node.firstRef+node.refCount] {
		w.visit(child)
	}
}

type compactRelinkEntry struct {
	cell        *Cell
	merkleDepth int
}

// compactMerkleUpdateRelink applies the one rule of the compact right side the
// shared destination walk does not: a cell met again at a Merkle depth other
// than the one it was first built at, whose built form has a level, is not
// emitted a second time but named by a pruned branch of level merkle_depth+1.
// Applying the update resolves that branch to the first occurrence, which it
// has finished by then because both walks go through the references in order.
//
// It only has work to do when the new state holds Merkle cells; the caller
// skips it otherwise. The walk is sequential on purpose: "first" is a property
// of the reference order, not of which worker got there.
//
// The shared walk memoises by hash and depth, so unlike the reference builder
// it has also built what lies below such a repeated cell. That is discarded
// here, and with it any position in deferred, where the walk stood below three
// nested Merkle cells on a source cell it could not cut a boundary for. One
// that is still reached is where the reference builder fails too.
func compactMerkleUpdateRelink(body *Cell, deferred map[Hash]struct{}, arena *proofCellArena) (*Cell, error) {
	relink := compactRelink{first: map[Hash]compactRelinkEntry{}, deferred: deferred, arena: arena}
	return relink.visit(body, 0)
}

type compactRelink struct {
	// first is keyed by the hash of the new-state cell a proof cell stands
	// for, which is the proof cell's hash at its Merkle depth.
	first    map[Hash]compactRelinkEntry
	deferred map[Hash]struct{}
	arena    *proofCellArena
}

func (r *compactRelink) visit(cell *Cell, merkleDepth int) (*Cell, error) {
	key := cell.HashKeyAt(merkleDepth)
	if merkleDepth >= _DataCellMaxLevel {
		// Only a deferred source cell has its hash in the set at this depth: it
		// stands in the body as itself, and a boundary cannot be here at all.
		if _, ok := r.deferred[key]; ok {
			return nil, errPrunedBranchLevel
		}
	}
	if entry, ok := r.first[key]; ok {
		if entry.merkleDepth == merkleDepth || entry.cell.Level() == 0 {
			return entry.cell, nil
		}
		if cell.refsCount() == 0 {
			// Already the form this depth needs: a boundary of this level, or
			// a childless cell kept whole.
			return cell, nil
		}
		return buildPrunedBranchFromCellAtDepth(cell, merkleDepth+1, merkleDepth, r.arena)
	}

	refCnt := cell.refsCount()
	if refCnt == 0 {
		r.first[key] = compactRelinkEntry{cell: cell, merkleDepth: merkleDepth}
		return cell, nil
	}

	var refsBuf [4]*Cell
	refs := refsBuf[:refCnt]
	childDepth := merkleChildDepth(cell, merkleDepth)
	changed := false
	for i := range refs {
		ref, err := r.visit(cell.refs[i], childDepth)
		if err != nil {
			return nil, err
		}
		refs[i] = ref
		changed = changed || ref != cell.refs[i]
	}

	result := cell
	if changed {
		var err error
		if result, err = cloneProofCellWithRefs(cell, newCellRefView(cell), refs, r.arena); err != nil {
			return nil, err
		}
	}
	r.first[key] = compactRelinkEntry{cell: result, merkleDepth: merkleDepth}

	return result, nil
}
