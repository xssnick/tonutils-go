package cell

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"sync"
)

// CompactMerkleUpdate is the Block.state_update format of global version 19:
//
//	compact_merkle_update#04 old_hash:bits256 new_hash:bits256 old_depth:uint16 new_depth:uint16
//	  old_compact:^Cell new:^(MERKLE_PROOF X) = CompactMerkleUpdate X;
//
// It is an ORDINARY cell whose first byte equals the type byte of the exotic
// MERKLE_UPDATE cell, so the two formats are told apart by the special flag
// alone. old_compact is a bare Hashmap 32 holding a bitmap: one bit per
// distinct old-state cell in pre-order, 1 meaning "descend". The right side is
// an ordinary Merkle proof of the new state whose level merkle_depth+1 pruned
// branches name cells of the old state, or cells defined earlier on the right
// side itself.
const (
	compactMerkleUpdateTag       = 0x04
	compactMerkleUpdateBits      = 8 + 2*hashSize*8 + 2*depthSize*8
	compactMerkleUpdateChunkBits = 950
	// CompactMerkleUpdateMaxOldBits bounds the old-state bitmap of one update.
	// Apply rejects a longer bitmap before touching the old state and the
	// generator refuses to emit one.
	CompactMerkleUpdateMaxOldBits = 2 << 20

	// compactMerkleUpdatePresize caps the bitmap length apply sizes its tables
	// from. The length is attacker-chosen up to the cap above; an honest block
	// is orders of magnitude below it, and a longer one pays for its tables as
	// the walks actually reach cells.
	compactMerkleUpdatePresize = 1 << 16

	// compactApplyCancelStride is how many old-state cells the apply descends
	// into between two looks at its context while those cells are in memory, a
	// power of two. The reference looks at its token on every cell. A cell that
	// has to be loaded gets the same here, because the load may wait on a store
	// and a look is nothing next to it. A resident cell costs the walk a few
	// hundred nanoseconds, of which a look on each would be a visible share, and
	// one look in 64 bounds the reaction to an ended context by 63 further
	// resident cells: microseconds.
	compactApplyCancelStride = 64
)

// Error classes of the state update helpers. Every error they return wraps
// exactly one of these, so a caller decides with errors.Is and never by text.
var (
	// ErrMerkleUpdateInvalid marks an update that is malformed or inconsistent
	// with the state it was applied to: the block carrying it is invalid.
	ErrMerkleUpdateInvalid = errors.New("invalid merkle update")
	// ErrMerkleUpdateRootMismatch marks a root that is not the one the update
	// header names (hash, depth or level). The update itself may be fine.
	ErrMerkleUpdateRootMismatch = errors.New("merkle update root mismatch")
	// ErrMerkleUpdateSourcePruned marks a bitmap bit that descends into a cell
	// the previous-state proof pruned. The verdict needs a cell the proof does
	// not carry, so the update cannot be checked against this proof.
	ErrMerkleUpdateSourcePruned = errors.New("merkle update descends into a pruned previous state cell")
	// ErrMerkleUpdateSourceLoad marks a previous-state cell that failed to
	// load. It is a local failure and says nothing about the update.
	ErrMerkleUpdateSourceLoad = errors.New("failed to load previous state cell")
	// ErrMerkleUpdateCanceled marks a compact apply interrupted through its
	// context. The error wraps the context's own error as well, and says
	// nothing about the update: the apply did not reach a verdict.
	ErrMerkleUpdateCanceled = errors.New("merkle update apply canceled")
	// ErrCompactMerkleUpdateTooBig is the class of the generator's failure when
	// the old-state bitmap would exceed CompactMerkleUpdateMaxOldBits. The
	// error itself is a *CompactMerkleUpdateTooBigError.
	ErrCompactMerkleUpdateTooBig = errors.New("too big old compact")
)

// CompactMerkleUpdateTooBigError reports the bitmap length the generator
// refused to emit. errors.Is(err, ErrCompactMerkleUpdateTooBig) holds for it.
type CompactMerkleUpdateTooBigError struct {
	// Bits is the length the bitmap would have had; the limit is
	// CompactMerkleUpdateMaxOldBits.
	Bits int
}

