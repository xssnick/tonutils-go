package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
)

type bocPayloadCellInfo struct {
	bodyOffset int
	hashOffset uint32
	dsc1       byte
	dsc2       byte
	tailBits   byte
	cacheState byte
}

// The second descriptor already carries the number of complete bytes.
// Store only the remaining length so the computed offset fits in the same record.
func (info bocPayloadCellInfo) bitLen() uint16 {
	return uint16(info.dsc2>>1)*8 + uint16(info.tailBits)
}

type lazyBOCComputedMeta struct {
	hashes []byte
	depths []uint16
}

type lazyBOCLoader struct {
	payload    []byte
	cells      []bocPayloadCellInfo
	refSzBytes int

	computedMeta  atomic.Pointer[lazyBOCComputedMeta]
	materialized  atomic.Uint32
	trustedHashes bool
	allComputed   bool
	cacheAll      bool
	cache         []atomic.Pointer[Cell]
}

func parseLazyBOC(rootsIndex []uint32, cellsNum, refSzBytes, dataLen int, r *BOCNoCopyReader, index bocCellIndex, options BOCParseOptions) ([]*Cell, error) {
	payload, err := r.readBytes(dataLen)
	if err != nil {
		return nil, fmt.Errorf("failed to read payload, want %d: %w", dataLen, err)
	}
	if !options.NoCopyPayload && r.direct {
		payloadCopy := make([]byte, len(payload))
		copy(payloadCopy, payload)
		payload = payloadCopy
	}

	loader := &lazyBOCLoader{
		payload:       payload,
		cells:         make([]bocPayloadCellInfo, cellsNum),
		refSzBytes:    refSzBytes,
		trustedHashes: options.TrustedHashes,
		cacheAll:      options.CacheAllLazyCells,
	}
	if !options.DisableLazyCache {
		loader.cache = make([]atomic.Pointer[Cell], cellsNum)
	}
	if err = loader.init(rootsIndex, index); err != nil {
		return nil, err
	}

	roots := make([]*Cell, len(rootsIndex))
	for i, idx := range rootsIndex {
		root, err := loader.loadDataCell(int(idx))
		if err != nil {
			return nil, fmt.Errorf("failed to load root cell #%d: %w", idx, err)
		}
		roots[i] = root
	}

	return roots, nil
}

