package cell

import (
	"encoding/binary"
	"fmt"
	"runtime"
)

// decompressDeferredHasher collects cells built during state-aware BoC
// decompression whose sha256 hashes can be computed later in parallel waves.
// Depths for every significant level are preset at construction time, so
// parents can validate ref depth limits before the hashes exist. Hashes are
// only read inside the decompressor after an explicit flush.
type decompressDeferredHasher struct {
	cells       []*Cell
	presetLevel []bool
	arena       decompressedCellArena
}

// decompressedCellArena packs the cells of one decompression the way the BoC
// parser does: cells, payloads, metadata and extra hashes each come from a few
// shared chunks, which live as long as any cell in them. Cells taken from the
// state never occupy a slot.
type decompressedCellArena struct {
	left    int // nodes not built yet; each one is built at most once
	cells   []Cell
	metas   []cellMeta
	hashes  []Hash
	payload bocPayloadArena
}

const decompressedCellChunk = 256

func (a *decompressedCellArena) build(builder *Builder, special bool) (*Cell, error) {
	chunk := min(a.left, decompressedCellChunk)
	a.left--

	if len(a.cells) == 0 {
		a.cells = make([]Cell, chunk)
	}
	c := &a.cells[0]
	a.cells = a.cells[1:]

	used := builder.usedBytes()
	c.data = a.payload.alloc(used)
	copy(c.data, builder.data[:used])
	if err := fillCellShell(c, builder.rawRefs(), builder, special); err != nil {
		return nil, err
	}

	// Only a cell above level 0 has extra hashes. A pruned branch keeps
	// them in its payload.
	slots := c.extraHashSlots()
	if slots == 0 || special && c.data[0] == byte(PrunedCellType) {
		return c, nil
	}

	if len(a.metas) == 0 {
		a.metas = make([]cellMeta, chunk)
	}
	c.meta = &a.metas[0]
	a.metas = a.metas[1:]

	// Almost every such cell has one extra hash, so size the slab for that.
	if len(a.hashes) < slots+extraHashWindowSpare {
		a.hashes = make([]Hash, chunk-1+slots+extraHashWindowSpare)
	}
	c.meta.extraHashes = extraHashWindow(a.hashes, 0)
	a.hashes = a.hashes[slots:]
	return c, nil
}

func (d *decompressDeferredHasher) append(c *Cell, presetLevel0 bool) {
	d.cells = append(d.cells, c)
	d.presetLevel = append(d.presetLevel, presetLevel0)
}

// finalizeFromBuilder mirrors finalizeCellFromBuilder but defers hash
// computation for ordinary cells. Special merkle cells force a flush first
// because their boundary validation reads child hashes.
func (d *decompressDeferredHasher) finalizeFromBuilder(builder *Builder, special bool) (*Cell, error) {
	if special && builder.usedBytes() > 0 {
		switch Type(builder.data[0]) {
		case MerkleProofCellType, MerkleUpdateCellType:
			if err := d.flush(); err != nil {
				return nil, err
			}
		}
	}

	c, err := d.arena.build(builder, special)
	if err != nil {
		return nil, err
	}
	if special {
		if err := c.calculateHashes(); err != nil {
			return nil, err
		}
		return c, nil
	}

	c.resolveType()
	if err := presetDeferredDepths(c); err != nil {
		return nil, err
	}
	d.append(c, false)
	return c, nil
}

// flush computes hashes of all deferred cells in waves grouped by depth:
// every cell only depends on cells of strictly smaller depth, so cells inside
// one wave hash independently and can run in parallel.
func (d *decompressDeferredHasher) flush() error {
	n := len(d.cells)
	if n == 0 {
		return nil
	}

	cells, preset := d.cells, d.presetLevel
	d.cells = d.cells[:0]
	d.presetLevel = d.presetLevel[:0]
	compute := func(i int, buf *cellHashBuf) error {
		if preset[i] {
			return cells[i].calculateHashesPresetLevel0(buf)
		}
		return cells[i].calculateHashesWith(buf)
	}

	workers := min(8, runtime.GOMAXPROCS(0))
	if n < 4*bocFinalizeMinCellsPerWorker || workers == 1 {
		// DFS appends children first. Small flushes need no sort or workers.
		var buf cellHashBuf
		for i := range cells {
			if err := compute(i, &buf); err != nil {
				return err
			}
		}
		return nil
	}

	var counts [maxDepth + 2]uint32
	maxCellDepth := uint16(0)
	for _, c := range cells {
		if c.depth0 > maxDepth {
			return ErrCellDepthLimit
		}
		counts[c.depth0]++
		maxCellDepth = max(maxCellDepth, c.depth0)
	}
	return runCellWavesParallel(n, counts[:int(maxCellDepth)+2], workers,
		func(i int) uint16 { return cells[i].depth0 },
		func(i int, buf, _ *cellHashBuf) error { return compute(i, buf) })
}

