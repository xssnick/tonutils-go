package cell

import (
	"errors"
	"math/bits"
)

// compactMerkleUpdateStatMaxDepth bounds the Merkle depth the estimator
// tracks: depths are kept as a bit set in one word.
const compactMerkleUpdateStatMaxDepth = 32

var (
	ErrCompactMerkleUpdateStatVirtualized = errors.New("unexpected virtualized cell")
	ErrCompactMerkleUpdateStatDepth       = errors.New("too big merkle depth")
)

// CompactMerkleUpdateRightStat estimates the serialized size of the right side
// of the compact update a block will carry, while the block is being built. It
// is the port of the reference CompactMerkleUpdateRightStat and the compact
// counterpart of CellStorageStat.AddProof: the roots of the state being
// assembled are added as they change, and the estimate only grows.
//
// Neither the old-state bitmap nor the update header is part of the estimate,
// as in the reference.
//
// A CompactMerkleUpdateRightStat is mutable and must have a single writer.
type CompactMerkleUpdateRightStat struct {
	read *ReadSet
	// source is the hash of the source root, which the source tree holds
	// whether or not anything read it.
	source  Hash
	entries merkleUpdateHashTable[compactRightStatEntry]
	total   uint64
	// recheckedAt is the record's size when Recheck last ran.
	recheckedAt int64
}

const (
	compactRightStatRoot uint8 = 1 << iota
	// compactRightStatTracked says the source tree holds this hash, so the
	// update names it by a pruned branch instead of carrying its body.
	//
	// The generator decides that by hash when the update is built, from a
	// record that grows during the collation: a cell built fresh and equal to
	// a source cell nobody had read around yet is costed as a body first and
	// becomes a boundary later. So the flag is asked for again on every visit
	// of an untracked entry and by Recheck, and it only ever turns on, as the
	// reference's tracked |= does. A body that was already descended stays
	// counted with what is below it: the estimate must not shrink.
	compactRightStatTracked
)

// compactRightStatEntry is what is known about one hash of the new state.
type compactRightStatEntry struct {
	// depths is the set of Merkle depths the hash was met at.
	depths uint32
	// incomingRefs counts the reference slots that point at the hash: once per
	// parent body, plus once for being a root.
	incomingRefs uint32
	// bodyBytes and pruneBytes are at most 142 and 140: 1023 data bits and
	// four references, four hashes with their depths.
	bodyBytes  uint8
	pruneBytes uint8
	flags      uint8
}

// NewCompactMerkleUpdateRightStat returns an estimator for updates generated
// from read.
func NewCompactMerkleUpdateRightStat(read *ReadSet) *CompactMerkleUpdateRightStat {
	return NewCompactMerkleUpdateRightStatSized(read, 0)
}

// NewCompactMerkleUpdateRightStatSized is NewCompactMerkleUpdateRightStat for a
// caller that knows roughly how many distinct cells the roots will reach:
// Cells() of the previous estimator of the same shape. Capacity only, and
// worth passing: grown from nothing, the table is four times the allocation.
func NewCompactMerkleUpdateRightStatSized(read *ReadSet, expectedCells int) *CompactMerkleUpdateRightStat {
	s := &CompactMerkleUpdateRightStat{read: read, source: read.Source().HashKey()}
	s.entries.init(max(64, min(expectedCells, storageSeenMaxPresizedCells)))

	return s
}

// Cells returns how many distinct hashes the estimator has met.
func (s *CompactMerkleUpdateRightStat) Cells() int {
	return len(s.entries.entries)
}

// EstimateSize returns the current estimate in bytes.
func (s *CompactMerkleUpdateRightStat) EstimateSize() uint64 {
	return s.total
}

// size is the reference per-entry arithmetic, in wrapping 32-bit words.
func (e *compactRightStatEntry) size() uint32 {
	tracked := e.flags&compactRightStatTracked != 0
	depthCount := uint32(bits.OnesCount32(e.depths))
	forms := depthCount
	if tracked && depthCount > 1 {
		forms++
	}
	forms = min(e.incomingRefs, forms)

	first := uint32(e.bodyBytes)
	if tracked {
		first = max(first, uint32(e.pruneBytes))
	}

	return first + (forms-1)*uint32(e.pruneBytes)
}