func (l *lazyBOCLoader) init(rootsIndex []uint32, index bocCellIndex) error {
	if index.hasCacheBits {
		for _, idx := range rootsIndex {
			incLazyBOCCacheRef(l.cells, int(idx))
		}
	}

	offset := 0
	indexEnabled := index.enabled()
	computedHashesCount := 0
	computedCellsCount := 0

	invalidCache := -1
	for i := range l.cells {
		end := len(l.payload)
		cacheState := l.cells[i].cacheState
		if !index.hasCacheBits {
			cacheState = bocCacheRefIndexBit
		}
		if indexEnabled {
			p := index.data[i*index.offsetBytes:]
			switch index.offsetBytes {
			case 2:
				end = int(binary.BigEndian.Uint16(p))
			case 3:
				end = int(binary.BigEndian.Uint16(p))<<8 | int(p[2])
			default:
				end = index.rawEnd(i)
			}
			if index.hasCacheBits {
				cacheState |= uint8(end&1) * bocCacheRefIndexBit
				end /= 2
			}
			if end < offset || end > len(l.payload) {
				return errors.New("invalid cell index")
			}
		}

		var info bocPayloadCellInfo
		nextOffset := 0
		if l.refSzBytes == 2 {
			nextOffset = scanBOCRecord2(l.payload, offset, end, indexEnabled, &info)
		}
		if nextOffset == 0 {
			var err error
			info, nextOffset, err = parseBOCPayloadCellInfo(l.payload, offset, end, l.refSzBytes, indexEnabled)
			if err != nil {
				return fmt.Errorf("invalid cell #%d: %w", i, err)
			}
		}
		// No later edge can reference this cell. Store its cache policy
		// without retaining the index. Report cache errors only after
		// structural validation, preserving the original error order.
		shouldCache := cacheState&bocCacheRefCountMask > 1
		if index.hasCacheBits && shouldCache != (cacheState&bocCacheRefIndexBit != 0) && invalidCache < 0 {
			invalidCache = i
		}
		info.cacheState = cacheState
		l.cells[i] = info

		pos := info.bodyOffset + cellBodyBytesSize(info.dsc2)
		for ref := 0; ref < info.refsCount(); ref++ {
			var refIdx int
			if l.refSzBytes == 2 {
				refIdx = int(binary.BigEndian.Uint16(l.payload[pos:]))
				pos += 2
			} else {
				refIdx = info.refIndex(l.payload, ref, l.refSzBytes)
			}
			if refIdx == i {
				return errors.New("recursive reference of cells")
			}
			if refIdx < i {
				return errors.New("reference to index which is behind parent cell")
			}
			if refIdx < 0 || refIdx >= len(l.cells) {
				return errors.New("invalid index, out of scope")
			}
			if index.hasCacheBits {
				incLazyBOCCacheRef(l.cells, refIdx)
			}
		}

		if l.needsComputedMeta(info) {
			hashesCount := info.levelMask().getHashesCount()
			if uint64(computedHashesCount)+uint64(hashesCount) > uint64(^uint32(0)) {
				return errors.New("too many computed cell hashes")
			}
			l.cells[i].hashOffset = uint32(computedHashesCount)
			computedHashesCount += hashesCount
			computedCellsCount++
		}

		offset = nextOffset
	}

	if offset != len(l.payload) && !indexEnabled {
		return errors.New("failed to parse cells payload, corrupted data")
	}

	if invalidCache >= 0 {
		return fmt.Errorf("invalid cache flag for cell #%d", invalidCache)
	}

	if computedHashesCount > 0 {
		computedMeta := &lazyBOCComputedMeta{}
		computedMeta.hashes = make([]byte, computedHashesCount*hashSize)
		computedMeta.depths = make([]uint16, computedHashesCount)
		// The direct accessors are also valid in trusted mode when no
		// cell supplied a serialized hash. Keep the requested validation
		// policy for all fallbacks and for subsequent materialization.
		l.allComputed = computedCellsCount == len(l.cells)
		if err := l.computeAllCellMeta(computedMeta, computedCellsCount); err != nil {
			return err
		}
		l.computedMeta.Store(computedMeta)
	}

	return nil
}

func incLazyBOCCacheRef(cells []bocPayloadCellInfo, idx int) {
	if cells[idx].cacheState&bocCacheRefCountMask < 2 {
		cells[idx].cacheState++
	}
}

func (l *lazyBOCLoader) computeAllCellMeta(meta *lazyBOCComputedMeta, computedCells int) error {
	if threshold := ParallelBOCMinCells; threshold > 0 && computedCells >= threshold {
		if workers := runtime.GOMAXPROCS(0); workers > 1 {
			return l.computeAllCellMetaParallel(meta, workers)
		}
	}

	return l.computeLazySequential(meta)
}

func (l *lazyBOCLoader) computeMetaInOrder(meta *lazyBOCComputedMeta) error {
	var buf cellHashBuf
	for idx := len(l.cells) - 1; idx >= 0; idx-- {
		if !l.needsComputedMeta(l.cells[idx]) {
			continue
		}

		if err := l.computeCellMeta(meta, idx, &buf); err != nil {
			return fmt.Errorf("invalid cell #%d: %w", idx, err)
		}
	}
	return nil
}

// computeAllCellMetaParallel hashes cells wave by wave, same as parallel
// parsed-cell finalization: cells of equal subtree height never depend on
// each other's meta, while children always land in an earlier wave.
func (l *lazyBOCLoader) computeAllCellMetaParallel(meta *lazyBOCComputedMeta, workers int) error {
	// No computed depth is live yet. The wave scheduler reads all
	// structural heights before finalizing its first cell. A trusted
	// payload may have fewer computed slots than cells.
	heights := meta.depths
	if len(heights) < len(l.cells) {
		heights = make([]uint16, len(l.cells))
	} else {
		heights = heights[:len(l.cells)]
	}
	var counts [maxDepth + 2]uint32
	maxHeight := 0
	for idx := len(l.cells) - 1; idx >= 0; idx-- {
		info := l.cells[idx]
		var height uint16
		refCnt := info.refsCount()
		pos := info.bodyOffset + cellBodyBytesSize(info.dsc2)
		for ref := 0; ref < refCnt; ref++ {
			var refIdx int
			if l.refSzBytes == 2 {
				refIdx = int(binary.BigEndian.Uint16(l.payload[pos:]))
				pos += 2
			} else {
				refIdx = info.refIndex(l.payload, ref, l.refSzBytes)
			}
			if h := heights[refIdx] + 1; h > height {
				height = h
			}
		}
		// cell depth is at least the structural height at every level, so
		// deeper chains cannot pass depth validation anyway
		if height > maxDepth {
			return fmt.Errorf("invalid cell #%d: %w", idx, ErrCellDepthLimit)
		}
		heights[idx] = height
		counts[height]++
		if int(height) > maxHeight {
			maxHeight = int(height)
		}
	}

	return runCellWavesParallel(len(l.cells), counts[:maxHeight+2], workers,
		func(i int) uint16 { return heights[i] },
		func(idx int, buf, aux *cellHashBuf) error {
			if !l.needsComputedMeta(l.cells[idx]) {
				return nil
			}
			if err := l.computeLazyCell(meta, idx, buf, aux); err != nil {
				return fmt.Errorf("invalid cell #%d: %w", idx, err)
			}
			return nil
		})
}