// presetDeferredDepths computes and stores depths for every significant level
// of an ordinary cell, matching what calculateHashes would produce, so depth
// reads are valid before the deferred hashes are flushed.
func presetDeferredDepths(c *Cell) error {
	levelMask := c.getLevelMask()
	level := levelMask.GetLevel()
	refCnt := c.refsCount()

	hashIndex := 0
	for levelIndex := 0; levelIndex <= level; levelIndex++ {
		if !levelMask.IsSignificant(levelIndex) {
			continue
		}

		var depth uint16
		for i := 0; i < refCnt; i++ {
			childDepth := c.refs[i].getDepth(levelIndex)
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
		c.setDepthAt(hashIndex, depth)
		hashIndex++
	}
	return nil
}

// calculateHashesPresetLevel0 computes hashes for significant levels >= 1 of
// an ordinary cell whose level-0 hash and depth were copied from an equal
// already-hashed cell (the previous-state cell it was rebuilt from).
func (c *Cell) calculateHashesPresetLevel0(buf *cellHashBuf) error {
	levelMask := c.getLevelMask()
	level := levelMask.GetLevel()
	refCnt := c.refsCount()

	meta := c.ensureMeta()
	if meta.extraHashes == nil {
		meta.extraHashes = new([3]Hash)
	}

	hashBuf := buf[:]

	hashIndex := 1
	for levelIndex := 1; levelIndex <= level; levelIndex++ {
		if !levelMask.IsSignificant(levelIndex) {
			continue
		}

		dsc1, dsc2 := c.descriptors(levelMask.Apply(levelIndex))
		hashBuf[0], hashBuf[1] = dsc1, dsc2
		bufPos := 2
		bufPos += copy(hashBuf[bufPos:], c.hashAt(hashIndex-1))

		var depth uint16
		for i := 0; i < refCnt; i++ {
			childDepth := c.refs[i].getDepth(levelIndex)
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
			bufPos += copy(hashBuf[bufPos:], c.refs[i].getHash(levelIndex))
		}

		c.setDepthAt(hashIndex, depth)
		var sum Hash
		sumSHA256Padded(&sum, hashBuf, bufPos)
		c.setHashAt(hashIndex, sum[:])
		hashIndex++
	}
	return nil
}

// reuseStateCellForMULeft rebuilds a left-side MerkleUpdate cell from its
// previous-state twin without re-hashing level 0: the reconstructed cell has
// the same data and the same level-0 child hashes (pruned branches preserve
// source hashes), so its level-0 hash and depth are copied from the state
// cell and only higher-level hashes remain to be computed. Returns nil when
// the state cell shape does not qualify for the fast path.
func reuseStateCellForMULeft(stateCell *Cell, refs []*Cell, d *decompressDeferredHasher) (*Cell, error) {
	if stateCell.IsSpecial() || stateCell.meta != nil || stateCell.IsLazy() {
		return nil, nil
	}

	mask := byte(0)
	for _, ref := range refs {
		mask |= ref.getLevelMask().Mask
	}
	if mask == 0 {
		// no pruned boundaries below: the subtree is bit-identical to the
		// state subtree, reuse the state cell itself
		return stateCell, nil
	}

	c := &Cell{
		data:   stateCell.data,
		bitsSz: stateCell.bitsSz,
	}
	copy(c.refs[:], refs)
	c.setRefsCount(len(refs))
	c.setLevelMask(LevelMask{Mask: mask})
	c.resolveType()
	if err := validateCellRefDepthLimit(refs); err != nil {
		return nil, err
	}
	if err := presetDeferredDepths(c); err != nil {
		return nil, err
	}
	c.hash0 = stateCell.hash0
	c.depth0 = stateCell.depth0

	d.append(c, true)
	return c, nil
}

// decompressedBOCGraph carries the deduplicated cell graph produced by
// state-aware decompression: nodes are unique by max-level hash and edges
// always point to strictly larger indices.
type decompressedBOCGraph struct {
	nodes       []*Cell
	graph       [][4]int
	refsCnt     []int
	rootIndexes []int
}

func (g *decompressedBOCGraph) roots() []*Cell {
	roots := make([]*Cell, len(g.rootIndexes))
	for i, idx := range g.rootIndexes {
		roots[i] = g.nodes[idx]
	}
	return roots
}

// DecompressBOCSerialized decompresses like DecompressBOC and additionally
// serializes the result with opts in one go. For structure-aware payloads the
// serializer is fed the already-deduplicated decompression graph directly,
// skipping the per-cell hash lookups a fresh ToBOCWithOptions pass would do.
// The produced bytes are identical to ToBOCWithOptions over the same roots.
//
// A block has no fixed options: use DecompressBlockBOC for one.
func DecompressBOCSerialized(data []byte, maxSize int, state *Cell, opts BOCSerializeOptions) ([]*Cell, []byte, error) {
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("can't decompress empty data")
	}

	if CompressionAlgorithm(data[0]) == CompressionBaselineLZ4 {
		roots, err := decompressBaselineLZ4(data[1:], maxSize)
		if err != nil {
			return nil, nil, err
		}

		boc, err := ToBOCWithOptionsErr(roots, opts)
		if err != nil {
			return nil, nil, err
		}
		return roots, boc, nil
	}

	work := acquireDecompressionScratch()
	defer work.release()

	graph, err := work.decompressStructureGraph(data, maxSize, state)
	if err != nil {
		return nil, nil, err
	}

	boc, err := serializeDecompressedGraph(graph, opts)
	if err != nil {
		return nil, nil, err
	}
	return graph.roots(), boc, nil
}