func (e *CompactMerkleUpdateTooBigError) Error() string {
	return fmt.Sprintf("%s: %d bits, limit %d", ErrCompactMerkleUpdateTooBig.Error(), e.Bits, CompactMerkleUpdateMaxOldBits)
}

func (e *CompactMerkleUpdateTooBigError) Is(target error) bool {
	return target == ErrCompactMerkleUpdateTooBig
}

// MerkleUpdateHeader is what both state update formats commit to about the
// two states.
type MerkleUpdateHeader struct {
	Compact  bool
	OldHash  Hash
	NewHash  Hash
	OldDepth uint16
	NewDepth uint16
}

func merkleUpdateInvalid(reason string) error {
	return fmt.Errorf("%w: %s", ErrMerkleUpdateInvalid, reason)
}

func merkleUpdateRootMismatch(reason string) error {
	return fmt.Errorf("%w: %s", ErrMerkleUpdateRootMismatch, reason)
}

// UnpackMerkleUpdateHeader reads and validates the header of a state update in
// either format, as AnyMerkleUpdate::unpack_validate_header does.
//
// A MERKLE_UPDATE special cell only has to be of level zero: its header fields
// were tied to its children when the cell was built, so the children are not
// consulted and may be pruned. A compact update is an ordinary cell whose
// header is free-form data, so the right child is loaded and must be a
// MERKLE_PROOF storing the same new hash and depth. That holds for an update
// reached through a virtualized proof too: there the right child has to be
// present in the proof, and a pruned one is ErrMerkleUpdateInvalid rather than
// a silently accepted header. old_compact is never loaded.
func UnpackMerkleUpdateHeader(update *Cell) (MerkleUpdateHeader, error) {
	update, err := update.load()
	if err != nil {
		return MerkleUpdateHeader{}, fmt.Errorf("%w: failed to load cell: %w", ErrMerkleUpdateInvalid, err)
	}
	if update.GetType() == MerkleUpdateCellType {
		if update.Level() != 0 {
			return MerkleUpdateHeader{}, merkleUpdateInvalid("update has non-zero level")
		}
		return readMerkleUpdateHeaderFields(update, false), nil
	}

	header, _, err := unpackCompactMerkleUpdateHeader(update)
	return header, err
}

// unpackCompactMerkleUpdateHeader validates the header of a loaded update cell
// that is not a MERKLE_UPDATE and returns it with the loaded right MERKLE_PROOF
// child, so that a caller going on into the right side loads it once.
func unpackCompactMerkleUpdateHeader(update *Cell) (MerkleUpdateHeader, *Cell, error) {
	if update.Level() != 0 {
		return MerkleUpdateHeader{}, nil, merkleUpdateInvalid("update has non-zero level")
	}
	if update.IsSpecial() {
		return MerkleUpdateHeader{}, nil, merkleUpdateInvalid("cell is special")
	}
	if update.bitsSz != compactMerkleUpdateBits || update.refsCount() != 2 {
		return MerkleUpdateHeader{}, nil, merkleUpdateInvalid("invalid cell size")
	}
	if update.data[0] != compactMerkleUpdateTag {
		return MerkleUpdateHeader{}, nil, merkleUpdateInvalid("invalid tag")
	}

	header := readMerkleUpdateHeaderFields(update, true)
	if header.OldDepth > maxDepth {
		return MerkleUpdateHeader{}, nil, merkleUpdateInvalid("too big old depth")
	}
	if header.NewDepth > maxDepth {
		return MerkleUpdateHeader{}, nil, merkleUpdateInvalid("too big new depth")
	}

	// A child pruned by a proof the update was reached through has the pruned
	// type here and is rejected.
	refs := newCellRefView(update)
	right, err := refs.viewRef(update.refs[1]).load()
	if err != nil {
		return MerkleUpdateHeader{}, nil, fmt.Errorf("%w: failed to load right subtree: %w", ErrMerkleUpdateInvalid, err)
	}
	if right.GetType() != MerkleProofCellType {
		return MerkleUpdateHeader{}, nil, merkleUpdateInvalid("right child is not MerkleProof")
	}
	if !bytes.Equal(header.NewHash[:], right.data[1:1+hashSize]) {
		return MerkleUpdateHeader{}, nil, merkleUpdateInvalid("new hash mismatch")
	}
	if header.NewDepth != binary.BigEndian.Uint16(right.data[1+hashSize:]) {
		return MerkleUpdateHeader{}, nil, merkleUpdateInvalid("new depth mismatch")
	}

	return header, right, nil
}

