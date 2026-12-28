package cell

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"slices"

	"github.com/pierrec/lz4/v4"
)

const (
	kDecompressedSizeBytes     = 4
	kMUCellOrderInRoot         = 2
	maxImprovedStructureCells  = 1 << 20
	compressionDepthBalanceTag = 9
	maxDepthBalanceBytes       = 17 // 12 + 15*8 bits
)

type CompressionAlgorithm byte

const (
	CompressionBaselineLZ4 CompressionAlgorithm = iota
	CompressionImprovedStructureLZ4
	CompressionImprovedStructureLZ4WithState
)

type bitSpan struct {
	data      []byte
	bitOffset int
	bitLen    int
}

func (s bitSpan) Len() int {
	return s.bitLen
}

func (s bitSpan) Bit(i int) byte {
	if i < 0 || i >= s.bitLen {
		return 0
	}
	bit := s.bitOffset + i
	return (s.data[bit/8] >> (7 - uint(bit%8))) & 1
}

func (s bitSpan) Subspan(offset, ln int) bitSpan {
	if offset < 0 {
		offset = 0
	}
	if ln < 0 {
		ln = 0
	}
	if offset > s.bitLen {
		offset = s.bitLen
	}
	if offset+ln > s.bitLen {
		ln = s.bitLen - offset
	}
	return bitSpan{
		data:      s.data,
		bitOffset: s.bitOffset + offset,
		bitLen:    ln,
	}
}

func (s bitSpan) Bytes() []byte {
	if s.bitLen == 0 {
		return nil
	}

	if s.bitOffset%8 == 0 && s.bitLen%8 == 0 {
		start := s.bitOffset / 8
		end := start + s.bitLen/8
		out := make([]byte, end-start)
		copy(out, s.data[start:end])
		return out
	}

	out := make([]byte, (s.bitLen+7)/8)
	for i := 0; i < s.bitLen; i++ {
		if s.Bit(i) == 0 {
			continue
		}
		out[i/8] |= 1 << (7 - uint(i%8))
	}
	return out
}

type bitWriter struct {
	data   []byte
	bitLen int
}

func (w *bitWriter) Len() int {
	return w.bitLen
}

func (w *bitWriter) ensure(bits int) {
	needBytes := (w.bitLen + bits + 7) / 8
	if needBytes <= len(w.data) {
		return
	}

	newLen := len(w.data) * 2
	if newLen < 32 {
		newLen = 32
	}
	for newLen < needBytes {
		newLen *= 2
	}

	data := make([]byte, newLen)
	copy(data, w.data)
	w.data = data
}

func (w *bitWriter) WriteBit(bit byte) {
	w.ensure(1)
	if bit != 0 {
		w.data[w.bitLen/8] |= 1 << (7 - uint(w.bitLen%8))
	}
	w.bitLen++
}

func (w *bitWriter) WriteUint(value uint64, bits int) {
	if bits == 0 {
		return
	}

	w.ensure(bits)
	start := w.bitLen / 8
	shift := uint(w.bitLen) & 7
	if uint(bits)+shift <= 8 {
		w.data[start] |= byte(value<<(8-uint(bits))) >> shift
		w.bitLen += bits
		return
	}
	// A reference delta and its alignment fit in one word. As with
	// WriteBit the remaining output is initially zero.
	if bits <= 25 && len(w.data)-start >= 4 {
		word := binary.BigEndian.Uint32(w.data[start:])
		word |= uint32(value) << (32 - uint(bits)) >> shift
		binary.BigEndian.PutUint32(w.data[start:], word)
		w.bitLen += bits
		return
	}
	if shift == 0 && bits%8 == 0 {
		byteLen := bits / 8
		dst := w.data[w.bitLen/8 : w.bitLen/8+byteLen]
		for i := byteLen - 1; i >= 0; i-- {
			dst[i] = byte(value)
			value >>= 8
		}
		w.bitLen += bits
		return
	}

	var data [8]byte
	binary.BigEndian.PutUint64(data[:], value)
	appendBitRange(w.data, uint(w.bitLen), data[:], uint(64-bits), uint(bits))
	w.bitLen += bits
}

func (w *bitWriter) AppendSpan(span bitSpan) {
	if span.bitLen == 0 {
		return
	}

	w.ensure(span.bitLen)
	appendBitRange(w.data, uint(w.bitLen), span.data, uint(span.bitOffset), uint(span.bitLen))
	w.bitLen += span.bitLen
}

func (w *bitWriter) AlignByteZero() {
	for w.bitLen%8 != 0 {
		w.WriteBit(0)
	}
}

func (w *bitWriter) Bytes() []byte {
	return w.data[:(w.bitLen+7)/8]
}

type bitReader struct {
	data []byte
	pos  int
	size int
}

func newBitReader(data []byte) *bitReader {
	return &bitReader{data: data, size: len(data) * 8}
}

func (r *bitReader) BitsLeft() int {
	return r.size - r.pos
}

func (r *bitReader) ReadBit() (byte, error) {
	if r.BitsLeft() < 1 {
		return 0, fmt.Errorf("not enough bits to read")
	}
	bit := (r.data[r.pos/8] >> (7 - uint(r.pos%8))) & 1
	r.pos++
	return bit, nil
}

func (r *bitReader) ReadUint(bits int) (uint64, error) {
	if bits < 0 || bits > 64 {
		return 0, fmt.Errorf("unsupported uint width %d", bits)
	}
	if r.BitsLeft() < bits {
		return 0, fmt.Errorf("not enough bits to read")
	}
	if bits == 0 {
		return 0, nil
	}

	data := r.data[r.pos/8:]
	shift := uint(r.pos) & 7
	if uint(bits)+shift <= 8 {
		r.pos += bits
		return uint64(data[0] << shift >> (8 - uint(bits))), nil
	}
	// The final bytes may lack the lookahead, in which case read only
	// the bytes covered by the requested width.
	if bits <= 25 && len(data) >= 4 {
		r.pos += bits
		return uint64(binary.BigEndian.Uint32(data) << shift >> (32 - uint(bits))), nil
	}
	if shift == 0 && bits%8 == 0 {
		var v uint64
		for _, b := range data[:bits/8] {
			v = (v << 8) | uint64(b)
		}
		r.pos += bits
		return v, nil
	}

	var v uint64
	for i := 0; i < bits; i++ {
		v <<= 1
		v |= uint64((r.data[(r.pos+i)/8] >> (7 - uint((r.pos+i)%8))) & 1)
	}
	r.pos += bits
	return v, nil
}