func (l *lazyBOCLoader) trustStoredMeta(info bocPayloadCellInfo) bool {
	return l.trustedHashes && info.withHashes()
}

func (l *lazyBOCLoader) needsComputedMeta(info bocPayloadCellInfo) bool {
	return !l.trustStoredMeta(info)
}

// scanBOCRecord2 reads one complete record with two-byte references.
// The caller supplies verified payload bounds. An indexed record must
// end exactly at end. Zero requests the general parser and its diagnostics.
func scanBOCRecord2(data []byte, pos, end int, exact bool, out *bocPayloadCellInfo) int {
	if end-pos < 2 {
		return 0
	}
	d1, d2 := data[pos], data[pos+1]
	n := int(d1 & 7)
	body := pos + 2
	if d1&16 != 0 {
		body += LevelMask{Mask: d1 >> 5}.getHashesCount() * (hashSize + depthSize)
	}
	length := cellBodyBytesSize(d2)
	stop := body + length
	next := stop + n*2
	if n > 4 || next > end || exact && next != end {
		return 0
	}
	bits := uint16(length * 8)
	if d2&1 != 0 {
		var ok bool
		if bits, ok = cellBodyBitsSizeFromLast(length, data[stop-1]); !ok {
			return 0
		}
	}
	*out = bocPayloadCellInfo{dsc1: d1, dsc2: d2, tailBits: byte(bits & 7), bodyOffset: body}
	return next
}

func parseBOCPayloadCellInfo(payload []byte, begin, end, refSzBytes int, indexed bool) (bocPayloadCellInfo, int, error) {
	if end-begin < 2 {
		if indexed {
			return bocPayloadCellInfo{}, 0, errors.New("invalid cell index")
		}
		return bocPayloadCellInfo{}, 0, errors.New("failed to parse cell header, corrupted data")
	}

	dsc1 := payload[begin]
	dsc2 := payload[begin+1]
	refsNum := int(dsc1 & 0b111)
	if refsNum > 4 {
		return bocPayloadCellInfo{}, 0, errors.New("too many refs in cell")
	}

	info := bocPayloadCellInfo{
		dsc1: dsc1,
		dsc2: dsc2,
	}

	offset := begin + 2
	if info.withHashes() {
		hashesNum := info.levelMask().getHashesCount()
		hashesSize := hashesNum * hashSize
		depthsSize := hashesNum * depthSize
		if end-offset < hashesSize+depthsSize {
			return bocPayloadCellInfo{}, 0, errors.New("failed to parse cell hashes, corrupted data")
		}

		offset += hashesSize + depthsSize
	}

	bodyBytes := cellBodyBytesSize(dsc2)
	if end-offset < bodyBytes {
		return bocPayloadCellInfo{}, 0, errors.New("failed to parse cell payload, corrupted data")
	}
	bitsSz := uint16(bodyBytes * 8)
	if dsc2%2 != 0 {
		var err error
		if bitsSz, err = cellBodyBitsSize(dsc2, payload[offset:offset+bodyBytes]); err != nil {
			return bocPayloadCellInfo{}, 0, err
		}
	}

	info.bodyOffset = offset
	info.tailBits = byte(bitsSz & 7)
	offset += bodyBytes
	if end-offset < refsNum*refSzBytes {
		return bocPayloadCellInfo{}, 0, errors.New("failed to parse cell refs, corrupted data")
	}

	offset += refsNum * refSzBytes
	if indexed && offset != end {
		return bocPayloadCellInfo{}, 0, errors.New("invalid indexed cell boundary")
	}

	return info, offset, nil
}