func readMerkleUpdateHeaderFields(update *Cell, compact bool) MerkleUpdateHeader {
	header := MerkleUpdateHeader{Compact: compact}
	copy(header.OldHash[:], update.data[1:])
	copy(header.NewHash[:], update.data[1+hashSize:])
	header.OldDepth = binary.BigEndian.Uint16(update.data[1+2*hashSize:])
	header.NewDepth = binary.BigEndian.Uint16(update.data[1+2*hashSize+depthSize:])

	return header
}

// MerkleUpdateNewRoot returns the new-state side of an update in either
// format as the update stores it (AnyMerkleUpdate::get_new_root_raw): the
// second reference of a MERKLE_UPDATE, the body of the right MERKLE_PROOF of
// a compact update. A compact header is validated on the way.
//
// In both formats the result is a tree at Merkle depth zero whose level
// merkle_depth+1 pruned branches stand for cells defined elsewhere, so
// Virtualize(0) of it is the new state as far as the block carries it. For
// the classic format every such branch names an old-state cell. A compact
// right side may also name a cell that the right side itself defines earlier
// in reference-order DFS at another Merkle depth (possible only when the state
// holds Merkle cells): a consumer turning boundaries into storage references
// must resolve the hash among the cells of this same update first, and must
// not treat every boundary as proof that the old state holds the hash.
// Nothing here checks the old-state bitmap; only an apply does.
func MerkleUpdateNewRoot(update *Cell) (*Cell, error) {
	update, err := update.load()
	if err != nil {
		return nil, fmt.Errorf("%w: failed to load cell: %w", ErrMerkleUpdateInvalid, err)
	}

	parent, index := update, 1
	if update.GetType() != MerkleUpdateCellType {
		if _, parent, err = unpackCompactMerkleUpdateHeader(update); err != nil {
			return nil, err
		}
		index = 0
	}

	refs := newCellRefView(parent)
	root, err := refs.viewRef(parent.refs[index]).load()
	if err != nil {
		return nil, fmt.Errorf("%w: failed to load new state root: %w", ErrMerkleUpdateInvalid, err)
	}

	return root, nil
}

// CheckOldRoot reports whether root is the state the update applies to
// (AnyMerkleUpdate::may_apply): its hash and depth must equal the header's.
// It reads nothing below root.
func (h MerkleUpdateHeader) CheckOldRoot(root *Cell) error {
	if !bytes.Equal(root.getHash(_DataCellMaxLevel), h.OldHash[:]) {
		return merkleUpdateRootMismatch("old root hash mismatch")
	}
	if root.getDepth(_DataCellMaxLevel) != h.OldDepth {
		return merkleUpdateRootMismatch("old root depth mismatch")
	}

	return nil
}

// CheckNewRoot reports whether root is the state the update produces
// (AnyMerkleUpdate::check_new_root).
func (h MerkleUpdateHeader) CheckNewRoot(root *Cell) error {
	if !bytes.Equal(root.getHash(_DataCellMaxLevel), h.NewHash[:]) {
		return merkleUpdateRootMismatch("new root hash mismatch")
	}
	if root.getDepth(_DataCellMaxLevel) != h.NewDepth {
		return merkleUpdateRootMismatch("new root depth mismatch")
	}

	return nil
}

