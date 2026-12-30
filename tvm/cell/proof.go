package cell

import (
	"bytes"
	"encoding/binary"
	"fmt"
)

// ProofSkeleton describes the old manual Merkle proof selection tree.
//
// Deprecated: use NewMerkleProofBuilder with traced cell loads, or
// Cell.CreateUsageProof with CellUsageTree.
type ProofSkeleton struct {
	recursive bool
	branches  [4]*ProofSkeleton
}

// CreateProofSkeleton creates the old manual Merkle proof selection tree.
//
// Deprecated: use NewMerkleProofBuilder with traced cell loads, or
// Cell.CreateUsageProof with CellUsageTree.
func CreateProofSkeleton() *ProofSkeleton {
	return &ProofSkeleton{}
}

// ProofRef - include ref with index i to proof
//
// Deprecated: use NewMerkleProofBuilder with traced cell loads, or
// Cell.CreateUsageProof with CellUsageTree.
func (s *ProofSkeleton) ProofRef(i int) *ProofSkeleton {
	if s.branches[i] == nil {
		s.branches[i] = &ProofSkeleton{}
	}
	return s.branches[i]
}

// SetRecursive - include all underlying refs recursively in ordinary form to proof
//
// Deprecated: use NewMerkleProofBuilder with traced cell loads, or
// Cell.CreateUsageProof with CellUsageTree.
func (s *ProofSkeleton) SetRecursive() {
	s.recursive = true
}

// AttachAt - attach skeleton chain at specific ref slot
//
// Deprecated: use NewMerkleProofBuilder with traced cell loads, or
// Cell.CreateUsageProof with CellUsageTree.
func (s *ProofSkeleton) AttachAt(i int, sk *ProofSkeleton) {
	s.branches[i] = sk
}

// Merge - merge 2 proof chains in a single proof tree
//
// Deprecated: use NewMerkleProofBuilder with traced cell loads, or
// Cell.CreateUsageProof with CellUsageTree.
func (s *ProofSkeleton) Merge(sk *ProofSkeleton) {
	for i, v := range sk.branches {
		if v == nil {
			continue
		}

		if s.branches[i] == nil {
			s.branches[i] = v
			continue
		}

		if v.recursive {
			s.branches[i].SetRecursive()
			continue
		}
		s.branches[i].Merge(v)
	}
}

// Copy returns a shallow copy of the old manual Merkle proof selection tree.
//
// Deprecated: use NewMerkleProofBuilder with traced cell loads, or
// Cell.CreateUsageProof with CellUsageTree.
func (s *ProofSkeleton) Copy() *ProofSkeleton {
	return &ProofSkeleton{
		recursive: s.recursive,
		branches:  s.branches,
	}
}

// CreateProof creates a Merkle proof from the old manual proof skeleton.
//
// Deprecated: use NewMerkleProofBuilder with traced cell loads, or
// Cell.CreateUsageProof with CellUsageTree.
func (c *Cell) CreateProof(skeleton *ProofSkeleton) (*Cell, error) {
	if c == nil {
		return nil, fmt.Errorf("failed to generate Merkle proof: cell is nil")
	}
	if c.Level() != 0 {
		return nil, fmt.Errorf("failed to generate Merkle proof: level is not 0")
	}

	body, err := buildProofBody(c, skeleton, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to build proof for cell: %w", err)
	}
	return CreateMerkleProof(body)
}