func (l *lazyBOCLoader) loadDataCell(idx int) (*Cell, error) {
	if idx < 0 || idx >= len(l.cells) {
		return nil, errors.New("invalid index, out of scope")
	}

	meta := l.computedMeta.Load()
	if l.cache != nil {
		if cached := l.cache[idx].Load(); cached != nil {
			return cached, nil
		}
	}

	cell, err := l.deserializeDataCell(meta, idx)
	if err != nil {
		return nil, err
	}

	if l.cache == nil || (!l.cacheAll && l.cells[idx].cacheState&bocCacheRefIndexBit == 0) {
		return cell, nil
	}

	// keep the pointer identity stable for concurrent loaders
	if !l.cache[idx].CompareAndSwap(nil, cell) {
		return l.cache[idx].Load(), nil
	}
	if l.materialized.Add(1) == uint32(len(l.cache)) {
		// Loaders snapshot this pointer before consulting the cache. Existing
		// snapshots keep the backing arrays alive while later loads hit cache.
		l.computedMeta.Store(nil)
	}
	return cell, nil
}

func (l *lazyBOCLoader) deserializeDataCell(meta *lazyBOCComputedMeta, idx int) (*Cell, error) {
	info := l.cells[idx]
	refCnt := info.refsCount()

	// The cell, its placeholder children, their metas and their pruned
	// payloads live exactly as long as each other — a placeholder is
	// reachable only through its parent, and resolution never installs the
	// loaded child back into the tree — so they share one allocation, the
	// same layout the storage decoders use (lazy_slab.go). The body needs no
	// slab space: it is a slice into the deserializer's shared payload.
	var c *Cell
	var refCells []Cell
	var refMetas []bocLazyCellMeta
	var refPruned [][lazySlabPrunedCap]byte
	switch {
	case refCnt == 0:
		c = &Cell{}
	case refCnt == 1:
		slab := &bocLazySlab1{}
		c, refCells, refMetas, refPruned = &slab.root, slab.refs[:], slab.metas[:], slab.pruned[:]
	case refCnt == 2:
		slab := &bocLazySlab2{}
		c, refCells, refMetas, refPruned = &slab.root, slab.refs[:], slab.metas[:], slab.pruned[:]
	case refCnt == 3:
		slab := &bocLazySlab3{}
		c, refCells, refMetas, refPruned = &slab.root, slab.refs[:], slab.metas[:], slab.pruned[:]
	default:
		slab := &bocLazySlab4{}
		c, refCells, refMetas, refPruned = &slab.root, slab.refs[:], slab.metas[:], slab.pruned[:]
	}
	c.data = info.body(l.payload)
	c.bitsSz = info.bitLen()
	c.setSpecial(info.isSpecial())
	levelMask := info.levelMask()
	c.setLevelMask(levelMask)
	c.setRefsCount(refCnt)

	for ref := 0; ref < refCnt; ref++ {
		refIdx := info.refIndex(l.payload, ref, l.refSzBytes)
		loaded, err := l.loadRefCellInto(meta, refIdx, &refCells[ref], &refMetas[ref], refPruned[ref][:])
		if err != nil {
			return nil, fmt.Errorf("failed to load ref %d: %w", ref, err)
		}
		c.refs[ref] = loaded
	}

	c.resolveType()
	if err := l.setCellHashesDepths(meta, c, idx); err != nil {
		return nil, err
	}

	if c.IsSpecial() || !l.trustedHashes {
		if err := validateBoundaryCell(c); err != nil {
			return nil, err
		}
	}

	return c, nil
}