// ApplyAnyMerkleUpdate applies a state update of either format, dispatching on
// the special flag as AnyMerkleUpdate::apply does. A compact update goes
// through ApplyCompactMerkleUpdate. For a MERKLE_UPDATE the old root is checked
// against the header first, which gives ErrMerkleUpdateRootMismatch its meaning
// for both formats; the rest is ApplyMerkleUpdate with its own untyped errors.
//
// ctx interrupts a compact apply only, as described at
// ApplyCompactMerkleUpdate. A MERKLE_UPDATE is applied to the end whatever ctx
// says: its walk is bounded by the source proof the update itself carries, and
// the reference gives MerkleUpdate::apply no cancellation token either.
func ApplyAnyMerkleUpdate(ctx context.Context, from, update *Cell) (*Cell, error) {
	loaded, err := update.load()
	if err != nil {
		return nil, fmt.Errorf("%w: failed to load cell: %w", ErrMerkleUpdateInvalid, err)
	}
	if !loaded.IsSpecial() {
		return ApplyCompactMerkleUpdate(ctx, from, loaded)
	}

	if loaded.GetType() == MerkleUpdateCellType && loaded.Level() == 0 && from.Level() == 0 {
		if err = readMerkleUpdateHeaderFields(loaded, false).CheckOldRoot(from); err != nil {
			return nil, err
		}
	}

	return ApplyMerkleUpdate(from, loaded)
}

// ApplyCompactMerkleUpdate applies a compact update to from and returns the
// new state root, accepting and rejecting exactly what
// CompactMerkleUpdate::apply does.
//
// from is walked in pre-order under the bitmap, each distinct hash once: a 0
// bit leaves the cell as the reference it was reached by, a 1 bit loads it and
// continues into its children. So a lazy previous state costs one load per 1
// bit and none otherwise, and a proof-virtualized one only has to carry the 1
// bit cells. Subtrees the update does not touch are from's own cells in the
// result; every other cell of the result owns its memory independently of the
// update. from must carry no trace.
//
// Every hash of the result is recomputed from content. That makes the verdict
// independent of how the update cell was obtained: nothing is taken on trust
// from it. Use ApplyCompactMerkleUpdateHinted when the precondition stated
// there is known to hold.
//
// ctx interrupts the walk of from, which is the part of an apply whose cost
// the update does not bound by its own size: a lazy previous state reads one
// cell from its store per 1 bit. It is looked at where the reference checks
// its cancellation token (CompactMerkleUpdateApply::dfs_from), ahead of a cell
// a 1 bit descends into — every such cell that has to be loaded, as the
// reference does, and among the resident ones the first and every
// compactApplyCancelStride-th after it — and nowhere else: an apply that got
// past the walk finishes, and one whose context ended loads nothing more. An
// interrupted apply returns no root and an error that wraps both
// ErrMerkleUpdateCanceled and ctx.Err().
//
// Errors wrap ErrMerkleUpdateInvalid (the update is malformed or inconsistent
// with from), ErrMerkleUpdateRootMismatch (from is not the root the header
// names), ErrMerkleUpdateSourcePruned (a 1 bit on a cell pruned by the
// previous-state proof), ErrMerkleUpdateSourceLoad (a previous-state cell
// failed to load) or ErrMerkleUpdateCanceled (ctx ended during the walk).
func ApplyCompactMerkleUpdate(ctx context.Context, from, update *Cell) (*Cell, error) {
	return applyCompactMerkleUpdate(ctx, from, update, false)
}

// ApplyCompactMerkleUpdateHinted is ApplyCompactMerkleUpdate without a single
// SHA-256: every hash of a rebuilt cell is taken from the right-side cell it
// was rebuilt from, which is what the reference implementation does, while
// level masks and depths are still derived from the substituted children.
//
// Precondition: the hashes of the update's cells were computed from their
// content. A tree parsed without BOCParseOptions.TrustedHashes, or built by
// this package, satisfies it; a tree parsed with TrustedHashes from bytes that
// are not trusted does not, and then a forged inline hash is carried into the
// new state unnoticed. The package has no per-cell marker for the difference,
// so it cannot check the precondition here and the choice is made by calling
// this function.
//
// Under the precondition the two functions return equal trees and equal
// verdicts: a substituted child is accepted only after its level mask and its
// hash and depth at every level matched the pruned branch that named it.
func ApplyCompactMerkleUpdateHinted(ctx context.Context, from, update *Cell) (*Cell, error) {
	return applyCompactMerkleUpdate(ctx, from, update, true)
}