func buildProofBody(c *Cell, skeleton *ProofSkeleton, merkleDepth int) (*Cell, error) {
	if c == nil {
		return nil, fmt.Errorf("cell is nil")
	}
	if skeleton == nil {
		skeleton = CreateProofSkeleton()
	}
	if skeleton.recursive && !c.IsVirtualized() {
		return c, nil
	}

	refCnt := c.refsCount()
	if !skeleton.recursive {
		for i := refCnt; i < len(skeleton.branches); i++ {
			if skeleton.branches[i] == nil {
				continue
			}
			return nil, fmt.Errorf("failed to peek %d ref: %w", i, ErrNoMoreRefs)
		}
	}
	if refCnt == 0 {
		return c, nil
	}

	var refsBuf [4]*Cell
	refs := refsBuf[:refCnt]
	refView := newCellRefView(c)
	childDepth := merkleChildDepth(c, merkleDepth)
	for i := 0; i < refCnt; i++ {
		ref, err := refView.boundaryRef(i)
		if err != nil {
			return nil, fmt.Errorf("failed to peek %d ref: %w", i, err)
		}

		var (
			next *Cell
		)
		if skeleton.recursive {
			ref, err = ref.load()
			if err != nil {
				return nil, fmt.Errorf("failed to load %d ref: %w", i, err)
			}
			next, err = buildProofBody(ref, skeleton, childDepth)
			if err != nil {
				return nil, fmt.Errorf("failed to proof %d ref: %w", i, err)
			}
		} else if skeleton.branches[i] != nil {
			ref, err = ref.load()
			if err != nil {
				return nil, fmt.Errorf("failed to load %d ref: %w", i, err)
			}
			next, err = buildProofBody(ref, skeleton.branches[i], childDepth)
			if err != nil {
				return nil, fmt.Errorf("failed to proof %d ref: %w", i, err)
			}
		} else {
			if ref.GetType() == PrunedCellType {
				next, err = materializePrunedBranchBoundary(ref)
				if err != nil {
					return nil, fmt.Errorf("failed to materialize pruned boundary %d ref: %w", i, err)
				}
			} else {
				next, err = createPrunedBranchFromCell(ref, childDepth+1)
				if err != nil {
					return nil, fmt.Errorf("failed to proof %d ref: %w", i, err)
				}
			}
		}
		refs[i] = next
	}

	rebuilt, _, err := refView.cloneWithRefs(refs, nil)
	if err != nil {
		return nil, err
	}
	return rebuilt, nil
}