// loadRefCellInto builds a lazy placeholder and its direct resolver into
// slab-provided memory. A child the cache already materialized is returned
// as-is and its slot stays unused.
func (l *lazyBOCLoader) loadRefCellInto(meta *lazyBOCComputedMeta, idx int, dst *Cell, dstMeta *bocLazyCellMeta, buf []byte) (*Cell, error) {
	if idx < 0 || idx >= len(l.cells) {
		return nil, errors.New("invalid index, out of scope")
	}
	if l.cache != nil {
		if cached := l.cache[idx].Load(); cached != nil {
			return cached, nil
		}
	}

	info := l.cells[idx]
	levelMask := info.levelMask()
	hashesCount := levelMask.getHashesCount()
	dstMeta.loader = l
	dstMeta.index = uint32(idx)
	dstMeta.lazyFlags = cellLazyBOC
	if l.trustedHashes {
		dstMeta.lazyFlags |= cellLazySkipValidation
	}

	if l.trustStoredMeta(info) {
		var depths [4]uint16
		info.fillStoredDepths(l.payload, depths[:])

		if err := initSlabRef(dst, &dstMeta.cellMeta, buf, LazyRef{
			LevelMask: levelMask,
			Hashes:    info.hashes(l.payload),
			Depths:    depths[:hashesCount],
		}, nil); err != nil {
			return nil, err
		}
		dst.meta = &dstMeta.cellMeta
		return dst, nil
	}

	metaOffset := int(l.cells[idx].hashOffset)
	hashesOffset := metaOffset * hashSize
	if err := initSlabRef(dst, &dstMeta.cellMeta, buf, LazyRef{
		LevelMask: levelMask,
		Hashes:    meta.hashes[hashesOffset : hashesOffset+hashesCount*hashSize],
		Depths:    meta.depths[metaOffset : metaOffset+hashesCount],
	}, nil); err != nil {
		return nil, err
	}
	dst.meta = &dstMeta.cellMeta
	return dst, nil
}

func (l *lazyBOCLoader) createLazyCell(idx int) (*Cell, error) {
	meta := l.computedMeta.Load()
	return l.createLazyCellWithMeta(meta, idx)
}

func (l *lazyBOCLoader) createLazyCellWithMeta(meta *lazyBOCComputedMeta, idx int) (*Cell, error) {
	if l.cache != nil {
		// already materialized shared cells are cheaper and behave the same,
		// no reason to build a fresh lazy placeholder for them
		if cached := l.cache[idx].Load(); cached != nil {
			return cached, nil
		}
	}

	x := new(bocLazyRef)
	return l.loadRefCellInto(meta, idx, &x.cell, &x.meta, x.pruned[:])
}

func (l *lazyBOCLoader) computeCellMeta(meta *lazyBOCComputedMeta, idx int, buf *cellHashBuf) error {
	// The common pruned branch has no refs and one pair stored in
	// the body. Keep all other layouts and diagnostics on the normal path.
	info := l.cells[idx]
	if info.dsc1&^16 == 0x28 && info.bitLen() == (2+hashSize+depthSize)*8 {
		b := info.body(l.payload)
		d := binary.BigEndian.Uint16(b[2+hashSize:])
		if b[0] == byte(PrunedCellType) && b[1] == 1 && d <= maxDepth {
			at := int(info.hashOffset)
			*(*Hash)(meta.hashes[at*hashSize:]) = *(*Hash)(b[2:])
			meta.depths[at], meta.depths[at+1] = d, 0
			buf[0], buf[1] = info.dsc1&^16, info.dsc2
			copy(buf[2:], b)
			sumSHA256Padded((*Hash)(meta.hashes[(at+1)*hashSize:]), buf[:], 2+len(b))
			if info.withHashes() {
				return l.validateStoredCellMeta(meta, idx)
			}
			return nil
		}
	}
	typ, err := l.dataCellType(idx)
	if err != nil {
		return err
	}
	if l.cells[idx].isSpecial() {
		if err = l.validateBoundaryCell(meta, idx); err != nil {
			return err
		}
	}
	if typ == PrunedCellType {
		if err = l.computePrunedCellMeta(meta, idx, buf); err != nil {
			return err
		}
	} else {
		if err = l.computeRegularCellMeta(meta, idx, typ, buf); err != nil {
			return err
		}
	}

	if l.cells[idx].withHashes() {
		if err = l.validateStoredCellMeta(meta, idx); err != nil {
			return err
		}
	}
	return nil
}