// held reports whether the source tree holds hash as far as the record
// knows now.
func (s *CompactMerkleUpdateRightStat) held(hash Hash) bool {
	if _, held := s.read.Prunable(hash); held {
		return true
	}
	return hash == s.source
}

// Recheck asks the source again about every cell so far costed as a body, and
// costs the ones it now holds as the pruned branches the generator will emit
// for them. AddRoot does that only for the cells its walk reaches, and it does
// not walk below a cell it has already seen; a cell built equal to a source
// cell before anything around that source cell was read is otherwise left at
// its body size, which may be smaller than a pruned branch. Call it before a
// size decision that has to hold for the generated update. It costs one
// lookup per body cell, and nothing when the record has not grown since the
// previous call.
func (s *CompactMerkleUpdateRightStat) Recheck() {
	recorded := s.read.recorded.Load()
	if recorded == s.recheckedAt {
		return
	}
	s.recheckedAt = recorded

	for i := range s.entries.entries {
		entry := &s.entries.entries[i]
		if entry.value.flags&compactRightStatTracked != 0 || !s.held(entry.hash) {
			continue
		}

		s.total -= uint64(entry.value.size())
		entry.value.flags |= compactRightStatTracked
		s.total += uint64(entry.value.size())
	}
}

// AddRoot accounts for a root of the state being built. A nil root — an empty
// dictionary — contributes nothing.
//
// Cells the source tree holds are never loaded or descended; a cell outside it
// is loaded once per Merkle depth it is met at, whatever number of references
// lead to it.
func (s *CompactMerkleUpdateRightStat) AddRoot(root *Cell) error {
	if root == nil {
		return nil
	}

	idx, _ := s.entries.index(root.HashKey(), compactRightStatEntry{})
	entry := &s.entries.entries[idx].value
	newRef := entry.flags&compactRightStatRoot == 0
	entry.flags |= compactRightStatRoot

	return s.walk(root, 0, newRef)
}

func (s *CompactMerkleUpdateRightStat) walk(c *Cell, merkleDepth uint32, newRef bool) error {
	if c.IsVirtualized() {
		return ErrCompactMerkleUpdateStatVirtualized
	}
	if merkleDepth >= compactMerkleUpdateStatMaxDepth {
		return ErrCompactMerkleUpdateStatDepth
	}

	hash := c.HashKey()
	idx, _ := s.entries.index(hash, compactRightStatEntry{})
	entry := &s.entries.entries[idx].value

	// The reference de-duplicates loaded cells by object and unloaded ones by
	// hash and depth. With the tracked flag a property of the hash the two
	// coincide: a second object of the same hash at the same depth can only
	// re-touch entries with nothing new to add.
	depthBit := uint32(1) << merkleDepth
	tracked := entry.flags&compactRightStatTracked != 0
	turned := !tracked && s.held(hash)
	var loaded *Cell
	if !tracked && !turned && entry.depths&depthBit == 0 {
		var err error
		if loaded, err = c.load(); err != nil {
			return err
		}
	}

	s.total -= uint64(entry.size())
	if turned {
		entry.flags |= compactRightStatTracked
	}
	entry.pruneBytes = uint8(4 + c.getLevelMask().getHashesCount()*(hashSize+depthSize))
	firstBody := loaded != nil && entry.bodyBytes == 0
	if firstBody {
		entry.bodyBytes = uint8((int(loaded.bitsSz)+23)>>3 + loaded.refsCount()*3)
	}
	entry.depths |= depthBit
	if newRef {
		entry.incomingRefs++
	}
	s.total += uint64(entry.size())

	if loaded == nil {
		return nil
	}

	// entry is not used below: the recursion may grow the table.
	childDepth := uint32(merkleChildDepth(loaded, int(merkleDepth)))
	for _, ref := range loaded.rawRefs() {
		if err := s.walk(ref, childDepth, firstBody); err != nil {
			return err
		}
	}

	return nil
}