func NeedStateForDecompression(data []byte) (bool, error) {
	if len(data) == 0 {
		return false, fmt.Errorf("can't check algorithm on empty data")
	}

	switch CompressionAlgorithm(data[0]) {
	case CompressionBaselineLZ4, CompressionImprovedStructureLZ4:
		return false, nil
	case CompressionImprovedStructureLZ4WithState:
		return true, nil
	default:
		return false, fmt.Errorf("unknown compression algorithm")
	}
}

func CompressBOC(roots []*Cell, algo CompressionAlgorithm, state *Cell) ([]byte, error) {
	return CompressBOCWithCellHint(roots, algo, state, 0)
}

// CompressBOCWithCellHint uses an estimated cell count to size the improved
// codec's graph. The hint only affects allocation, never the resulting bytes.
func CompressBOCWithCellHint(roots []*Cell, algo CompressionAlgorithm, state *Cell, cellsHint int) ([]byte, error) {
	if len(roots) == 0 {
		return nil, fmt.Errorf("cannot compress empty boc roots")
	}

	switch algo {
	case CompressionBaselineLZ4:
		return compressBaselineLZ4(roots)
	case CompressionImprovedStructureLZ4:
		return compressImprovedStructureLZ4(roots, false, maxImprovedStructureCells, cellsHint)
	case CompressionImprovedStructureLZ4WithState:
		return compressImprovedStructureLZ4(roots, true, 0, cellsHint)
	default:
		return nil, fmt.Errorf("unknown compression algorithm")
	}
}

func DecompressBOC(data []byte, maxSize int, state *Cell) ([]*Cell, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("can't decompress empty data")
	}

	if CompressionAlgorithm(data[0]) == CompressionBaselineLZ4 {
		return decompressBaselineLZ4(data[1:], maxSize)
	}

	work := acquireDecompressionScratch()
	defer work.release()

	graph, err := work.decompressStructureGraph(data, maxSize, state)
	if err != nil {
		return nil, err
	}
	return graph.roots(), nil
}

func compressBaselineLZ4(roots []*Cell) ([]byte, error) {
	work := acquireCompressionScratch()
	defer work.release()

	boc, err := AppendBOCWithOptions(work.raw[:0], roots, BOCSerializeOptions{WithCRC32C: true})
	if err != nil {
		return nil, fmt.Errorf("failed to serialize boc")
	}

	work.raw = boc
	return work.packet(boc, CompressionBaselineLZ4)
}

func decompressBaselineLZ4(compressed []byte, maxSize int) ([]*Cell, error) {
	if len(compressed) < kDecompressedSizeBytes {
		return nil, fmt.Errorf("boc decompression failed: input too small for header")
	}

	decompressedSize := int(binary.BigEndian.Uint32(compressed[:kDecompressedSizeBytes]))
	if decompressedSize <= 0 || decompressedSize > maxSize {
		return nil, fmt.Errorf("boc decompression failed: invalid decompressed size")
	}

	dst := make([]byte, decompressedSize)
	n, err := lz4.UncompressBlock(compressed[kDecompressedSizeBytes:], dst)
	if err != nil {
		return nil, fmt.Errorf("lz4 decompression failed: %w", err)
	}
	if n < 0 {
		return nil, fmt.Errorf("lz4 decompression failed")
	}
	return FromBOCMultiRootWithOptions(dst[:n], BOCParseOptions{AllowNonZeroLevelRoot: true})
}

func storeBitSpan(builder *Builder, span bitSpan) error {
	return builder.storeBitRange(span.data, uint(span.bitOffset), uint(span.bitLen))
}

func cellBits(c *Cell) bitSpan {
	return bitSpan{data: c.data, bitLen: int(c.bitsSz)}
}

func createPrunedBranchFromCell(source *Cell, newLevel int) (*Cell, error) {
	return createPrunedBranchInto(source, newLevel, _DataCellMaxLevel, nil)
}

// createPrunedBranchFromCellInto is createPrunedBranchFromCell for a boundary
// that belongs to a proof body being assembled, so it comes from that proof's
// arena instead of its own allocation.
func createPrunedBranchFromCellInto(source *Cell, newLevel int, arena *proofCellArena) (*Cell, error) {
	return createPrunedBranchInto(source, newLevel, _DataCellMaxLevel, arena)
}

// CreatePrunedBranch returns a pruned-branch boundary for source as seen at
// virtualLevel and bounded by newLevel. Loaded leaf cells are returned as-is.
func CreatePrunedBranch(source *Cell, newLevel, virtualLevel int) (*Cell, error) {
	return createPrunedBranchInto(source, newLevel, virtualLevel, nil)
}

func createPrunedBranchInto(source *Cell, newLevel, virtualLevel int, arena *proofCellArena) (*Cell, error) {
	virtualLevel = max(0, min(virtualLevel, _DataCellMaxLevel))
	if !source.IsLazy() && !source.IsVirtualized() && source.Level() <= virtualLevel && source.refsCount() == 0 {
		return materializePrunedBranchBoundary(source)
	}
	return buildPrunedBranchFromCellAtDepth(source, newLevel, virtualLevel, arena)
}

// prunedBranchCell packs a boundary cell with the payload it is built from.
// A boundary keeps its hashes in that payload rather than in cell metadata, so
// the two are allocated and freed together and nothing else ever points at one
// without the other.
type prunedBranchCell struct {
	c       Cell
	payload [2 + hashSize + depthSize]byte
}

// errPrunedBranchLevel is the failure of cutting a boundary below three nested
// Merkle cells: its level would be merkle_depth+1 = 4, and a cell has three.
var errPrunedBranchLevel = errors.New("pruned branch level exceeds 3")