func (l *lazyBOCLoader) computeRegularCellMeta(meta *lazyBOCComputedMeta, idx int, typ Type, buf *cellHashBuf) error {
	info := l.cells[idx]
	body := info.body(l.payload)
	levelMask := info.levelMask()
	refCnt := info.refsCount()
	level := levelMask.GetLevel()
	isMerkle := typ == MerkleProofCellType || typ == MerkleUpdateCellType

	var refIndexes [4]int
	for ref := 0; ref < refCnt; ref++ {
		refIndexes[ref] = info.refIndex(l.payload, ref, l.refSzBytes)
	}
	if typ == OrdinaryCellType && !l.trustedHashes {
		var expectedMask byte
		for ref := 0; ref < refCnt; ref++ {
			expectedMask |= l.cells[refIndexes[ref]].levelMask().Mask
		}
		if levelMask.Mask != expectedMask {
			return fmt.Errorf("cell level mask mismatch")
		}
	}

	hashIndex := 0
	hashBuf := buf[:]
	for levelIndex := 0; levelIndex <= level; levelIndex++ {
		if !levelMask.IsSignificant(levelIndex) {
			continue
		}

		hashBuf[0] = info.hashDescriptor1(levelMask.Apply(levelIndex))
		hashBuf[1] = info.dsc2
		bufPos := 2

		if hashIndex == 0 {
			bufPos += copy(hashBuf[bufPos:], body)
		} else {
			bufPos += copy(hashBuf[bufPos:], l.computedBOCMetaHash(meta, idx, hashIndex-1))
		}

		childLevelIndex := levelIndex
		if isMerkle {
			childLevelIndex++
		}

		// Each ref contributes a depth followed by a digest in a
		// separate run. Look up its significant level just once.
		var depth uint16
		hashes := bufPos + refCnt*depthSize
		for ref := 0; ref < refCnt; ref++ {
			id := refIndexes[ref]
			child := l.cells[id]
			slot := child.levelMask().Apply(childLevelIndex).getHashIndex()
			var d uint16
			var h *Hash
			if l.trustStoredMeta(child) {
				d = child.storedDepth(l.payload, slot)
				h = (*Hash)(child.storedHash(l.payload, slot))
			} else {
				off := int(l.cells[id].hashOffset) + slot
				d = meta.depths[off]
				h = (*Hash)(meta.hashes[off*hashSize:])
			}
			binary.BigEndian.PutUint16(hashBuf[bufPos:], d)
			bufPos += depthSize
			depth = max(depth, d)
			*(*Hash)(hashBuf[hashes:]) = *h
			hashes += hashSize
		}
		if refCnt > 0 {
			depth++
			if depth > maxDepth {
				return ErrCellDepthLimit
			}
		}
		bufPos = hashes
		slot := int(l.cells[idx].hashOffset) + hashIndex
		meta.depths[slot] = depth
		sumSHA256Padded((*Hash)(meta.hashes[slot*hashSize:]), hashBuf, bufPos)
		hashIndex++
	}
	return nil
}

func (l *lazyBOCLoader) computePrunedCellMeta(meta *lazyBOCComputedMeta, idx int, buf *cellHashBuf) error {
	info := l.cells[idx]
	body := info.body(l.payload)
	levelMask := info.levelMask()
	level := levelMask.GetLevel()
	storedMask := levelMask.Apply(level - 1)
	storedCount := storedMask.getHashesCount()

	hashesOffset := 2
	depthsOffset := hashesOffset + storedCount*hashSize
	for i := 0; i < storedCount; i++ {
		hash := body[hashesOffset+i*hashSize : hashesOffset+(i+1)*hashSize]
		depth := binary.BigEndian.Uint16(body[depthsOffset+i*depthSize : depthsOffset+(i+1)*depthSize])
		l.setComputedBOCMeta(meta, idx, i, hash, depth)
	}

	hashBuf := buf[:]
	hashBuf[0] = info.hashDescriptor1(levelMask)
	hashBuf[1] = info.dsc2
	bufPos := 2 + copy(hashBuf[2:2+maxCellDataBytes], body)
	hashIndex := levelMask.getHashIndex()
	slot := int(l.cells[idx].hashOffset) + hashIndex
	meta.depths[slot] = 0
	sumSHA256Padded((*Hash)(meta.hashes[slot*hashSize:]), hashBuf, bufPos)

	return nil
}

func (l *lazyBOCLoader) validateStoredCellMeta(meta *lazyBOCComputedMeta, idx int) error {
	info := l.cells[idx]
	levelMask := info.levelMask()
	metaOffset := int(l.cells[idx].hashOffset)

	hashIndex := 0
	for level := 0; level <= levelMask.GetLevel(); level++ {
		if !levelMask.IsSignificant(level) {
			continue
		}

		if !bytes.Equal(info.storedHash(l.payload, hashIndex), l.computedBOCMetaHash(meta, idx, hashIndex)) {
			return fmt.Errorf("serialized hash mismatch at level %d", level)
		}
		if info.storedDepth(l.payload, hashIndex) != meta.depths[metaOffset+hashIndex] {
			return fmt.Errorf("serialized depth mismatch at level %d", level)
		}
		hashIndex++
	}

	return nil
}