func applyCompactMerkleUpdate(ctx context.Context, from, update *Cell, hinted bool) (*Cell, error) {
	if from.Level() != 0 {
		return nil, merkleUpdateRootMismatch("original root has non-zero level")
	}
	if err := assertUntracedApplyParent(from); err != nil {
		return nil, err
	}

	update, err := update.load()
	if err != nil {
		return nil, fmt.Errorf("%w: failed to load cell: %w", ErrMerkleUpdateInvalid, err)
	}
	header, right, err := unpackCompactMerkleUpdateHeader(update)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(from.getHash(_DataCellMaxLevel), header.OldHash[:]) {
		return nil, merkleUpdateRootMismatch("old hash mismatch")
	}
	if from.getDepth(_DataCellMaxLevel) != header.OldDepth {
		return nil, merkleUpdateRootMismatch("old depth mismatch")
	}

	// The Hashmap 32 bitmap is parsed exactly as Dictionary::check_for_each does
	// under CompactMerkleUpdate::unpack_old_compact: label encodings need not be
	// canonical, a fork must be nothing but its label and two references, and
	// the per-chunk rules are applied in key order.
	var oldCompact compactOldUnpack
	updateRefs := newCellRefView(update)
	if err = oldCompact.node(updateRefs.viewRef(update.refs[0]), 32, 0); err != nil {
		return nil, err
	}

	tables := acquireCompactApplyTables(int(oldCompact.total))
	defer tables.release()

	applier := compactMerkleUpdateApplier{
		compactApplyTables: tables,
		ctx:                ctx,
		chunks:             oldCompact.chunks,
		hinted:             hinted,
	}
	if err = applier.walkOld(from); err != nil {
		return nil, err
	}
	if applier.chunk != len(applier.chunks)-1 || applier.pos != applier.chunks[applier.chunk].bits {
		return nil, merkleUpdateInvalid("extra bits in old_compact")
	}

	rightRefs := newCellRefView(right)
	body, err := rightRefs.viewRef(right.refs[0]).load()
	if err != nil {
		return nil, fmt.Errorf("%w: failed to load cell: %w", ErrMerkleUpdateInvalid, err)
	}

	result, err := applier.build(body, 0)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(result.getHash(_DataCellMaxLevel), header.NewHash[:]) {
		return nil, merkleUpdateInvalid("new hash mismatch")
	}
	if result.getDepth(_DataCellMaxLevel) != header.NewDepth {
		return nil, merkleUpdateInvalid("new depth mismatch")
	}

	return result, nil
}

// compactOldChunk is the bitmap payload of one old_compact value: bits bits of
// data starting at bit off.
type compactOldChunk struct {
	data []byte
	off  uint32
	bits uint32
}

// compactApplyTables are the two hash tables of one apply.
type compactApplyTables struct {
	// known maps a hash to the cell standing for it: an old-state cell reached
	// by the bitmap walk, later overwritten by a right-side cell of the same
	// hash. The overwrite is what lets a boundary resolve to a body the block
	// carries when the previous-state proof holds only a pruned placeholder.
	known merkleUpdateHashTable[*Cell]
	// ready memoizes rebuilt right-side cells by their own top hash and the
	// Merkle depth they were rebuilt at.
	ready merkleUpdateVisitTable[*Cell]
}

// compactApplyTablesPool recycles the tables between applies. Allocating them
// per call was two thirds of an apply's bytes and, through the collector, a
// quarter of its CPU time.
var compactApplyTablesPool sync.Pool

// acquireCompactApplyTables returns empty tables sized for a bitmap of the
// given length. Every bitmap bit is one old cell in known, and the right side
// then adds its own cells to both tables. Measured on dictionary-shaped
// updates the right side holds about three cells for every four bits, so the
// bit count sizes both without a regrowth; nothing but capacity depends on it.
func acquireCompactApplyTables(bitmapBits int) *compactApplyTables {
	sized := min(bitmapBits, compactMerkleUpdatePresize)
	tables, _ := compactApplyTablesPool.Get().(*compactApplyTables)
	if tables == nil {
		tables = new(compactApplyTables)
	}
	tables.known.reset(2 * sized)
	tables.ready.reset(sized)

	return tables
}