// DecompressBlockBOC decompresses a payload holding exactly one root, a block,
// and serializes it into its canonical file bytes in the same pass. The mode
// comes from the decompressed root (BlockBOCOptions), which is why a block
// cannot go through DecompressBOCSerialized: its options are not known before
// the root is. For a deduplicated payload the bytes are identical to ToBlockBOC
// over the returned root; like ReserializeBlockBOC, the structural path keeps
// duplicate cells of a non-deduplicated one, so a caller verifying a file hash
// falls back to ToBlockBOC over the returned root on mismatch.
//
// A payload with another number of roots is rejected; a root that is not a
// block fails with ErrNotBlock. The root level is not checked.
func DecompressBlockBOC(data []byte, maxSize int, state *Cell) (*Cell, []byte, error) {
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("can't decompress empty data")
	}

	if CompressionAlgorithm(data[0]) == CompressionBaselineLZ4 {
		roots, err := decompressBaselineLZ4(data[1:], maxSize)
		if err != nil {
			return nil, nil, err
		}
		if len(roots) != 1 {
			return nil, nil, fmt.Errorf("expected 1 root in boc, got %d", len(roots))
		}

		boc, err := ToBlockBOC(roots[0], 0)
		if err != nil {
			return nil, nil, err
		}
		return roots[0], boc, nil
	}

	work := acquireDecompressionScratch()
	defer work.release()

	graph, err := work.decompressStructureGraph(data, maxSize, state)
	if err != nil {
		return nil, nil, err
	}

	return serializeBlockGraph(graph)
}

func (work *decompressionScratch) decompressStructureGraph(data []byte, maxSize int, state *Cell) (*decompressedBOCGraph, error) {
	switch CompressionAlgorithm(data[0]) {
	case CompressionImprovedStructureLZ4:
		return work.decompressImprovedStructureLZ4Graph(data[1:], maxSize, false, nil)
	case CompressionImprovedStructureLZ4WithState:
		return work.decompressImprovedStructureLZ4Graph(data[1:], maxSize, true, state)
	default:
		return nil, fmt.Errorf("unknown compression algorithm")
	}
}

// serializeBlockGraph serializes a single-root graph as a block, with the mode
// taken from the root that the graph already holds.
func serializeBlockGraph(g *decompressedBOCGraph) (*Cell, []byte, error) {
	if len(g.rootIndexes) != 1 {
		return nil, nil, fmt.Errorf("expected 1 root in boc, got %d", len(g.rootIndexes))
	}
	root := g.nodes[g.rootIndexes[0]]

	opts, err := BlockBOCOptions(root)
	if err != nil {
		return nil, nil, err
	}

	boc, err := serializeDecompressedGraph(g, opts)
	if err != nil {
		return nil, nil, err
	}
	return root, boc, nil
}

// ReserializeBOC parses a BoC and serializes the same cells with opts in one
// go, feeding the serializer the parser's reference graph directly so the
// generic per-cell hash-dedup import pass is skipped. For deduplicated inputs
// (the only kind standard serializers produce) the output is byte-identical
// to ToBOCWithOptions over the parsed roots; inputs carrying duplicate cells
// keep their duplicates, so callers that verify an exact file hash should
// fall back to ToBOCWithOptions on mismatch.
//
// A block has no fixed options: use ReserializeBlockBOC for one.
func ReserializeBOC(data []byte, opts BOCSerializeOptions) ([]*Cell, []byte, error) {
	roots, graph, err := parseBOCRefGraph(data)
	if err != nil {
		return nil, nil, err
	}

	boc, err := serializeDecompressedGraph(graph, opts)
	if err != nil {
		return nil, nil, err
	}
	return roots, boc, nil
}