func (l *lazyBOCLoader) setCellHashesDepths(meta *lazyBOCComputedMeta, c *Cell, idx int) error {
	info := l.cells[idx]
	levelMask := info.levelMask()
	hashesCount := levelMask.getHashesCount()

	if l.trustStoredMeta(info) {
		var depths [4]uint16
		info.fillStoredDepths(l.payload, depths[:])
		if c.GetType() == PrunedCellType {
			c.setHashAt(0, info.storedHash(l.payload, hashesCount-1))
			c.setDepthAt(0, depths[hashesCount-1])
			return nil
		}

		return setTrustedHashesDepths(c, levelMask, info.hashes(l.payload), depths[:hashesCount])
	}

	metaOffset := int(l.cells[idx].hashOffset)
	hashesOffset := metaOffset * hashSize
	hashes := meta.hashes[hashesOffset : hashesOffset+hashesCount*hashSize]
	if c.GetType() == PrunedCellType {
		hashOffset := (hashesCount - 1) * hashSize
		c.setHashAt(0, hashes[hashOffset:hashOffset+hashSize])
		c.setDepthAt(0, meta.depths[metaOffset+hashesCount-1])
		return nil
	}

	return setTrustedHashesDepths(c, levelMask, hashes, meta.depths[metaOffset:metaOffset+hashesCount])
}

func (l *lazyBOCLoader) cellMetaHash(meta *lazyBOCComputedMeta, idx, level int) []byte {
	info := l.cells[idx]
	hashIndex := info.levelMask().Apply(level).getHashIndex()
	if l.trustStoredMeta(info) {
		return info.storedHash(l.payload, hashIndex)
	}
	return l.computedBOCMetaHash(meta, idx, hashIndex)
}

func (l *lazyBOCLoader) cellMetaDepth(meta *lazyBOCComputedMeta, idx, level int) uint16 {
	info := l.cells[idx]
	hashIndex := info.levelMask().Apply(level).getHashIndex()
	if l.trustStoredMeta(info) {
		return info.storedDepth(l.payload, hashIndex)
	}
	return meta.depths[int(info.hashOffset)+hashIndex]
}

func (l *lazyBOCLoader) computedBOCMetaHash(meta *lazyBOCComputedMeta, idx, hashIndex int) []byte {
	offset := (int(l.cells[idx].hashOffset) + hashIndex) * hashSize
	return meta.hashes[offset : offset+hashSize]
}

func (l *lazyBOCLoader) setComputedBOCMeta(meta *lazyBOCComputedMeta, idx, hashIndex int, hash []byte, depth uint16) {
	offset := int(l.cells[idx].hashOffset) + hashIndex
	copy(meta.hashes[offset*hashSize:(offset+1)*hashSize], hash)
	meta.depths[offset] = depth
}

func (l *lazyBOCLoader) dataCellType(idx int) (Type, error) {
	info := l.cells[idx]
	typ := info.cellType(l.payload)
	if info.isSpecial() && typ == UnknownCellType {
		return typ, fmt.Errorf("unknown special cell type")
	}
	return typ, nil
}

func (l *lazyBOCLoader) validateBoundaryCell(meta *lazyBOCComputedMeta, idx int) error {
	// Boundary validation only borrows a descriptor. In a proof the
	// pruned branches can number in the thousands, all without children.
	info := l.cells[idx]
	c := Cell{data: info.body(l.payload), bitsSz: info.bitLen()}
	c.setSpecial(info.isSpecial())
	c.setLevelMask(info.levelMask())
	c.setRefsCount(info.refsCount())
	refCnt := c.refsCount()
	for ref := 0; ref < refCnt; ref++ {
		refIdx := l.cells[idx].refIndex(l.payload, ref, l.refSzBytes)
		loaded, err := l.createLazyCellWithMeta(meta, refIdx)
		if err != nil {
			return fmt.Errorf("failed to index ref %d: %w", ref, err)
		}
		c.refs[ref] = loaded
	}

	return validateBoundaryCell(&c)
}