func buildPrunedBranchFromCellAtDepth(source *Cell, newLevel, virtLevel int, arena *proofCellArena) (*Cell, error) {
	if newLevel > _DataCellMaxLevel {
		return nil, errPrunedBranchLevel
	}

	virtLevel = max(0, min(virtLevel, _DataCellMaxLevel))
	levelMask := source.getLevelMask().Apply(virtLevel)
	level := levelMask.GetLevel()
	if newLevel < level+1 {
		return nil, fmt.Errorf("invalid new pruned level")
	}

	hashesCount := levelMask.getHashesCount()
	// A boundary cut from a level-0 subtree carries one hash, which is every
	// boundary a merkle update or a usage proof emits; giving that case its
	// payload from the same object as the cell makes it one allocation instead
	// of two. Wider masks are rare enough to keep the plain slice.
	var (
		pruned *Cell
		data   []byte
	)
	if hashesCount == 1 {
		fused := arena.prunedBranch()
		pruned, data = &fused.c, fused.payload[:]
	} else {
		pruned = new(Cell)
		data = make([]byte, 2+hashesCount*(hashSize+depthSize))
	}
	data[0] = byte(PrunedCellType)
	data[1] = levelMask.Mask | oneLevelMask(newLevel)
	hashOff := 2
	depthOff := 2 + hashesCount*hashSize
	hashIndex := 0
	for i := 0; i <= level; i++ {
		if !levelMask.IsSignificant(i) {
			continue
		}
		copy(data[hashOff+hashIndex*hashSize:], source.getHash(i))
		binary.BigEndian.PutUint16(data[depthOff+hashIndex*depthSize:], source.getDepth(i))
		hashIndex++
	}

	pruned.bitsSz = uint16(len(data) * 8)
	pruned.data = data
	pruned.setSpecial(true)
	pruned.setLevelMask(LevelMask{Mask: data[1]})
	if err := validateBoundaryCell(pruned); err != nil {
		return nil, err
	}
	if err := pruned.calculateHashes(); err != nil {
		return nil, err
	}
	return pruned, nil
}

func oneLevelMask(level int) byte {
	if level == 0 {
		return 0
	}
	return 1 << (level - 1)
}

func (s *balanceDiffScratch) extractBalance(c *Cell, dst *big.Int) bool {
	// The empty label and zero depth take seven bits. The amount and the
	// absent extra currencies account for all the rest, so almost any other
	// cell, including a pruned branch, is rejected by its length.
	if c.bitsSz < 12 || c.data[0]&0xFE != 0 ||
		c.bitsSz != 12+8*(uint16(c.data[0]&1)<<3|uint16(c.data[1]>>5)) {
		return false
	}
	if err := c.BeginParseInto(&s.slice); err != nil {
		return false
	}
	if err := s.slice.SkipBits(7); err != nil {
		return false
	}
	if err := s.slice.loadBigCoinsInto(dst); err != nil {
		return false
	}
	// Reconstructing Grams always writes a minimal VarUInteger. Arbitrary
	// cell data with leading zero bytes must keep its exact encoding.
	if !s.legacyEncoding && int(c.bitsSz) != 12+8*((dst.BitLen()+7)/8) {
		return false
	}
	present, err := s.slice.LoadMaybeRefInto(&s.maybe)
	return err == nil && !present && s.slice.BitsLeft() == 0
}

type balanceDiffScratch struct {
	// Historical state-backed streams allowed a leading zero in a left balance.
	legacyEncoding bool
	slice          Slice
	maybe          Slice
	left           big.Int
	right          big.Int
	diff           big.Int
	// One running sum per active right-hand vertex, innermost last. A slot
	// keeps its words for the next vertex at the same depth. Address it by
	// index, since the stack can move while children are visited.
	sums []big.Int
}

func (s *balanceDiffScratch) process(left, right *Cell) *big.Int {
	if !s.extractBalance(left, &s.left) {
		return nil
	}
	if !s.extractBalance(right, &s.right) {
		return nil
	}
	return s.diff.Sub(&s.right, &s.left)
}

// A compressed payload references the original cell data. Only its bit
// length, type and pruned mask differ from the regular serializer's graph.
type compressionPayload struct {
	bits   uint16
	typ    Type
	pbMask byte
}

// The stack pops ordinary cells first, then special cells. Within each
// group the shortest payload comes first, with DFS index breaking ties.
func (p compressionPayload) leafKey() uint16 {
	if p.typ == OrdinaryCellType {
		return p.bits
	}
	return 1024 + p.bits
}

func orderCompressionLeaves(stack, tmp []uint32, payloads []compressionPayload) {
	if len(stack) < 128 {
		slices.SortFunc(stack, func(i, j uint32) int {
			if cmp := int(payloads[j].leafKey()) - int(payloads[i].leafKey()); cmp != 0 {
				return cmp
			}
			return int(j) - int(i)
		})
		return
	}

	// Cell payloads have at most 1023 bits. Each bucket is filled backwards
	// from its end so the lowest index will be popped first.
	var ends [2048]uint32
	for _, id := range stack {
		ends[payloads[id].leafKey()]++
	}
	n := uint32(len(stack))
	for i := range ends {
		size := ends[i]
		ends[i] = n
		n -= size
	}
	for _, id := range stack {
		key := payloads[id].leafKey()
		ends[key]--
		tmp[ends[key]] = id
	}
	copy(stack, tmp)
}

func (s *balanceDiffScratch) push() int {
	n := len(s.sums)
	if n == cap(s.sums) {
		s.sums = append(s.sums, big.Int{})
	} else {
		s.sums = s.sums[:n+1]
		s.sums[n].SetUint64(0)
	}
	return n
}

func (s *balanceDiffScratch) pop() {
	s.sums = s.sums[:len(s.sums)-1]
}

func (s *balanceDiffScratch) add(sum int, diff *big.Int) {
	if diff != nil && diff.Sign() != 0 {
		s.sums[sum].Add(&s.sums[sum], diff)
	}
}

func writeDepthBalanceGrams(builder *Builder, grams *big.Int) error {
	if grams == nil {
		return fmt.Errorf("grams is nil")
	}
	if err := builder.StoreUInt(0, 7); err != nil {
		return err
	}
	if err := builder.StoreBigCoins(grams); err != nil {
		return err
	}
	return builder.StoreDict(nil)
}

func isMerkleUpdateNode(isSpecial bool, pbLevelMask byte, prefix, suffix bitSpan) bool {
	if !isSpecial || pbLevelMask != 0 || prefix.Len()+suffix.Len() < 8 {
		return false
	}

	var firstByte byte
	for i := 0; i < 8; i++ {
		var bit byte
		if i < prefix.Len() {
			bit = prefix.Bit(i)
		} else {
			bit = suffix.Bit(i - prefix.Len())
		}
		firstByte = (firstByte << 1) | bit
	}
	return firstByte == byte(MerkleUpdateCellType)
}