func materializePrunedBranchBoundary(c *Cell) (*Cell, error) {
	if c == nil || c.GetType() != PrunedCellType || !c.IsLazy() || c.IsVirtualized() {
		return c, nil
	}

	levelMask := c.getLevelMask()
	data := c.data
	if levelMask.GetLevel() == 0 {
		levelMask = LevelMask{Mask: oneLevelMask(1)}
		data = append([]byte(nil), c.data...)
		data[1] = levelMask.Mask
	}

	out := &Cell{
		bitsSz: c.bitsSz,
		data:   data,
	}
	out.setSpecial(true)
	out.setLevelMask(levelMask)
	if err := validateBoundaryCell(out); err != nil {
		return nil, err
	}
	if err := out.calculateHashes(); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateMerkleProof wraps an already-built proof body into a MerkleProof
// special cell.
func CreateMerkleProof(body *Cell) (*Cell, error) {
	if body == nil {
		return nil, fmt.Errorf("failed to create Merkle proof: cell is nil")
	}

	builder := BeginCell()
	if err := builder.StoreUInt(uint64(MerkleProofCellType), 8); err != nil {
		return nil, fmt.Errorf("failed to store merkle proof type: %w", err)
	}
	if err := builder.StoreSlice(body.getHash(0), hashSize*8); err != nil {
		return nil, fmt.Errorf("failed to store merkle proof hash: %w", err)
	}
	if err := builder.StoreUInt(uint64(body.getDepth(0)), depthSize*8); err != nil {
		return nil, fmt.Errorf("failed to store merkle proof depth: %w", err)
	}
	if err := builder.StoreRef(body); err != nil {
		return nil, fmt.Errorf("failed to store merkle proof ref: %w", err)
	}
	return finalizeCellFromBuilder(builder, true)
}

func CheckProof(proof *Cell, hash []byte) error {
	_, err := UnwrapProof(proof, hash)
	return err
}

// CheckProofVirtualized checks the same commitment as UnwrapProofVirtualized.
// Virtualization is only needed when returning a view of the body.
func CheckProofVirtualized(proof *Cell, hash []byte) error {
	return CheckProof(proof, hash)
}

func UnwrapProof(proof *Cell, hash []byte) (*Cell, error) {
	if proof == nil {
		return nil, fmt.Errorf("failed to unpack Merkle proof: cell is nil")
	}
	if proof.Level() != 0 {
		return nil, fmt.Errorf("level of merkle proof must be zero")
	}

	if !proof.IsSpecial() || proof.RefsNum() != 1 || proof.BitsSize() != 280 ||
		Type(proof.data[0]) != MerkleProofCellType {
		return nil, fmt.Errorf("not a merkle proof cell")
	}

	if !bytes.Equal(hash, proof.data[1:33]) {
		return nil, fmt.Errorf("incorrect proof hash")
	}

	refView := newCellRefView(proof)
	body, err := refView.boundaryRef(0)
	if err != nil {
		return nil, fmt.Errorf("failed to load proof body: %w", err)
	}
	calcDepth := body.getDepth(0)
	if calcDepth != binary.BigEndian.Uint16(proof.data[33:]) {
		return nil, fmt.Errorf("incorrect proof depth")
	}

	// we unwrap level by 1 to correctly check proofs on pruned cells
	calcHash := body.getHash(0)
	if !bytes.Equal(hash, calcHash) {
		return nil, fmt.Errorf("incorrect proof")
	}
	return body, nil
}

func UnwrapProofVirtualized(proof *Cell, hash []byte) (*Cell, error) {
	body, err := UnwrapProof(proof, hash)
	if err != nil {
		return nil, err
	}
	return body.Virtualize(0), nil
}

// A view has a truncated mask, but its hashes and depths belong to
// the underlying cell. Historically an internal negative level selects
// the raw top. Public methods normalize that case to the visible top.
func (c *Cell) levelSource(level int) (*Cell, LevelMask) {
	mask := c.getLevelMask()
	if meta := c.meta; meta != nil && meta.viewLevel != 0 {
		c = meta.viewOf
		if level < 0 {
			mask = c.getLevelMask()
		}
	}
	return c, mask
}

func (c *Cell) getHash(level int) []byte {
	c, levelMask := c.levelSource(level)
	if levelMask.Mask == 0 && !c.IsSpecial() {
		return c.hash0[:]
	}
	hashIndex := levelMask.Apply(level).getHashIndex()
	if c.typ == cellTypeCachePruned || (c.typ == cellTypeCacheNone && c.IsSpecial() && c.GetType() == PrunedCellType) {
		prunedHashIndex := c.getLevelMask().getHashIndex()
		if hashIndex != prunedHashIndex {
			// return hash from data
			return c.data[2+(hashIndex*32) : 2+((hashIndex+1)*32)]
		}
		hashIndex = 0
	}

	return c.hashAt(hashIndex)
}

// calculateHashes - we are precalculating cell hashes during creation for safe read parallel access later
func (c *Cell) calculateHashes() error {
	var buf cellHashBuf
	return c.calculateHashesWith(&buf)
}

// calculateHashesWith is calculateHashes with caller-owned preimage scratch,
// so loops hashing many cells reuse one buffer instead of zeroing a new one
// per cell.
func (c *Cell) calculateHashesWith(buf *cellHashBuf) error {
	c.clearVirtualization()

	levelMask := c.getLevelMask()
	typ := c.resolveType()
	if levelMask.Mask == 0 && typ == OrdinaryCellType {
		c.clearExtraHashes()
		return c.calculateHashesOrdinary(buf)
	}

	totalHashCount := levelMask.getHashIndex() + 1
	hashCount := totalHashCount
	if typ == PrunedCellType {
		hashCount = 1
	}
	// pruned cells keep higher-level hashes in their payload, so only cells
	// with more than one computed hash need the extra hashes storage
	if hashCount <= 1 {
		c.clearExtraHashes()
	} else {
		meta := c.ensureMeta()
		if meta.extraHashes == nil {
			meta.extraHashes = new([3]Hash)
		}
		meta.extraDepths = [3]uint16{}
	}

	hashIndexOffset := totalHashCount - hashCount
	hashIndex := 0
	level := levelMask.GetLevel()
	isMerkle := typ == MerkleProofCellType || typ == MerkleUpdateCellType
	refCnt := c.refsCount()
	hashBuf := buf[:]

	for levelIndex := 0; levelIndex <= level; levelIndex++ {
		if !levelMask.IsSignificant(levelIndex) {
			continue
		}

		// A pruned mask can be sparse (for example 110), so payload hashes
		// must be skipped by their dense index rather than by level number.
		if hashIndex < hashIndexOffset {
			hashIndex++
			continue
		}

		dsc1, dsc2 := c.descriptors(levelMask.Apply(levelIndex))
		hashBuf[0], hashBuf[1] = dsc1, dsc2
		bufPos := 2

		if hashIndex == hashIndexOffset {
			if levelIndex != 0 && typ != PrunedCellType {
				return fmt.Errorf("invalid hash level state")
			}

			bufPos += c.SerializeBOCBodyTo(hashBuf[bufPos:])
		} else {
			if levelIndex == 0 || typ == PrunedCellType {
				return fmt.Errorf("invalid hash level state")
			}
			prevHashOff := hashIndex - hashIndexOffset - 1
			bufPos += copy(hashBuf[bufPos:], c.hashAt(prevHashOff))
		}

		childLevelIndex := levelIndex
		if isMerkle {
			childLevelIndex++
		}

		var depth uint16
		for i := 0; i < refCnt; i++ {
			childDepth := c.refs[i].getDepth(childLevelIndex)
			binary.BigEndian.PutUint16(hashBuf[bufPos:bufPos+depthSize], childDepth)
			bufPos += depthSize

			if childDepth > depth {
				depth = childDepth
			}
		}
		if refCnt > 0 {
			depth++
			if depth > maxDepth {
				return ErrCellDepthLimit
			}
		}

		for i := 0; i < refCnt; i++ {
			bufPos += copy(hashBuf[bufPos:], c.refs[i].getHash(childLevelIndex))
		}

		off := hashIndex - hashIndexOffset
		c.setDepthAt(off, depth)
		var sum Hash
		sumSHA256Padded(&sum, hashBuf, bufPos)
		c.setHashAt(off, sum[:])
		hashIndex++
	}

	return nil
}

// calculateHashesOrdinary is the fast path of calculateHashes for ordinary
// cells with a zero level mask: a single level-0 hash and depth.
func (c *Cell) calculateHashesOrdinary(buf *cellHashBuf) error {
	hashBuf := buf[:]
	hashBuf[0], hashBuf[1] = c.descriptors(LevelMask{})
	bufPos := 2 + c.SerializeBOCBodyTo(hashBuf[2:])

	refCnt := c.refsCount()
	var depth uint16
	for i := 0; i < refCnt; i++ {
		// A zero ordinary mask implies zero masks on all children.
		// Virtual views still resolve level 0 through the viewed cell.
		child := c.refs[i]
		childDepth := child.depth0
		if child.IsVirtualized() || child.flags&cellFlagLevelMaskMask != 0 {
			childDepth = child.getDepth(0)
		}
		binary.BigEndian.PutUint16(hashBuf[bufPos:bufPos+depthSize], childDepth)
		bufPos += depthSize

		if childDepth > depth {
			depth = childDepth
		}
	}
	if refCnt > 0 {
		depth++
		if depth > maxDepth {
			return ErrCellDepthLimit
		}
	}

	for i := 0; i < refCnt; i++ {
		child := c.refs[i]
		if child.IsVirtualized() || child.flags&cellFlagLevelMaskMask != 0 {
			bufPos += copy(hashBuf[bufPos:], child.getHash(0))
		} else {
			*(*Hash)(hashBuf[bufPos:]) = child.hash0
			bufPos += len(child.hash0)
		}
	}

	c.depth0 = depth
	sumSHA256Padded(&c.hash0, hashBuf, bufPos)
	return nil
}

func (c *Cell) getDepth(level int) uint16 {
	c, mask := c.levelSource(level)
	if mask.Mask == 0 && !c.IsSpecial() {
		return c.depth0
	}
	if uint(level) < _DataCellMaxLevel {
		mask.Mask &= 1<<uint(level) - 1
	}
	if c.typ == cellTypeCachePruned || c.typ == cellTypeCacheNone && c.IsSpecial() && c.GetType() == PrunedCellType {
		return c.prunedDepth(mask)
	}
	return c.depthAt(mask.getHashIndex())
}