// release drops every cell the tables point at and hands them back. Tables
// that an oversized bitmap grew past what the presize cap allows are left to
// the collector instead: the pool must not pin memory an attacker chose.
func (t *compactApplyTables) release() {
	if len(t.known.slots) > 8*compactMerkleUpdatePresize || len(t.ready.slots) > 8*compactMerkleUpdatePresize {
		return
	}

	clear(t.known.entries)
	clear(t.ready.entries)
	compactApplyTablesPool.Put(t)
}

type compactMerkleUpdateApplier struct {
	*compactApplyTables

	// ctx interrupts the old-state walk, which looks at it ahead of every cell
	// it has to load and otherwise once per compactApplyCancelStride cells it
	// descends into; descents counts them.
	ctx      context.Context
	descents uint32

	chunks []compactOldChunk
	// chunk and pos address the next bitmap bit. The reader moves to the next
	// chunk only when it needs a bit from it, so after the walk "every bit was
	// consumed" reads as: the last chunk is the current one and is exhausted.
	chunk int
	pos   uint32

	hinted bool
}

type compactOldUnpack struct {
	chunks []compactOldChunk
	total  uint32
	last   bool
}

func compactBit(data []byte, off uint32) uint32 {
	return uint32(data[off>>3]>>(7-off&7)) & 1
}

// compactBits reads up to 32 bits starting at bit off.
func compactBits(data []byte, off, n uint32) uint32 {
	var v uint32
	for i := uint32(0); i < n; i++ {
		v = v<<1 | compactBit(data, off+i)
	}
	return v
}

func (u *compactOldUnpack) node(c *Cell, n uint32, key uint32) error {
	node, err := c.load()
	if err != nil {
		return fmt.Errorf("%w: failed to load cell: %w", ErrMerkleUpdateInvalid, err)
	}
	if node.IsSpecial() {
		if node.GetType() == LibraryCellType {
			// The reference resolves a library cell through the VM state, of
			// which there is none where an update is applied.
			return merkleUpdateInvalid("failed to load library cell (no vm_state_interface available)")
		}
		return merkleUpdateInvalid("unexpected special cell")
	}

	data, size := node.data, uint32(node.bitsSz)
	const labelError = "error while parsing a dictionary node label"
	if size < 2 {
		return merkleUpdateInvalid(labelError)
	}

	// same is the repeated bit of an hml_same label plus two, zero otherwise.
	var off, length, same uint32
	lenBits := uint32(bits.Len32(n))
	switch compactBits(data, 0, 2) {
	case 0:
		off = 2
	case 1:
		off = 1
		for off < size && compactBit(data, off) == 1 {
			off++
		}
		length = off - 1
		if length > n || size-1 < 2*length+1 {
			return merkleUpdateInvalid(labelError)
		}
		off++
	case 2:
		if size-2 < lenBits {
			return merkleUpdateInvalid(labelError)
		}
		length = compactBits(data, 2, lenBits)
		off = 2 + lenBits
		if length > n || size-off < length {
			return merkleUpdateInvalid(labelError)
		}
	default:
		if size < 3+lenBits {
			return merkleUpdateInvalid(labelError)
		}
		same = 2 + compactBit(data, 2)
		length = compactBits(data, 3, lenBits)
		off = 3 + lenBits
		if length > n {
			return merkleUpdateInvalid(labelError)
		}
	}

	stored := length
	if same != 0 {
		stored = 0
	}
	if length < n && (size-off != stored || node.refsCount() != 2) {
		return merkleUpdateInvalid("invalid dictionary fork node")
	}

	if same != 0 {
		if length != 0 {
			key = key<<length | (same-2)*(1<<length-1)
		}
	} else {
		for i := uint32(0); i < length; i++ {
			key = key<<1 | compactBit(data, off+i)
		}
		off += length
	}

	if length == n {
		return u.leaf(node, off, key)
	}

	refs := newCellRefView(node)
	rest := n - length - 1
	if err = u.node(refs.viewRef(node.refs[0]), rest, key<<1); err != nil {
		return err
	}
	return u.node(refs.viewRef(node.refs[1]), rest, key<<1|1)
}