func (info bocPayloadCellInfo) body(payload []byte) []byte {
	end := info.bodyOffset + cellBodyBytesSize(info.dsc2)
	return payload[info.bodyOffset:end:end]
}

func (info bocPayloadCellInfo) refIndex(payload []byte, ref, refSzBytes int) int {
	offset := info.bodyOffset + cellBodyBytesSize(info.dsc2) + ref*refSzBytes
	return dynIntFromPayloadSize(refSzBytes, payload[offset:offset+refSzBytes])
}

func (info bocPayloadCellInfo) hashes(payload []byte) []byte {
	hashesOffset, hashesSize, _ := info.hashesDepthsRange()
	return payload[hashesOffset : hashesOffset+hashesSize]
}

func (info bocPayloadCellInfo) depths(payload []byte) []byte {
	hashesOffset, hashesSize, depthsSize := info.hashesDepthsRange()
	depthsOffset := hashesOffset + hashesSize
	return payload[depthsOffset : depthsOffset+depthsSize]
}

func (info bocPayloadCellInfo) storedHash(payload []byte, hashIndex int) []byte {
	offset, _, _ := info.hashesDepthsRange()
	offset += hashIndex * hashSize
	return payload[offset : offset+hashSize]
}

func (info bocPayloadCellInfo) storedDepth(payload []byte, hashIndex int) uint16 {
	hashesOffset, hashesSize, _ := info.hashesDepthsRange()
	offset := hashesOffset + hashesSize + hashIndex*depthSize
	return binary.BigEndian.Uint16(payload[offset : offset+depthSize])
}

func (info bocPayloadCellInfo) fillStoredDepths(payload []byte, dst []uint16) {
	depths := info.depths(payload)
	for i := 0; i < info.levelMask().getHashesCount(); i++ {
		dst[i] = binary.BigEndian.Uint16(depths[i*depthSize : (i+1)*depthSize])
	}
}

func (info bocPayloadCellInfo) hashesDepthsRange() (int, int, int) {
	hashesCount := info.levelMask().getHashesCount()
	hashesSize := hashesCount * hashSize
	depthsSize := hashesCount * depthSize
	return info.bodyOffset - hashesSize - depthsSize, hashesSize, depthsSize
}

func (info bocPayloadCellInfo) levelMask() LevelMask {
	return LevelMask{info.dsc1 >> 5}
}

func (info bocPayloadCellInfo) refsCount() int {
	return int(info.dsc1 & 0b111)
}

func (info bocPayloadCellInfo) isSpecial() bool {
	return info.dsc1&0b1000 != 0
}

func (info bocPayloadCellInfo) withHashes() bool {
	return info.dsc1&0b10000 != 0
}

func (info bocPayloadCellInfo) hashDescriptor1(levelMask LevelMask) byte {
	return (info.dsc1 & 0b00001111) | (levelMask.Mask << 5)
}

func (info bocPayloadCellInfo) cellType(payload []byte) Type {
	if !info.isSpecial() {
		return OrdinaryCellType
	}
	if info.bitLen() < 8 {
		return UnknownCellType
	}

	body := info.body(payload)
	switch Type(body[0]) {
	case PrunedCellType:
		if info.bitLen() >= 288 {
			msk := LevelMask{body[1]}
			lvl := msk.GetLevel()
			if lvl > 0 && lvl <= 3 && info.bitLen() >= uint16(16+(256+16)*(msk.Apply(lvl-1).getHashIndex()+1)) {
				return PrunedCellType
			}
		}
	case MerkleProofCellType:
		if info.refsCount() == 1 && info.bitLen() == 280 {
			return MerkleProofCellType
		}
	case MerkleUpdateCellType:
		if info.refsCount() == 2 && info.bitLen() == 552 {
			return MerkleUpdateCellType
		}
	case LibraryCellType:
		if info.bitLen() == 8+256 {
			return LibraryCellType
		}
	}
	return UnknownCellType
}

func dynIntFromPayloadSize(size int, data []byte) int {
	switch size {
	case 1:
		return int(data[0])
	case 2:
		return int(binary.BigEndian.Uint16(data))
	case 3:
		return int(data[0])<<16 | int(data[1])<<8 | int(data[2])
	case 4:
		return int(binary.BigEndian.Uint32(data))
	default:
		return dynInt(data[:size])
	}
}