// ReserializeBlockBOC parses a single-root BoC holding a block and serializes
// it into its canonical file bytes in the same pass, with the mode taken from
// the parsed root (BlockBOCOptions). Like ReserializeBOC it keeps duplicate
// cells of a non-deduplicated input, so a caller verifying a file hash falls
// back to ToBlockBOC over the returned root on mismatch.
func ReserializeBlockBOC(data []byte) (*Cell, []byte, error) {
	_, graph, err := parseBOCRefGraph(data)
	if err != nil {
		return nil, nil, err
	}

	return serializeBlockGraph(graph)
}

func parseBOCRefGraph(data []byte) ([]*Cell, *decompressedBOCGraph, error) {
	sink := &bocRefGraphSink{}
	roots, flat, err := parseBOCMultiRoot(NewBOCNoCopyReader(data), BOCParseOptions{refGraphSink: sink})
	if err != nil {
		return nil, nil, err
	}

	nodes := make([]*Cell, len(flat))
	refsCnt := make([]int, len(flat))
	for i := range flat {
		nodes[i] = &flat[i]
		refsCnt[i] = flat[i].refsCount()
	}

	return roots, &decompressedBOCGraph{
		nodes:       nodes,
		graph:       sink.graph,
		refsCnt:     refsCnt,
		rootIndexes: sink.rootIndexes,
	}, nil
}

// serializeDecompressedGraph builds the BoC serializer cell list straight
// from the decompression graph — the graph is already deduplicated, so the
// hash-index probes of the generic import pass are unnecessary. Ordering,
// weights and the output bytes match ToBOCWithOptions exactly because the
// shared reorder and append passes are reused.
func serializeDecompressedGraph(g *decompressedBOCGraph, opts BOCSerializeOptions) ([]byte, error) {
	if len(g.rootIndexes) == 0 {
		return nil, fmt.Errorf("no root cells to serialize")
	}

	scratch := acquireBOCScratch()
	defer releaseBOCScratch(scratch)

	s := scratch.resetSerializer(len(g.rootIndexes), len(g.nodes))

	// listPos[i] is the cellList index of graph node i, plus one; 0 = not
	// yet imported. Mirrors importCell's post-order discovery.
	listPos := compressionBuffer(&s.wireOrder, len(g.nodes))
	clear(listPos)

	var importNode func(idx int, depth int) (uint32, error)
	importNode = func(idx int, depth int) (uint32, error) {
		if depth > s.maxDepth {
			return 0, fmt.Errorf("cell depth too large")
		}
		if pos := listPos[idx]; pos != 0 {
			s.cellList[pos-1].shouldCache = true
			return pos - 1, nil
		}

		cell := g.nodes[idx].rawCell()
		refCnt := g.refsCnt[idx]
		refs := [4]uint32{
			bocInvalidCellIndex,
			bocInvalidCellIndex,
			bocInvalidCellIndex,
			bocInvalidCellIndex,
		}
		sumChildWeight := 1
		for i := 0; i < refCnt; i++ {
			refIdx, err := importNode(g.graph[idx][i], depth+1)
			if err != nil {
				return 0, err
			}
			refs[i] = refIdx
			sumChildWeight += int(s.cellList[int(refIdx)].wt)
			s.intRefs++
		}

		wt := sumChildWeight
		if wt > 0xFF {
			wt = 0xFF
		}

		newIdx := s.cellCount
		if uint64(newIdx) >= uint64(bocVisitLinked) {
			return 0, fmt.Errorf("too many cells to serialize")
		}

		s.cellList = append(s.cellList, bocSerializeItem{
			cell:   cell,
			refIdx: refs,
			refNum: uint8(refCnt),
			wt:     byte(wt),
			hcnt:   byte(cell.getLevelMask().getHashesCount()),
		})
		listPos[idx] = uint32(newIdx) + 1
		s.dataBytes += uint64(cell.serializedBOCSize(false))

		s.cellCount++
		return uint32(newIdx), nil
	}

	for i, rootIdx := range g.rootIndexes {
		idx, err := importNode(rootIdx, 0)
		if err != nil {
			return nil, err
		}
		s.roots[i] = bocRoot{cell: g.nodes[rootIdx], idx: idx}
	}

	// Import is complete; the graph-to-list map can now hold the wire order.
	s.wireOrder = listPos[:s.cellCount]
	s.reorderCells()
	if s.cellCount == 0 {
		return nil, fmt.Errorf("no cells to serialize")
	}

	return s.appendTo(nil, opts.mode())
}