func (u *compactOldUnpack) leaf(node *Cell, off, key uint32) error {
	const prefix = "invalid old_compact format: "

	idx := uint32(len(u.chunks))
	size := uint32(node.bitsSz) - off
	if u.last {
		return merkleUpdateInvalid(prefix + "wrong slice size")
	}
	if key != idx {
		return merkleUpdateInvalid(prefix + "wrong key")
	}
	if size < 32 || compactBits(node.data, off, 32) != idx {
		return merkleUpdateInvalid(prefix + "wrong slice prefix")
	}

	size -= 32
	if size == 0 || size > compactMerkleUpdateChunkBits {
		return merkleUpdateInvalid(prefix + "wrong slice size")
	}
	if node.refsCount() != 0 {
		return merkleUpdateInvalid(prefix + "unexpected slice refs")
	}

	u.last = size < compactMerkleUpdateChunkBits
	u.total += size
	if u.total > CompactMerkleUpdateMaxOldBits {
		return merkleUpdateInvalid(prefix + "too big old compact")
	}
	u.chunks = append(u.chunks, compactOldChunk{data: node.data, off: off + 32, bits: size})

	return nil
}

// walkOld is the bitmap walk of the old state: every distinct hash consumes
// one bit, in pre-order, and only a 1 bit loads the cell.
func (a *compactMerkleUpdateApplier) walkOld(c *Cell) error {
	if _, added := a.known.index(c.HashKey(), c); !added {
		return nil
	}

	if a.chunk < len(a.chunks) && a.pos == a.chunks[a.chunk].bits {
		a.chunk++
		a.pos = 0
	}
	if a.chunk >= len(a.chunks) {
		return merkleUpdateInvalid("not enough bits in old_compact")
	}
	chunk := &a.chunks[a.chunk]
	visit := compactBit(chunk.data, chunk.off+a.pos)
	a.pos++
	if visit == 0 {
		return nil
	}

	// The reference checks its token at this very point (dfs_from), ahead of
	// the load that may go to a store. A cell that needs that load is looked at
	// every time, so no load follows the end of the context; a resident one
	// once per stride. The first descent looks either way, so an apply under a
	// context that is already over descends into nothing.
	if c.IsLazy() || a.descents&(compactApplyCancelStride-1) == 0 {
		if err := a.ctx.Err(); err != nil {
			return compactApplyCanceledError(err)
		}
	}
	a.descents++

	loaded, err := c.load()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMerkleUpdateSourceLoad, err)
	}
	if loaded.IsVirtualized() && loaded.rawCell().GetType() == PrunedCellType {
		return compactSourcePrunedError(c.HashKey())
	}

	refs := newCellRefView(loaded)
	for i := 0; i < int(refs.refCnt); i++ {
		if err = a.walkOld(refs.viewRef(loaded.refs[i])); err != nil {
			return err
		}
	}

	return nil
}

// The error constructors stay out of line so that the hash they format does
// not escape to the heap on every visited cell of the walks above.
func compactSourcePrunedError(hash Hash) error {
	return fmt.Errorf("%w: %x", ErrMerkleUpdateSourcePruned, hash[:])
}

func compactUnknownPrunedError(hash Hash) error {
	return fmt.Errorf("%w: unknown prunned branch %X", ErrMerkleUpdateInvalid, hash[:])
}

func compactApplyCanceledError(cause error) error {
	return fmt.Errorf("%w: %w", ErrMerkleUpdateCanceled, cause)
}