func (work *decompressionScratch) decompressWithSizeHeader(compressed []byte, maxSize int) ([]byte, error) {
	if len(compressed) < kDecompressedSizeBytes {
		return nil, fmt.Errorf("boc decompression failed: input too small for header")
	}

	decompressedSize := int(binary.BigEndian.Uint32(compressed[:kDecompressedSizeBytes]))
	if decompressedSize <= 0 || decompressedSize > maxSize {
		return nil, fmt.Errorf("boc decompression failed: invalid decompressed size")
	}

	dst := compressionBuffer(&work.raw, decompressedSize)
	n, err := lz4.UncompressBlock(compressed[kDecompressedSizeBytes:], dst)
	if err != nil {
		return nil, fmt.Errorf("lz4 decompression failed: %w", err)
	}
	// reference decompression requires the payload to match the declared size
	// exactly
	if n != decompressedSize {
		return nil, fmt.Errorf("boc decompression failed: decompressed size mismatch")
	}
	return dst, nil
}

func compressImprovedStructureLZ4(roots []*Cell, compressMerkleUpdate bool, maxCells, cellsHint int) ([]byte, error) {
	const muRemoveSubtreeSums = true

	if len(roots) == 0 {
		return nil, fmt.Errorf("no root cells were provided for serialization")
	}
	for _, root := range roots {
		if root == nil {
			return nil, fmt.Errorf("cannot serialize a nil cell reference into a bag of cells")
		}
	}

	// A graph entry and its hash index cost considerably more than the wire
	// metadata. Cap the up-front reservation, then grow with actual cells.
	cellsHint = min(max(cellsHint, 0), bocScratchMaxRetainedCells)

	// Use the serializer's index and cell storage. The DFS order here is
	// specific to the compression format. The index never defines that order.
	work := acquireCompressionScratch()
	payloads := compressionBuffer(&work.payloads, cellsHint)[:0]
	scratch := acquireBOCScratch()
	graph := scratch.serializer.cellList[:0]
	if cap(graph) < cellsHint {
		graph = make([]bocSerializeItem, 0, cellsHint)
	}
	defer func() {
		scratch.serializer.cellList = graph
		releaseBOCScratch(scratch)
		work.payloads = payloads
		work.release()
	}()
	index := &scratch.index
	index.reset(cellsHint)
	rootIndexes := compressionBuffer(&work.roots, len(roots))
	var loaded cellLoadCache
	load := func(c *Cell) (*Cell, error) {
		if c.IsLazy() {
			return loadLazyPrunedRefCached(c, &loaded)
		}
		return c, nil
	}

	var mainMUHash Hash
	hasMainMUCell := false
	balanceScratch := balanceDiffScratch{legacyEncoding: compressMerkleUpdate}

	var buildGraph func(cell *Cell, underMULeft, underMURight bool, leftCell *Cell, sumDiffOut int) (int, error)
	buildGraph = func(cell *Cell, underMULeft, underMURight bool, leftCell *Cell, sumDiffOut int) (int, error) {
		if cell == nil {
			return 0, fmt.Errorf("error while importing a cell during serialization: cell is nil")
		}

		cell, err := load(cell)
		if err != nil {
			return 0, err
		}
		if leftCell != nil {
			leftCell, err = load(leftCell)
			if err != nil {
				return 0, err
			}
		}
		hash := cell.getHash(_DataCellMaxLevel)
		fp := bocHashFingerprint(hash)
		if idx, ok := index.get(fp, hash, cell, graph); ok {
			// Store the cell once, but account for each incoming edge with
			// the left-hand cell paired to this particular occurrence.
			if leftCell != nil && sumDiffOut >= 0 {
				balanceScratch.add(sumDiffOut, balanceScratch.process(leftCell, cell))
			}
			return int(idx), nil
		}

		currentCellID := len(graph)
		if maxCells > 0 && currentCellID >= maxCells {
			return 0, fmt.Errorf("boc compression failed: more than %d unique cells", maxCells)
		}
		if cell.IsVirtualized() {
			return 0, ErrVirtualizedCell
		}
		index.set(fp, uint32(currentCellID))

		typ := cell.GetType()
		if cell.IsSpecial() && typ == UnknownCellType {
			head := byte(0)
			if len(cell.data) > 0 {
				head = cell.data[0]
			}
			return 0, fmt.Errorf("invalid loaded cell data: unknown special cell, bits=%d refs=%d mask=%d head=%d", cell.bitsSz, cell.refsCount(), cell.getLevelMask().Mask, head)
		}

		refCnt := cell.refsCount()
		if refCnt > 4 {
			return 0, fmt.Errorf("invalid loaded cell data: too many refs")
		}

		payload := compressionPayload{bits: cell.bitsSz, typ: typ}
		if typ == PrunedCellType {
			if payload.bits < 16 {
				return 0, fmt.Errorf("invalid loaded cell data: pruned branch is shorter than header")
			}
			payload.bits -= 16
			payload.pbMask = cell.data[1]
		}
		if compressMerkleUpdate && underMULeft {
			payload.bits = 0
		}
		graph = append(graph, bocSerializeItem{cell: cell, refNum: uint8(refCnt)})
		payloads = append(payloads, payload)

		if muRemoveSubtreeSums && typ == MerkleUpdateCellType && hasMainMUCell && cell.HashKey() == mainMUHash {
			childLeftID, err := buildGraph(cell.ref(0), true, false, nil, -1)
			if err != nil {
				return 0, err
			}
			graph[currentCellID].refIdx[0] = uint32(childLeftID)

			childRightID, err := buildGraph(cell.ref(1), false, true, cell.ref(0), -1)
			if err != nil {
				return 0, err
			}
			graph[currentCellID].refIdx[1] = uint32(childRightID)
			return currentCellID, nil
		}

		if underMURight && leftCell != nil {
			balance := balanceScratch.push()
			leftRefCnt := leftCell.refsCount()
			for i := 0; i < refCnt; i++ {
				var pairedLeftChild *Cell
				if i < leftRefCnt {
					pairedLeftChild = leftCell.ref(i)
				}
				childID, err := buildGraph(cell.ref(i), false, true, pairedLeftChild, balance)
				if err != nil {
					return 0, err
				}
				graph[currentCellID].refIdx[i] = uint32(childID)
			}

			vertexDiff := balanceScratch.process(leftCell, cell)
			if !cell.IsSpecial() && vertexDiff != nil && balanceScratch.sums[balance].Cmp(vertexDiff) == 0 {
				payloads[currentCellID].bits = 0
				payloads[currentCellID].pbMask = compressionDepthBalanceTag
			}
			if sumDiffOut >= 0 {
				balanceScratch.add(sumDiffOut, vertexDiff)
			}
			balanceScratch.pop()
			return currentCellID, nil
		}

		for i := 0; i < refCnt; i++ {
			childID, err := buildGraph(cell.ref(i), underMULeft, underMURight, nil, -1)
			if err != nil {
				return 0, err
			}
			graph[currentCellID].refIdx[i] = uint32(childID)
		}
		return currentCellID, nil
	}

	for i, root := range roots {
		root, err := load(root)
		if err != nil {
			return nil, err
		}
		hasMainMUCell = false
		if root.refsCount() > kMUCellOrderInRoot {
			mainMUHash = root.ref(kMUCellOrderInRoot).HashKey()
			hasMainMUCell = true
		}

		rootID, err := buildGraph(root, false, false, nil, -1)
		if err != nil {
			return nil, err
		}
		rootIndexes[i] = rootID
	}

	nodeCount := len(graph)
	reverseStarts := compressionBuffer(&work.starts, nodeCount+2)
	clear(reverseStarts)
	for i := 0; i < nodeCount; i++ {
		for childIdx := 0; childIdx < int(graph[i].refNum); childIdx++ {
			child := graph[i].refIdx[childIdx]
			reverseStarts[child+1]++
		}
	}
	for i := 1; i < len(reverseStarts); i++ {
		reverseStarts[i] += reverseStarts[i-1]
	}
	reverseParents := compressionBuffer(&work.parents, reverseStarts[nodeCount])
	// Fill backwards so parents keep the same ascending order as the old
	// per-node append slices, while the cumulative ends turn into starts.
	for i := nodeCount - 1; i >= 0; i-- {
		for childIdx := int(graph[i].refNum) - 1; childIdx >= 0; childIdx-- {
			child := graph[i].refIdx[childIdx]
			reverseStarts[child+1]--
			reverseParents[reverseStarts[child+1]] = uint32(i)
		}
	}

	// Every node is pushed at most once. The active stack at the front
	// and the emitted nodes at the back cannot overlap.
	topoOrder := compressionBuffer(&work.order, nodeCount)
	rank := compressionBuffer(&work.rank, nodeCount)
	inDegree := compressionBuffer(&work.degree, nodeCount)
	stack := topoOrder[:0]
	for i := range graph {
		inDegree[i] = graph[i].refNum
		if inDegree[i] == 0 {
			stack = append(stack, uint32(i))
		}
	}
	if len(stack) == 0 {
		return nil, fmt.Errorf("cycle detected in cell references")
	}
	orderCompressionLeaves(stack, rank[:len(stack)], payloads)

	next := nodeCount
	for len(stack) > 0 {
		node := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		next--
		topoOrder[next] = node
		rank[node] = uint32(next)
		for _, parent := range reverseParents[reverseStarts[node+1]:reverseStarts[node+2]] {
			inDegree[parent]--
			if inDegree[parent] == 0 {
				stack = append(stack, parent)
			}
		}
	}
	if next != 0 {
		return nil, fmt.Errorf("invalid graph structure")
	}

	estimatedBits := 64 + len(rootIndexes)*32 + 14 // fixed headers and byte alignment
	maxDeltaBits := bits.Len32(uint32(nodeCount))
	for node := 0; node < nodeCount; node++ {
		// Metadata is at most 16 bits. Payload needs at most one marker byte,
		// and each edge carries its direct flag plus a bounded delta encoding.
		estimatedBits += 16 + int(payloads[node].bits) + 8 + int(graph[node].refNum)*(3+maxDeltaBits)
	}
	result := bitWriter{data: compressionBuffer(&work.raw, (estimatedBits+7)/8)}
	clear(result.data)
	result.WriteUint(uint64(len(rootIndexes)), 32)
	for _, rootIdx := range rootIndexes {
		result.WriteUint(uint64(rank[rootIdx]), 32)
	}

	result.WriteUint(uint64(nodeCount), 32)

	// Cell descriptors are byte-aligned. Each cell reserves two bytes
	// in the upper bound above, even if its length is implicit.
	pos := result.Len() / 8
	for _, node := range topoOrder {
		p := payloads[node]
		kind := p.pbMask
		if p.typ != OrdinaryCellType {
			kind++
		}
		refs := graph[node].refNum
		if p.typ == PrunedCellType && p.bits == 0 {
			if refs != 0 {
				return nil, fmt.Errorf("invalid graph structure")
			}
			refs = 1
		}
		result.data[pos] = kind<<4 | refs
		pos++
		if p.typ != PrunedCellType && kind != compressionDepthBalanceTag {
			if p.bits < 128 {
				result.data[pos] = 0x80 | byte(p.bits)
			} else {
				// Byte length 128 is represented by seven zero bits.
				result.data[pos] = byte(1+p.bits/8) & 0x7f
			}
			pos++
		}
	}
	result.bitLen = pos * 8

	for i := 0; i < nodeCount; i++ {
		node := topoOrder[i]
		for childIdx := 0; childIdx < int(graph[node].refNum); childIdx++ {
			child := graph[node].refIdx[childIdx]
			if rank[child] == uint32(i+1) {
				result.WriteBit(1)
			} else {
				result.WriteBit(0)
			}
		}
	}

	// Only small cells split their payload across the edge table. Pruned
	// branches have whole bytes, and balance markers have no payload.
	for _, node := range topoOrder {
		n := payloads[node].bits
		if n < 128 && n&7 != 0 {
			width := int(n & 7)
			result.WriteUint(uint64(graph[node].cell.data[0]>>(8-width)), width)
		}
	}

	for i := 0; i < nodeCount; i++ {
		node := topoOrder[i]
		if nodeCount <= i+3 {
			continue
		}
		for j := 0; j < int(graph[node].refNum); j++ {
			childRank := int(rank[graph[node].refIdx[j]])
			if childRank <= i+1 {
				continue
			}

			delta := childRank - i - 2
			requiredBits := bits.Len32(uint32(nodeCount - i - 3))
			availableBitsAfterFlag := 8 - ((result.Len() + 1) % 8)
			if requiredBits < availableBitsAfterFlag+1 {
				result.WriteUint(uint64(delta), requiredBits)
			} else if delta < (1 << availableBitsAfterFlag) {
				result.WriteUint(1, 1)
				result.WriteUint(uint64(delta), availableBitsAfterFlag)
			} else {
				result.WriteUint(0, 1)
				result.WriteUint(uint64(delta), requiredBits)
			}
		}
	}

	result.AlignByteZero()

	// A long cell starts with zero padding, one marker and the leading
	// fractional byte. The rest always occupies a whole number of bytes,
	// just like the suffix of a small cell.
	for _, node := range topoOrder {
		p := payloads[node]
		if p.bits == 0 {
			continue
		}
		src := graph[node].cell.data
		prefix := int(p.bits & 7)
		if p.typ == PrunedCellType {
			src = src[2:]
		} else if p.bits >= 128 {
			result.data[result.bitLen/8] = 1<<prefix | src[0]>>(8-prefix)
			result.bitLen += 8
		}
		span := bitSpan{data: src, bitLen: int(p.bits)}
		result.AppendSpan(span.Subspan(prefix, int(p.bits)-prefix))
	}

	algo := CompressionImprovedStructureLZ4
	if compressMerkleUpdate {
		algo = CompressionImprovedStructureLZ4WithState
	}
	return work.packet(result.Bytes(), algo)
}