// build rebuilds one right-side cell at the given Merkle depth.
func (a *compactMerkleUpdateApplier) build(cell *Cell, merkleDepth int) (*Cell, error) {
	if cell.IsSpecial() && cell.GetType() == PrunedCellType {
		hash := cell.HashKeyAt(merkleDepth)
		if cell.Level() == merkleDepth+1 {
			ref, found := a.known.lookup(hash)
			if !found {
				return nil, compactUnknownPrunedError(hash)
			}
			if err := compareMerkleBoundaryCells(ref, ref.Level(), cell, merkleDepth); err != nil {
				return nil, fmt.Errorf("%w: %w", ErrMerkleUpdateInvalid, err)
			}
			return ref, nil
		}

		// A pruned branch of any other level is data of the new state. Its
		// hashes are recomputed like those of every other result cell: the
		// cached ones feed the hashes of everything above it.
		kept := cell.copyLeafWithOwnedData()
		if !a.hinted {
			if err := kept.calculateHashes(); err != nil {
				return nil, fmt.Errorf("%w: cell write error: %w", ErrMerkleUpdateInvalid, err)
			}
		}
		a.known.store(hash, kept)
		return kept, nil
	}

	key := merkleUpdateVisitKey{hash: cell.HashKey(), merkleDepth: merkleDepth}
	if ready, ok := a.ready.lookup(key); ok {
		return ready, nil
	}

	var result *Cell
	refView := newCellRefView(cell)
	if refView.refCnt == 0 {
		result = cell.copyLeafWithOwnedData()
		if !a.hinted {
			if err := result.calculateHashes(); err != nil {
				return nil, fmt.Errorf("%w: cell write error: %w", ErrMerkleUpdateInvalid, err)
			}
		}
	} else {
		var refsBuf [4]*Cell
		refs := refsBuf[:refView.refCnt]
		childDepth := merkleChildDepth(cell, merkleDepth)
		for i := range refs {
			ref, err := refView.viewRef(cell.refs[i]).load()
			if err != nil {
				return nil, fmt.Errorf("%w: failed to load cell: %w", ErrMerkleUpdateInvalid, err)
			}
			if refs[i], err = a.build(ref, childDepth); err != nil {
				return nil, err
			}
		}

		var err error
		if result, err = a.rebuild(cell, refs); err != nil {
			return nil, fmt.Errorf("%w: cell write error: %w", ErrMerkleUpdateInvalid, err)
		}
	}

	a.ready.store(key, result)
	a.known.store(cell.HashKeyAt(merkleDepth), result)

	return result, nil
}

// rebuild returns src with its references replaced by the rebuilt children.
// The level mask comes from the children, and for a Merkle cell the stored
// hashes and depths are checked against them.
func (a *compactMerkleUpdateApplier) rebuild(src *Cell, refs []*Cell) (*Cell, error) {
	// Cell and payload share one allocation of their own, and nothing of the
	// source's metadata is carried over: its hashes are replaced below, and its
	// view, loader and trace belong to the update the cell came from.
	raw := src.rawCell()
	cloned := newCellWithData(len(raw.data))
	data := cloned.data
	*cloned = *raw
	cloned.data = data
	copy(data, raw.data)
	cloned.meta = nil
	for i, ref := range refs {
		cloned.setRef(i, ref)
	}
	if err := cloned.refreshLevelMaskForRefs(); err != nil {
		return nil, err
	}
	if !a.hinted {
		return cloned, cloned.calculateHashes()
	}

	// Every boundary of level merkle_depth+1 below this cell is gone, so its
	// mask has no level above the Merkle depth and each remaining level's hash
	// is the right-side cell's hash at that same level.
	mask := cloned.getLevelMask()
	childShift := 0
	if cloned.IsSpecial() {
		childShift = 1
	}
	index := 0
	for level := 0; level <= mask.GetLevel(); level++ {
		if !mask.IsSignificant(level) {
			continue
		}

		var depth uint16
		for _, ref := range refs {
			depth = max(depth, ref.getDepth(level+childShift))
		}
		if depth >= maxDepth {
			return nil, ErrCellDepthLimit
		}

		cloned.setHashAt(index, src.getHash(level))
		cloned.setDepthAt(index, depth+1)
		index++
	}

	return cloned, nil
}