// V2 stores a short prefix separately from the byte-aligned fragment.
// Keep offsets into the one decode buffer instead of two slice headers per
// node. The reconstructed cells never alias that buffer.
type decompressionPayload struct {
	prefixOffset int
	suffixOffset int
	suffixBits   uint16
	prefixBits   byte
	pbMask       byte
	small        bool
	special      bool
	depthBalance bool
}

func (p decompressionPayload) prefix(data []byte) bitSpan {
	return bitSpan{data: data, bitOffset: p.prefixOffset, bitLen: int(p.prefixBits)}
}

func (p decompressionPayload) suffix(data []byte) bitSpan {
	return bitSpan{data: data, bitOffset: p.suffixOffset, bitLen: int(p.suffixBits)}
}

func (work *decompressionScratch) decompressImprovedStructureLZ4Graph(compressed []byte, maxSize int, decompressMerkleUpdate bool, state *Cell) (*decompressedBOCGraph, error) {
	const (
		maxCellDataLengthBits = 1024
		noNode                = -1
	)

	if decompressMerkleUpdate && state == nil {
		return nil, fmt.Errorf("boc decompression failed: state is required for MU decompressing")
	}

	serialized, err := work.decompressWithSizeHeader(compressed, maxSize)
	if err != nil {
		return nil, err
	}

	reader := newBitReader(serialized)

	rootCount64, err := reader.ReadUint(32)
	if err != nil {
		return nil, fmt.Errorf("boc decompression failed: %w", err)
	}
	rootCount := int(rootCount64)
	if rootCount < 1 {
		return nil, fmt.Errorf("boc decompression failed: invalid root count")
	}
	if MaxBOCRoots > 0 && rootCount > MaxBOCRoots {
		return nil, fmt.Errorf("boc decompression failed: too many roots: %d > %d", rootCount, MaxBOCRoots)
	}
	if rootCount > len(serialized) {
		return nil, fmt.Errorf("boc decompression failed: invalid root count")
	}

	rootIndexes := compressionBuffer(&work.roots, rootCount)
	for i := 0; i < rootCount; i++ {
		val, err := reader.ReadUint(32)
		if err != nil {
			return nil, fmt.Errorf("boc decompression failed: %w", err)
		}
		rootIndexes[i] = int(val)
	}

	nodeCount64, err := reader.ReadUint(32)
	if err != nil {
		return nil, fmt.Errorf("boc decompression failed: %w", err)
	}
	nodeCount := int(nodeCount64)
	if nodeCount < 1 {
		return nil, fmt.Errorf("boc decompression failed: invalid node count")
	}
	nodeLimit := MaxBOCCells
	if !decompressMerkleUpdate && (nodeLimit <= 0 || nodeLimit > maxImprovedStructureCells) {
		nodeLimit = maxImprovedStructureCells
	}
	if nodeLimit > 0 && nodeCount > nodeLimit {
		return nil, fmt.Errorf("boc decompression failed: too many nodes: %d > %d", nodeCount, nodeLimit)
	}
	if nodeCount > len(serialized) {
		return nil, fmt.Errorf("boc decompression failed: incorrect node count provided")
	}
	for _, idx := range rootIndexes {
		if idx < 0 || idx >= nodeCount {
			return nil, fmt.Errorf("boc decompression failed: invalid root index")
		}
	}

	payloads := compressionBuffer(&work.payloads, nodeCount)
	cellRefsCnt := compressionBuffer(&work.refsCnt, nodeCount)
	hasDepthBalance := false
	bocGraph := compressionBuffer(&work.graph, nodeCount)
	clear(bocGraph)

	for i := 0; i < nodeCount; i++ {
		if reader.BitsLeft() < 8 {
			return nil, fmt.Errorf("boc decompression failed: not enough bits for cell metadata")
		}

		// Metadata starts at a byte boundary. Each entry occupies one or
		// two whole bytes, including the optional length.
		meta := reader.data[reader.pos/8]
		reader.pos += 8
		p := &payloads[i]
		*p = decompressionPayload{}
		cellType := meta >> 4
		p.depthBalance = cellType == compressionDepthBalanceTag
		p.special = cellType != 0 && !p.depthBalance
		hasDepthBalance = hasDepthBalance || p.depthBalance
		if p.special {
			p.pbMask = byte(cellType - 1)
		}

		cellRefsCnt[i] = int(meta & 15)
		if cellRefsCnt[i] > 4 {
			return nil, fmt.Errorf("boc decompression failed: invalid cell refs count")
		}

		switch {
		case p.depthBalance:
			p.suffixBits = 0
		case p.pbMask != 0:
			p.suffixBits = (hashSize + depthSize) * 8 * uint16(bits.OnesCount8(p.pbMask))
			if cellRefsCnt[i] == 1 {
				cellRefsCnt[i] = 0
				p.suffixBits = 0
			} else if cellRefsCnt[i] > 1 {
				return nil, fmt.Errorf("boc decompression failed: pruned branch cannot have references")
			}
		default:
			if reader.BitsLeft() < 8 {
				return nil, fmt.Errorf("boc decompression failed: not enough bits for data length")
			}

			length := reader.data[reader.pos/8]
			reader.pos += 8
			p.small = length&0x80 != 0
			p.suffixBits = uint16(length & 0x7f)
			if !p.small {
				p.suffixBits *= 8
				if p.suffixBits == 0 {
					p.suffixBits += 1024
				}
			}
		}

		if p.suffixBits > maxCellDataLengthBits {
			return nil, fmt.Errorf("boc decompression failed: invalid cell data length")
		}
	}

	for i := 0; i < nodeCount; i++ {
		for j := 0; j < cellRefsCnt[i]; j++ {
			edge, err := reader.ReadBit()
			if err != nil {
				return nil, fmt.Errorf("boc decompression failed: %w", err)
			}
			if edge != 0 {
				bocGraph[i][j] = i + 1
			}
		}
	}

	for i := range payloads {
		p := &payloads[i]
		n := p.suffixBits % 8
		if reader.BitsLeft() < int(n) {
			return nil, fmt.Errorf("boc decompression failed: not enough bits for initial cell data")
		}
		p.prefixOffset, p.prefixBits = reader.pos, byte(n)
		p.suffixBits -= n
		reader.pos += int(n)
	}

	for i := 0; i < nodeCount; i++ {
		if nodeCount <= i+3 {
			for j := 0; j < cellRefsCnt[i]; j++ {
				if bocGraph[i][j] == 0 {
					bocGraph[i][j] = i + 2
				}
			}
			continue
		}

		for j := 0; j < cellRefsCnt[i]; j++ {
			if bocGraph[i][j] != 0 {
				continue
			}

			width := bits.Len32(uint32(nodeCount - i - 3))
			if available := 8 - (reader.pos+1)%8; width > available {
				short, err := reader.ReadBit()
				if err != nil {
					return nil, fmt.Errorf("boc decompression failed: %w", err)
				}
				if short != 0 {
					width = available
				}
			}

			val, err := reader.ReadUint(width)
			if err != nil {
				return nil, fmt.Errorf("boc decompression failed: %w", err)
			}
			bocGraph[i][j] = int(val) + i + 2
		}
	}

	for node := 0; node < nodeCount; node++ {
		for j := 0; j < cellRefsCnt[node]; j++ {
			childNode := bocGraph[node][j]
			if childNode >= nodeCount {
				return nil, fmt.Errorf("boc decompression failed: invalid graph connection")
			}
			if childNode <= node {
				return nil, fmt.Errorf("boc decompression failed: circular reference in graph")
			}
		}
	}

	for reader.pos%8 != 0 {
		bit, err := reader.ReadBit()
		if err != nil {
			return nil, fmt.Errorf("boc decompression failed: %w", err)
		}
		if bit != 0 {
			return nil, fmt.Errorf("boc decompression failed: non-zero padding bits")
		}
	}

	// Every remaining fragment covers a whole number of bytes, including
	// the leading zeroes and marker bit for large payloads.
	for i := range payloads {
		p := &payloads[i]
		if p.depthBalance {
			continue
		}
		padding := 0
		if p.pbMask == 0 && !p.small {
			at := reader.pos / 8
			for at < len(serialized) && serialized[at] == 0 {
				at++
			}
			if at == len(serialized) {
				return nil, fmt.Errorf("boc decompression failed: not enough bits to read")
			}
			padding = at*8 - reader.pos + bits.LeadingZeros8(serialized[at]) + 1
			if padding > int(p.suffixBits) {
				return nil, fmt.Errorf("boc decompression failed: invalid cell data length")
			}
		}
		if reader.BitsLeft() < int(p.suffixBits) {
			return nil, fmt.Errorf("boc decompression failed: not enough bits for remaining cell data")
		}
		p.suffixOffset = reader.pos + padding
		reader.pos += int(p.suffixBits)
		p.suffixBits -= uint16(padding)
	}

	if reader.BitsLeft() != 0 {
		return nil, fmt.Errorf("boc decompression failed: trailing unused data")
	}

	nodeDepth := compressionBuffer(&work.depth, nodeCount)
	for node := nodeCount - 1; node >= 0; node-- {
		var depth uint16
		for _, child := range bocGraph[node][:cellRefsCnt[node]] {
			depth = max(depth, nodeDepth[child]+1)
		}
		if depth > maxDepth {
			return nil, fmt.Errorf("boc decompression failed: cell depth too large")
		}
		nodeDepth[node] = depth
	}

	payloadBytes := 0
	for _, p := range payloads {
		payloadBytes += (int(p.prefixBits) + int(p.suffixBits) + 7) / 8
		if p.pbMask != 0 {
			payloadBytes += 2
		} else if p.depthBalance {
			payloadBytes += maxDepthBalanceBytes
		}
	}

	nodes := compressionBuffer(&work.nodes, nodeCount)
	hasher := decompressDeferredHasher{
		cells:       compressionBuffer(&work.pending, nodeCount)[:0],
		presetLevel: compressionBuffer(&work.preset, nodeCount)[:0],
		arena:       decompressedCellArena{left: nodeCount, payload: newBOCPayloadArena(payloadBytes)},
	}

	finalizeNodeFromBuilder := func(idx int, builder *Builder) error {
		for j := 0; j < cellRefsCnt[idx]; j++ {
			if err := builder.StoreRef(nodes[bocGraph[idx][j]]); err != nil {
				return fmt.Errorf("boc decompression failed: failed to finalize node: %w", err)
			}
		}
		node, err := hasher.finalizeFromBuilder(builder, payloads[idx].special)
		if err != nil {
			return fmt.Errorf("boc decompression failed: failed to finalize node: %w", err)
		}
		nodes[idx] = node
		return nil
	}

	finalizeNode := func(idx int) error {
		if payloads[idx].depthBalance {
			return fmt.Errorf("boc decompression failed: depth-balance node must be reconstructed under MerkleUpdate")
		}

		builder := BeginCell()
		if payloads[idx].pbMask != 0 {
			builder.MustStoreUInt(uint64(PrunedCellType), 8)
			builder.MustStoreUInt(uint64(payloads[idx].pbMask), 8)
		}
		if err := storeBitSpan(builder, payloads[idx].prefix(serialized)); err != nil {
			return fmt.Errorf("boc decompression failed: %w", err)
		}
		if err := storeBitSpan(builder, payloads[idx].suffix(serialized)); err != nil {
			return fmt.Errorf("boc decompression failed: %w", err)
		}
		return finalizeNodeFromBuilder(idx, builder)
	}

	buildPrunedBranchFromState := func(idx int, sourceCell *Cell) error {
		levelMask := LevelMask{payloads[idx].pbMask}
		pbLevel := levelMask.GetLevel()
		if pbLevel == 0 || pbLevel > _DataCellMaxLevel {
			return fmt.Errorf("boc decompression failed: invalid level for prunned branch under MerkleUpdate")
		}

		if sourceCell.Level() == pbLevel {
			nodes[idx] = sourceCell
			return nil
		}

		pbCell, err := createPrunedBranchFromCell(sourceCell, pbLevel)
		if err != nil {
			return fmt.Errorf("boc decompression failed: failed to create pruned branch from state: %w", err)
		}
		nodes[idx] = pbCell
		return nil
	}

	var buildLeftUnderMU func(leftIdx int, stateCell *Cell) error
	buildLeftUnderMU = func(leftIdx int, stateCell *Cell) error {
		if stateCell == nil {
			return fmt.Errorf("boc decompression failed: missing state subtree for MerkleUpdate left branch")
		}
		if nodes[leftIdx] != nil {
			return nil
		}

		if payloads[leftIdx].pbMask != 0 {
			// pruned boundaries only need hashes/depths, which lazy state
			// cells carry without loading the payload
			return buildPrunedBranchFromState(leftIdx, stateCell)
		}

		// interior cells need data and refs; lazy state cells load on demand
		stateCell, err := stateCell.load()
		if err != nil {
			return fmt.Errorf("boc decompression failed: failed to load state subtree cell: %w", err)
		}
		if stateCell.refsCount() != cellRefsCnt[leftIdx] {
			return fmt.Errorf("boc decompression failed: state subtree refs mismatch while restoring MerkleUpdate left subtree")
		}
		if payloads[leftIdx].special != stateCell.IsSpecial() {
			return fmt.Errorf("boc decompression failed: state subtree special flag mismatch while restoring MerkleUpdate left subtree")
		}

		for j := 0; j < cellRefsCnt[leftIdx]; j++ {
			if err := buildLeftUnderMU(bocGraph[leftIdx][j], stateCell.ref(j)); err != nil {
				return err
			}
		}

		var refsBuf [4]*Cell
		refs := refsBuf[:cellRefsCnt[leftIdx]]
		for j := range refs {
			refs[j] = nodes[bocGraph[leftIdx][j]]
		}
		reused, err := reuseStateCellForMULeft(stateCell, refs, &hasher)
		if err != nil {
			return fmt.Errorf("boc decompression failed: %w", err)
		}
		if reused != nil {
			nodes[leftIdx] = reused
			return nil
		}

		builder := BeginCell()
		if err := storeBitSpan(builder, cellBits(stateCell)); err != nil {
			return fmt.Errorf("boc decompression failed: %w", err)
		}
		return finalizeNodeFromBuilder(leftIdx, builder)
	}

	balanceScratch := balanceDiffScratch{legacyEncoding: decompressMerkleUpdate}
	var buildRightUnderMU func(rightIdx int, leftIdx int, sumDiffOut int) error
	buildRightUnderMU = func(rightIdx int, leftIdx int, sumDiffOut int) error {
		if leftIdx != noNode && nodes[leftIdx] == nil {
			return fmt.Errorf("boc decompression failed: missing reconstructed left node under MerkleUpdate")
		}
		if nodes[rightIdx] != nil {
			if leftIdx != noNode && sumDiffOut >= 0 && hasDepthBalance {
				vertexDiff := balanceScratch.process(nodes[leftIdx], nodes[rightIdx])
				balanceScratch.add(sumDiffOut, vertexDiff)
			}
			return nil
		}

		balance := balanceScratch.push()
		for j := 0; j < cellRefsCnt[rightIdx]; j++ {
			rightChild := bocGraph[rightIdx][j]
			leftChild := noNode
			if leftIdx != noNode && j < cellRefsCnt[leftIdx] {
				leftChild = bocGraph[leftIdx][j]
			}
			if err := buildRightUnderMU(rightChild, leftChild, balance); err != nil {
				return err
			}
		}

		if payloads[rightIdx].depthBalance {
			if leftIdx == noNode {
				return fmt.Errorf("boc decompression failed: depth-balance left vertex has no grams")
			}
			if !balanceScratch.extractBalance(nodes[leftIdx], &balanceScratch.left) {
				return fmt.Errorf("boc decompression failed: depth-balance left vertex has no grams")
			}

			expectedRightGrams := &balanceScratch.left
			expectedRightGrams.Add(expectedRightGrams, &balanceScratch.sums[balance])
			builder := BeginCell()
			if err := writeDepthBalanceGrams(builder, expectedRightGrams); err != nil {
				return fmt.Errorf("boc decompression failed: failed to write depth-balance grams: %w", err)
			}
			if err := finalizeNodeFromBuilder(rightIdx, builder); err != nil {
				return err
			}
		} else {
			if err := finalizeNode(rightIdx); err != nil {
				return err
			}
		}

		if sumDiffOut >= 0 && hasDepthBalance {
			if payloads[rightIdx].depthBalance {
				balanceScratch.add(sumDiffOut, &balanceScratch.sums[balance])
			} else if leftIdx != noNode {
				balanceScratch.add(sumDiffOut, balanceScratch.process(nodes[leftIdx], nodes[rightIdx]))
			}
		}
		balanceScratch.pop()
		return nil
	}

	var buildNode func(idx int, mainMUCellIdx int) error
	buildNode = func(idx int, mainMUCellIdx int) error {
		if nodes[idx] != nil {
			return nil
		}

		p := &payloads[idx]
		if idx == mainMUCellIdx && isMerkleUpdateNode(p.special, p.pbMask, p.prefix(serialized), p.suffix(serialized)) {
			if cellRefsCnt[idx] != 2 {
				return fmt.Errorf("boc decompression failed: MerkleUpdate node expected to have 2 references")
			}

			leftIdx := bocGraph[idx][0]
			rightIdx := bocGraph[idx][1]
			if decompressMerkleUpdate {
				if err := buildLeftUnderMU(leftIdx, state); err != nil {
					return err
				}
			} else {
				if err := buildNode(leftIdx, noNode); err != nil {
					return err
				}
			}
			if err := buildRightUnderMU(rightIdx, leftIdx, -1); err != nil {
				return err
			}
			return finalizeNode(idx)
		}

		for j := 0; j < cellRefsCnt[idx]; j++ {
			if err := buildNode(bocGraph[idx][j], mainMUCellIdx); err != nil {
				return err
			}
		}
		return finalizeNode(idx)
	}

	for _, rootIndex := range rootIndexes {
		mainMUCellIdx := noNode
		if cellRefsCnt[rootIndex] > kMUCellOrderInRoot {
			mainMUCellIdx = bocGraph[rootIndex][kMUCellOrderInRoot]
		}
		if err := buildNode(rootIndex, mainMUCellIdx); err != nil {
			return nil, err
		}
	}

	if err := hasher.flush(); err != nil {
		return nil, fmt.Errorf("boc decompression failed: %w", err)
	}

	return &decompressedBOCGraph{
		nodes:       nodes,
		graph:       bocGraph,
		refsCnt:     cellRefsCnt,
		rootIndexes: rootIndexes,
	}, nil
}
