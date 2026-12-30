package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"sync"
)

const bocViewReadWindowSize = 4 << 20

// BOCViewOptions configures a random-access BoC view.
type BOCViewOptions struct {
	// TrustedHashes takes the hashes and depths a cell stores in the BoC payload
	// instead of recomputing its metadata, and with it drops the reference's
	// cross-check that a declared level mask equals the union of the reference
	// masks. Cells without serialized metadata are still hashed normally. Only
	// enable it for data from a trusted source.
	TrustedHashes bool
	// RequireIndex rejects BoCs without an index table.
	RequireIndex bool
	// ValidateCRC validates the CRC32C trailer when the BoC carries one.
	ValidateCRC bool
	// BuildIndex scans non-indexed BoCs and builds an in-memory index.
	BuildIndex bool
}

// BOCCellRefs is the compact list of referenced BoC cell indexes.
type BOCCellRefs struct {
	Items [4]uint32
	Count uint8
}

// BOCCellMeta is the storage-visible metadata of a BoC cell.
type BOCCellMeta struct {
	Hash      Hash
	LevelMask LevelMask
	Hashes    [4]Hash
	Depths    [4]uint16
	Count     uint8
	Stored    bool
}

// BOCCellView is a decoded BoC cell record.
//
// Body points into the scratch buffer returned by BOCView.ReadCell. Callers
// should consume it before reusing that buffer.
type BOCCellView struct {
	Index uint32
	D1    byte
	D2    byte
	Bits  uint16
	Body  []byte
	Refs  BOCCellRefs
	Meta  BOCCellMeta
}

// BOCView exposes random-access cells from a BoC without loading the full BoC
// payload or materializing a Cell tree.
type BOCView struct {
	r    io.ReaderAt
	size int64

	cells uint32
	roots []uint32

	payloadOffset uint64
	payloadSize   uint64
	crcOffset     uint64

	refSize    uint8
	offsetSize uint8
	flags      bocFlags

	offsets32 []uint32
	offsets64 []uint64

	trustedHashes bool
	meta          *bocViewMetaStore

	mu          sync.Mutex
	windowStart uint64
	window      []byte
}

// BOCViewReader reads cells from a BOCView with a private read window and
// scratch buffer. Separate readers can be used concurrently after the view is
// opened. Body returned by ReadCell remains valid until the reader's next call.
type BOCViewReader struct {
	view *BOCView

	windowStart uint64
	window      []byte
	scratch     []byte
}

type bocViewMetaStore struct {
	offsets    []uint32
	hashes     []Hash
	depths     []uint16
	levelMasks []byte
	stored     []byte
}

type bocViewHeader struct {
	flags        bocFlags
	refSize      uint8
	offsetSize   uint8
	cells        uint32
	roots        []uint32
	payloadSize  uint64
	indexOffset  uint64
	payloadStart uint64
	crcOffset    uint64
}

// OpenBOCView opens a random-access BoC view over r.
func OpenBOCView(r io.ReaderAt, size int64, opts BOCViewOptions) (*BOCView, error) {
	if r == nil {
		return nil, errors.New("invalid boc")
	}
	if size <= 0 {
		return nil, errors.New("invalid boc size")
	}

	header, err := readBOCViewHeader(r, size)
	if err != nil {
		return nil, err
	}
	if opts.RequireIndex && !header.flags.hasIndex {
		return nil, errors.New("boc index is required")
	}

	view := &BOCView{
		r:             r,
		size:          size,
		cells:         header.cells,
		roots:         header.roots,
		payloadOffset: header.payloadStart,
		payloadSize:   header.payloadSize,
		crcOffset:     header.crcOffset,
		refSize:       header.refSize,
		offsetSize:    header.offsetSize,
		flags:         header.flags,
		trustedHashes: opts.TrustedHashes,
	}

	if header.flags.hasIndex {
		// The index and the first read window are consumed in order.
		// Reuse the same backing storage without marking any bytes valid.
		if size <= bocViewReadWindowSize {
			view.window = make([]byte, 0, int(size))
		}
		if err = view.loadIndex(header.indexOffset); err != nil {
			return nil, err
		}
	} else if opts.BuildIndex {
		if err = view.buildIndex(); err != nil {
			return nil, err
		}
	} else {
		return nil, errors.New("boc index is missing")
	}

	if opts.ValidateCRC && header.flags.HasCrc32c {
		if err = view.validateCRC(); err != nil {
			return nil, err
		}
	}

	if err = view.buildMeta(); err != nil {
		return nil, err
	}
	return view, nil
}

func (v *BOCView) Cells() uint32 {
	if v == nil {
		return 0
	}
	return v.cells
}

func (v *BOCView) Roots() []uint32 {
	if v == nil || len(v.roots) == 0 {
		return nil
	}
	roots := make([]uint32, len(v.roots))
	copy(roots, v.roots)
	return roots
}

// HashAtLevel returns the cell hash visible at the requested level.
func (m BOCCellMeta) HashAtLevel(level int) Hash {
	if m.Count == 0 {
		return Hash{}
	}
	if level < 0 {
		level = _DataCellMaxLevel
	}
	hashIndex := m.LevelMask.Apply(level).getHashIndex()
	if hashIndex >= int(m.Count) {
		hashIndex = int(m.Count) - 1
	}
	return m.Hashes[hashIndex]
}

// DepthAtLevel returns the cell depth visible at the requested level.
func (m BOCCellMeta) DepthAtLevel(level int) uint16 {
	if m.Count == 0 {
		return 0
	}
	if level < 0 {
		level = _DataCellMaxLevel
	}
	hashIndex := m.LevelMask.Apply(level).getHashIndex()
	if hashIndex >= int(m.Count) {
		hashIndex = int(m.Count) - 1
	}
	return m.Depths[hashIndex]
}

// CellMeta returns precomputed metadata for a BoC cell without reading its
// serialized body again.
func (v *BOCView) CellMeta(idx uint32) (out BOCCellMeta, err error) {
	err = v.cellMeta(idx, &out)
	return
}

func (v *BOCView) cellMeta(idx uint32, meta *BOCCellMeta) error {
	if v == nil {
		return errors.New("boc view is nil")
	}
	if idx >= v.cells {
		return errors.New("invalid cell index")
	}

	v.fillCellMeta(idx, meta)
	return nil
}

// CellMetaInto writes the metadata for idx to meta without rereading
// the cell body. The caller can reuse meta across calls. On error,
// CellMetaInto leaves meta unchanged.
func (v *BOCView) CellMetaInto(idx uint32, meta *BOCCellMeta) error {
	if v == nil {
		return errors.New("boc view is nil")
	}
	if idx >= v.cells {
		return errors.New("invalid cell index")
	}

	if meta == nil {
		return errors.New("cell metadata destination is nil")
	}
	*meta = BOCCellMeta{}
	v.fillCellMeta(idx, meta)
	return nil
}

// Cell loads one BoC cell using an internal scratch allocation.
func (v *BOCView) Cell(idx uint32) (out BOCCellView, err error) {
	_, err = v.readCell(idx, nil, &out)
	return
}

// NewReader creates a cell reader with an independent read window and scratch
// buffer. Use one reader per goroutine when reading a view concurrently.
func (v *BOCView) NewReader() *BOCViewReader {
	return &BOCViewReader{view: v}
}

// ReadCell loads one BoC cell. The returned scratch slice owns cell.Body and
// can be reused by the caller on the next ReadCell call.
func (v *BOCView) ReadCell(idx uint32, scratch []byte) (out BOCCellView, buf []byte, err error) {
	buf, err = v.readCell(idx, scratch, &out)
	return
}

func (v *BOCView) readCell(idx uint32, scratch []byte, out *BOCCellView) ([]byte, error) {
	start, scratch, err := v.cellReadBuffer(idx, scratch)
	if err != nil {
		return scratch, err
	}
	if err = v.readPayloadAt(scratch, start); err != nil {
		return scratch, err
	}

	return scratch, v.parseCell(idx, scratch, out)
}

// ReadCell loads one cell. Body in the returned view remains valid until the
// next ReadCell call on this reader.
func (r *BOCViewReader) ReadCell(idx uint32) (out BOCCellView, err error) {
	err = r.readCell(idx, &out)
	return
}

func (r *BOCViewReader) readCell(idx uint32, out *BOCCellView) error {
	start, scratch, err := r.view.cellReadBuffer(idx, r.scratch)
	r.scratch = scratch
	if err != nil {
		return err
	}
	if err = r.readPayloadAt(r.scratch, start); err != nil {
		return err
	}

	return r.view.parseCell(idx, r.scratch, out)
}

func (v *BOCView) cellReadBuffer(idx uint32, scratch []byte) (uint64, []byte, error) {
	if v == nil {
		return 0, scratch, errors.New("boc view is nil")
	}
	if idx >= v.cells {
		return 0, scratch, errors.New("invalid cell index")
	}

	start := v.cellStart(idx)
	end := v.cellEnd(idx)
	if end < start || end > v.payloadSize {
		return 0, scratch, errors.New("invalid cell index")
	}
	cellSize := end - start
	if cellSize > maxSerializedBOCCellBytes {
		return 0, scratch, fmt.Errorf("cell #%d is too large: %d", idx, cellSize)
	}

	if cap(scratch) < int(cellSize) {
		scratch = make([]byte, int(cellSize))
	}
	scratch = scratch[:int(cellSize)]
	return start, scratch, nil
}

func (v *BOCView) parseCell(idx uint32, data []byte, out *BOCCellView) error {
	if len(data) >= 2 && v.refSize == 2 && data[0]&7 <= 4 {
		n := int(data[0] & 7)
		pos := 2
		if data[0]&16 != 0 {
			pos += (LevelMask{Mask: data[0] >> 5}).getHashesCount() * (hashSize + depthSize)
		}
		size := cellBodyBytesSize(data[1])
		if stop := pos + size; stop+n*2 == len(data) {
			bits, ok := uint16(size*8), true
			if data[1]&1 != 0 {
				bits, ok = cellBodyBitsSizeFromLast(size, data[stop-1])
			}
			if ok {
				out.Index = idx
				out.D1 = data[0] &^ 16
				out.D2 = data[1]
				out.Bits = bits
				out.Body = data[pos:stop:stop]
				out.Refs.Count = uint8(n)
				for j := 0; j < n; j++ {
					out.Refs.Items[j] = uint32(binary.BigEndian.Uint16(data[stop+2*j:]))
				}
				v.fillCellMeta(idx, &out.Meta)
				return nil
			}
		}
	}
	info, next, err := parseBOCPayloadCellInfo(data, 0, len(data), int(v.refSize), true)
	if err != nil {
		return fmt.Errorf("invalid cell #%d: %w", idx, err)
	}
	if next != len(data) {
		return fmt.Errorf("invalid indexed cell boundary for cell #%d", idx)
	}

	out.Index = idx
	out.D1 = info.dsc1 &^ 16
	out.D2 = info.dsc2
	out.Bits = info.bitLen()
	out.Body = info.body(data)
	out.Refs = bocCellRefsFromInfo(info, data, int(v.refSize))
	v.fillCellMeta(idx, &out.Meta)
	return nil
}

func readBOCViewHeader(r io.ReaderAt, size int64) (bocViewHeader, error) {
	var header bocViewHeader
	br := bocViewReader{r: r, size: size}

	var magic [4]byte
	if err := br.readFull(magic[:]); err != nil {
		return header, errors.New("invalid boc")
	}

	legacyIndexed := false
	switch {
	case matchBOCMagic(magic[:], bocMagic):
	case matchBOCMagic(magic[:], bocIdxMagic):
		legacyIndexed = true
	case matchBOCMagic(magic[:], bocIdxCRC32CMagic):
		legacyIndexed = true
	default:
		return header, errors.New("invalid boc magic header")
	}

	flagsByte, err := br.readByte()
	if err != nil {
		return header, fmt.Errorf("failed to read boc flags: %w", err)
	}
	flags, cellNumSizeBytes := parseBOCFlags(flagsByte)
	if legacyIndexed {
		flags.hasIndex = true
		flags.HasCrc32c = matchBOCMagic(magic[:], bocIdxCRC32CMagic)
		flags.hasCacheBits = false
	}
	if cellNumSizeBytes < 1 || cellNumSizeBytes > 4 {
		return header, errors.New("invalid boc size descriptor")
	}

	dataSize, err := br.readByte()
	if err != nil {
		return header, fmt.Errorf("failed to read boc offset descriptor: %w", err)
	}
	dataSizeBytes := int(dataSize)
	if dataSizeBytes < 1 || dataSizeBytes > 8 {
		return header, errors.New("invalid boc offset descriptor")
	}

	cellsNum, err := br.readDynInt(cellNumSizeBytes)
	if err != nil {
		return header, fmt.Errorf("failed to read cells count: %w", err)
	}
	rootsNum, err := br.readDynInt(cellNumSizeBytes)
	if err != nil {
		return header, fmt.Errorf("failed to read roots count: %w", err)
	}
	if cellsNum <= 0 || rootsNum <= 0 {
		return header, errors.New("invalid boc counters")
	}
	if legacyIndexed && rootsNum != 1 {
		return header, errors.New("invalid boc counters")
	}
	if MaxBOCCells > 0 && cellsNum > MaxBOCCells {
		return header, fmt.Errorf("too many cells in boc: %d > %d", cellsNum, MaxBOCCells)
	}
	if MaxBOCRoots > 0 && rootsNum > MaxBOCRoots {
		return header, fmt.Errorf("too many roots in boc: %d > %d", rootsNum, MaxBOCRoots)
	}

	absentNum, err := br.readDynInt(cellNumSizeBytes)
	if err != nil {
		return header, fmt.Errorf("failed to read absent count: %w", err)
	}
	// the reference bounds the absent count by the cell count alone
	if absentNum < 0 || absentNum > cellsNum {
		return header, errors.New("invalid boc counters")
	}

	dataLen, err := br.readDynInt(dataSizeBytes)
	if err != nil {
		return header, fmt.Errorf("failed to read cells data size: %w", err)
	}
	if minDataLen := cellsNum*(2+cellNumSizeBytes) - cellNumSizeBytes; cellsNum > 0 && dataLen < minDataLen {
		return header, errors.New("invalid boc cells data size")
	}
	maxPayloadBytes := maxBOCPayloadBytes()
	if maxPayloadBytes > 0 && dataLen > maxPayloadBytes {
		return header, fmt.Errorf("boc cells data size is too big: %d > %d", dataLen, maxPayloadBytes)
	}
	if cellsNum > 0 && uint64(dataLen) > uint64(cellsNum)*maxBOCDeclaredPayloadBytesPerCell {
		return header, fmt.Errorf("boc cells data size is too big for cells count: data len %d, cells %d", dataLen, cellsNum)
	}
	if flags.hasCacheBits && !flags.hasIndex {
		return header, fmt.Errorf("cache flag cant be set without index flag")
	}

	rootsIndex := make([]uint32, rootsNum)
	if legacyIndexed {
		rootsIndex[0] = 0
	} else {
		for i := 0; i < rootsNum; i++ {
			rootIndex, err := br.readDynInt(cellNumSizeBytes)
			if err != nil {
				return header, fmt.Errorf("failed to read root index: %w", err)
			}
			if rootIndex < 0 || rootIndex >= cellsNum {
				return header, errors.New("invalid root index")
			}
			rootsIndex[i] = uint32(rootIndex)
		}
	}

	indexOffset := uint64(br.offset)
	if flags.hasIndex {
		indexBytes := uint64(cellsNum) * uint64(dataSizeBytes)
		if uint64(size)-indexOffset < indexBytes {
			return header, io.ErrUnexpectedEOF
		}
		br.offset += int64(indexBytes)
	}

	payloadStart := uint64(br.offset)
	crcOffset := payloadStart + uint64(dataLen)
	totalSize := crcOffset
	if flags.HasCrc32c {
		totalSize += 4
	}
	if totalSize != uint64(size) {
		return header, fmt.Errorf("unexpected trailing data after boc payload: %d bytes", uint64(size)-totalSize)
	}

	return bocViewHeader{
		flags:        flags,
		refSize:      uint8(cellNumSizeBytes),
		offsetSize:   uint8(dataSizeBytes),
		cells:        uint32(cellsNum),
		roots:        rootsIndex,
		payloadSize:  uint64(dataLen),
		indexOffset:  indexOffset,
		payloadStart: payloadStart,
		crcOffset:    crcOffset,
	}, nil
}

type bocViewReader struct {
	r      io.ReaderAt
	size   int64
	offset int64
}

func (r *bocViewReader) readByte() (byte, error) {
	var buf [1]byte
	if err := r.readFull(buf[:]); err != nil {
		return 0, err
	}
	return buf[0], nil
}

func (r *bocViewReader) readDynInt(size int) (int, error) {
	var buf [8]byte
	if size < 0 || size > len(buf) {
		return 0, errors.New("invalid dynamic integer size")
	}
	if err := r.readFull(buf[:size]); err != nil {
		return 0, err
	}
	return dynInt(buf[:size]), nil
}

func (r *bocViewReader) readFull(buf []byte) error {
	if len(buf) == 0 {
		return nil
	}
	if r.offset < 0 || int64(len(buf)) > r.size-r.offset {
		return io.ErrUnexpectedEOF
	}
	n, err := r.r.ReadAt(buf, r.offset)
	if n != len(buf) {
		if err == nil {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	r.offset += int64(len(buf))
	return nil
}

func (v *BOCView) loadIndex(indexOffset uint64) error {
	if v.offsetSize <= 4 {
		v.offsets32 = make([]uint32, v.cells)
	} else {
		v.offsets64 = make([]uint64, v.cells)
	}

	const indexReadChunkSize = 4 << 20
	entrySize := int(v.offsetSize)
	indexBytes := uint64(v.cells) * uint64(entrySize)
	bufferSize := bocAdaptiveBufferSize(indexBytes, indexReadChunkSize)
	entriesPerChunk := bufferSize / entrySize
	if entriesPerChunk == 0 {
		entriesPerChunk = 1
	}
	data := v.prepareScratch(entriesPerChunk * entrySize)
	defer v.releaseScratch()

	var last, invalid uint32
	var shift uint
	if v.flags.hasCacheBits {
		shift = 1
	}
	packed := entrySize == 3 || entrySize == 2
	for first := uint32(0); first < v.cells; {
		count := uint32(entriesPerChunk)
		if left := v.cells - first; count > left {
			count = left
		}
		chunkBytes := int(count) * entrySize
		offset := indexOffset + uint64(first)*uint64(v.offsetSize)
		if err := v.readDirectAt(data[:chunkBytes], offset); err != nil {
			return fmt.Errorf("failed to read custom index, err: %w", err)
		}

		if packed {
			var flag uint32
			last, flag = unpackBOCIndex(v.offsets32[first:first+count], data[:chunkBytes], entrySize, shift, last)
			invalid |= flag
			first += count
			continue
		}
		for j := uint32(0); j < count; j++ {
			pos := int(j) * entrySize
			raw := uint64(dynInt(data[pos : pos+entrySize]))
			if v.flags.hasCacheBits {
				raw >>= 1
			}
			if v.offsets32 != nil {
				if raw > uint64(^uint32(0)) {
					return errors.New("boc index offset is too large")
				}
				v.offsets32[first+j] = uint32(raw)
			} else {
				v.offsets64[first+j] = raw
			}
		}
		first += count
	}

	if packed {
		// Check the sequence after reading every chunk, just like
		// the general path. A later ReaderAt failure takes priority.
		if invalid>>31 != 0 || uint64(last) > v.payloadSize {
			return errors.New("invalid cell index")
		}
		return nil
	}
	prev := uint64(0)
	for i := uint32(0); i < v.cells; i++ {
		end := v.cellEnd(i)
		if end < prev || end > v.payloadSize {
			return errors.New("invalid cell index")
		}
		prev = end
	}
	return nil
}

// unpackBOCIndex decodes one complete chunk of 16- or 24-bit entries.
// A decreasing pair sets bit 31 on subtraction. Offsets fit in 24 bits,
// so a genuine forward difference cannot set this bit. The last entry
// bounds the whole payload once all chunks are known to be ordered.
func unpackBOCIndex(out []uint32, data []byte, width int, shift uint, prev uint32) (uint32, uint32) {
	shift &= 1
	var invalid uint32
	if width == 3 {
		// Leave one complete entry for the final 32-bit read.
		for len(out) >= 5 {
			_ = data[12]
			v0 := binary.BigEndian.Uint32(data) >> (8 + shift)
			v1 := binary.BigEndian.Uint32(data[3:]) >> (8 + shift)
			v2 := binary.BigEndian.Uint32(data[6:]) >> (8 + shift)
			v3 := binary.BigEndian.Uint32(data[9:]) >> (8 + shift)
			out[0] = v0
			out[1] = v1
			out[2] = v2
			out[3] = v3
			if v1 < v0 || v0 < prev || v3 < v2 || v2 < v1 {
				invalid = 1 << 31
			}
			prev = v3
			data, out = data[12:], out[4:]
		}
	} else {
		// Shifting a pair right may copy the first cache bit into the next
		// offset. The lower field retains only the bits above its cache flag.
		mask := uint32(0xffff) >> shift
		for len(out) >= 4 {
			_ = data[7]
			pair0 := binary.BigEndian.Uint32(data) >> shift
			a0, b0 := pair0>>16, pair0&mask
			out[0], out[1] = a0, b0
			if b0 < a0 || a0 < prev {
				invalid = 1 << 31
			}
			pair2 := binary.BigEndian.Uint32(data[4:]) >> shift
			a2, b2 := pair2>>16, pair2&mask
			out[2], out[3] = a2, b2
			if b2 < a2 || a2 < b0 {
				invalid = 1 << 31
			}
			prev = b2
			data, out = data[8:], out[4:]
		}
	}
	for i := range out {
		v := uint32(binary.BigEndian.Uint16(data))
		if width == 3 {
			v = v<<8 | uint32(data[2])
		}
		v >>= shift
		invalid |= v - prev
		prev, out[i] = v, v
		data = data[width:]
	}
	return prev, invalid
}

// Opening is single-threaded. Only published views need the shared lock.
func (v *BOCView) readOpeningPayload(dst []byte, offset uint64) error {
	return v.readAtWithWindow(dst, v.payloadOffset+offset, &v.windowStart, &v.window)
}

func (v *BOCView) buildIndex() error {
	if v.payloadSize > uint64(^uint32(0)) {
		v.offsets64 = make([]uint64, v.cells)
	} else {
		v.offsets32 = make([]uint32, v.cells)
	}

	offset := uint64(0)
	var infoBuf [3]byte
	// A small payload fits the window populated by the first descriptor
	// read. Use the same first ReadAt, then scan its bytes directly.
	if v.refSize == 2 && v.size <= bocViewReadWindowSize && v.payloadSize >= 2 && v.cells >= 128 {
		if err := v.readOpeningPayload(infoBuf[:2], 0); err != nil {
			return fmt.Errorf("invalid cell #0: %w", err)
		}
		if v.windowStart == 0 && v.payloadOffset+v.payloadSize <= uint64(len(v.window)) &&
			indexViewPayload(v.offsets32, v.window[v.payloadOffset:v.payloadOffset+v.payloadSize]) {
			return nil
		}
	}
	var refsBuf [4 * 4]byte
	for i := uint32(0); i < v.cells; i++ {
		end := v.payloadSize
		info, cellSize, err := v.readCellInfoAt(offset, end, &infoBuf)
		if err != nil {
			return fmt.Errorf("invalid cell #%d: %w", i, err)
		}

		refsSize := info.refsCount() * int(v.refSize)
		if refsSize > 0 {
			refs := refsBuf[:refsSize]
			if err = v.readOpeningPayload(refs, offset+uint64(info.bodyOffset+cellBodyBytesSize(info.dsc2))); err != nil {
				return fmt.Errorf("invalid cell #%d: %w", i, err)
			}

			for ref := 0; ref < info.refsCount(); ref++ {
				refOffset := ref * int(v.refSize)
				refIdx := uint32(dynIntFromPayloadSize(int(v.refSize), refs[refOffset:refOffset+int(v.refSize)]))
				if refIdx == i {
					return errors.New("recursive reference of cells")
				}
				if refIdx < i {
					return errors.New("reference to index which is behind parent cell")
				}
				if refIdx >= v.cells {
					return errors.New("invalid index, out of scope")
				}
			}
		}
		offset += cellSize
		v.setCellEnd(i, offset)
	}
	if offset != v.payloadSize {
		return errors.New("failed to parse cells payload, corrupted data")
	}
	return nil
}

// indexViewPayload fills the offsets for complete, resident records
// with two-byte references. On failure, buildIndex supplies the original
// error and cell number. The fallback overwrites every consumed offset.
func indexViewPayload(ends []uint32, data []byte) bool {
	off := 0
	for i := range ends {
		var info bocPayloadCellInfo
		next := scanBOCRecord2(data, off, len(data), false, &info)
		if next == 0 {
			return false
		}
		off = next - info.refsCount()*2
		for ; off < next; off += 2 {
			id := int(binary.BigEndian.Uint16(data[off:]))
			if id <= i || id >= len(ends) {
				return false
			}
		}
		ends[i] = uint32(next)
	}
	return off == len(data)
}

// A small BOC is already resident after CRC verification or index
// construction. Count the significant levels directly from its descriptors
// to size both metadata tables once. Large views keep using windows.
func (v *BOCView) metaCapacity() int {
	if v.windowStart != 0 || v.payloadOffset+v.payloadSize > uint64(len(v.window)) {
		return int(v.cells)
	}
	data := v.window[v.payloadOffset : v.payloadOffset+v.payloadSize]
	n := 0
	if v.offsets32 != nil {
		var pos uint32
		for _, end := range v.offsets32 {
			if uint(pos) >= uint(len(data)) {
				return int(v.cells)
			}
			n += LevelMask{Mask: data[pos] >> 5}.getHashesCount()
			pos = end
		}
		return n
	}
	for i := uint32(0); i < v.cells; i++ {
		pos := v.cellStart(i)
		if pos >= uint64(len(data)) {
			return int(v.cells)
		}
		n += LevelMask{Mask: data[pos] >> 5}.getHashesCount()
	}
	return n
}

func (v *BOCView) buildMeta() error {
	// A small indexed file without a CRC pass may still have an empty
	// window. Fetch the same window that the last record would read,
	// before counting levels. Invalid lengths keep the normal error path.
	if len(v.window) == 0 && v.size <= bocViewReadWindowSize {
		last := v.cells - 1
		start := v.cellStart(last)
		if n := v.cellEnd(last) - start; n > 0 && n <= maxSerializedBOCCellBytes {
			var b [1]byte
			if err := v.readOpeningPayload(b[:], start); err != nil {
				return err
			}
		}
	}
	capacity := v.metaCapacity()
	v.meta = &bocViewMetaStore{
		offsets:    make([]uint32, v.cells),
		hashes:     make([]Hash, 0, capacity),
		depths:     make([]uint16, 0, capacity),
		levelMasks: make([]byte, v.cells),
	}
	if v.trustedHashes {
		v.meta.stored = make([]byte, (v.cells+7)/8)
	}

	var scratch, direct []byte
	if v.refSize == 2 && v.offsets32 != nil && v.windowStart == 0 && v.payloadOffset+v.payloadSize <= uint64(len(v.window)) {
		direct = v.window[v.payloadOffset : v.payloadOffset+v.payloadSize]
	}
	var hashBuf, high cellHashBuf
	for idx := v.cells; idx > 0; idx-- {
		i := idx - 1
		if direct != nil {
			var start uint32
			if i > 0 {
				start = v.offsets32[i-1]
			}
			if v.finishSimpleViewCell(i, direct[start:v.offsets32[i]], &hashBuf, &high) {
				continue
			}
		}
		cell, next, err := v.readCellNoMeta(i, scratch)
		scratch = next
		if err != nil {
			return err
		}
		if err = v.validateCellRefs(i, cell.info, cell.data); err != nil {
			return fmt.Errorf("invalid cell #%d: %w", i, err)
		}

		levelMask := cell.info.levelMask()
		hashesCount := levelMask.getHashesCount()
		if uint64(len(v.meta.hashes))+uint64(hashesCount) > uint64(^uint32(0)) {
			return errors.New("too many cell hashes")
		}
		v.meta.offsets[i] = uint32(len(v.meta.hashes))
		v.meta.levelMasks[i] = levelMask.Mask
		end := len(v.meta.hashes) + hashesCount
		if end <= cap(v.meta.hashes) && end <= cap(v.meta.depths) {
			v.meta.hashes = v.meta.hashes[:end]
			v.meta.depths = v.meta.depths[:end]
		} else {
			var emptyHashes [4]Hash
			var emptyDepths [4]uint16
			v.meta.hashes = append(v.meta.hashes, emptyHashes[:hashesCount]...)
			v.meta.depths = append(v.meta.depths, emptyDepths[:hashesCount]...)
		}
		trustedMeta := v.trustStoredMeta(cell.info)
		if trustedMeta {
			v.setStoredMeta(i)
			v.storeTrustedCellMeta(i, cell.info, cell.data)
			if cell.info.isSpecial() {
				typ := cell.info.cellType(cell.data)
				if typ == UnknownCellType {
					return fmt.Errorf("invalid cell #%d: unknown special cell type", i)
				}
				if err = v.validateSpecialCell(cell.info, cell.data, typ); err != nil {
					return fmt.Errorf("invalid cell #%d: %w", i, err)
				}
			}
			continue
		}
		if err = v.computeCellMeta(i, cell.info, cell.data, &hashBuf); err != nil {
			return fmt.Errorf("invalid cell #%d: %w", i, err)
		}
	}
	return nil
}

func (v *BOCView) validateCellRefs(idx uint32, info bocPayloadCellInfo, data []byte) error {
	for ref := 0; ref < info.refsCount(); ref++ {
		refIdx := uint32(info.refIndex(data, ref, int(v.refSize)))
		if refIdx == idx {
			return errors.New("recursive reference of cells")
		}
		if refIdx < idx {
			return errors.New("reference to index which is behind parent cell")
		}
		if refIdx >= v.cells {
			return errors.New("invalid index, out of scope")
		}
	}
	return nil
}

type bocViewCellData struct {
	info bocPayloadCellInfo
	data []byte
}

func (v *BOCView) readCellNoMeta(idx uint32, scratch []byte) (bocViewCellData, []byte, error) {
	var out bocViewCellData
	start := v.cellStart(idx)
	end := v.cellEnd(idx)
	if end < start || end > v.payloadSize {
		return out, scratch, errors.New("invalid cell index")
	}
	cellSize := end - start
	if cellSize > maxSerializedBOCCellBytes {
		return out, scratch, fmt.Errorf("cell #%d is too large: %d", idx, cellSize)
	}
	// Only buildMeta calls this, before the view is published. It
	// consumes a complete record before reading the next one.
	var data []byte
	off := v.payloadOffset + start
	if off >= v.windowStart && off+cellSize <= v.windowStart+uint64(len(v.window)) {
		pos := off - v.windowStart
		data = v.window[pos : pos+cellSize : pos+cellSize]
	} else {
		if cap(scratch) < int(cellSize) {
			scratch = make([]byte, int(cellSize))
		}
		scratch = scratch[:int(cellSize)]
		if err := v.readOpeningPayload(scratch, start); err != nil {
			return out, scratch, err
		}
		data = scratch
	}
	info, next, err := parseBOCPayloadCellInfo(data, 0, len(data), int(v.refSize), true)
	if err != nil {
		return out, scratch, fmt.Errorf("invalid cell #%d: %w", idx, err)
	}
	if next != len(data) {
		return out, scratch, fmt.Errorf("invalid indexed cell boundary for cell #%d", idx)
	}
	out.info = info
	out.data = data
	return out, scratch, nil
}

func (v *BOCView) readCellInfoAt(offset, end uint64, scratch *[3]byte) (bocPayloadCellInfo, uint64, error) {
	if end < offset || end > v.payloadSize {
		return bocPayloadCellInfo{}, 0, errors.New("invalid cell index")
	}
	if end-offset < 2 {
		return bocPayloadCellInfo{}, 0, errors.New("failed to parse cell header, corrupted data")
	}

	header := scratch[:2]
	if err := v.readOpeningPayload(header, offset); err != nil {
		return bocPayloadCellInfo{}, 0, err
	}

	info := bocPayloadCellInfo{
		dsc1: header[0],
		dsc2: header[1],
	}
	refsNum := info.refsCount()
	if refsNum > 4 {
		return bocPayloadCellInfo{}, 0, errors.New("too many refs in cell")
	}

	pos := offset + 2
	if info.withHashes() {
		hashesCount := info.levelMask().getHashesCount()
		hashesDepthsSize := uint64(hashesCount * (hashSize + depthSize))
		if end-pos < hashesDepthsSize {
			return bocPayloadCellInfo{}, 0, errors.New("failed to parse cell hashes, corrupted data")
		}
		pos += hashesDepthsSize
	}

	bodyBytes := uint64(cellBodyBytesSize(info.dsc2))
	if end-pos < bodyBytes {
		return bocPayloadCellInfo{}, 0, errors.New("failed to read cell payload, corrupted data")
	}
	bitsSz := uint16(bodyBytes * 8)
	if info.dsc2%2 != 0 {
		last := scratch[2:3]
		if err := v.readOpeningPayload(last, pos+bodyBytes-1); err != nil {
			return bocPayloadCellInfo{}, 0, err
		}
		var ok bool
		if bitsSz, ok = cellBodyBitsSizeFromLast(int(bodyBytes), last[0]); !ok {
			return bocPayloadCellInfo{}, 0, errors.New("invalid cell payload")
		}
	}
	info.bodyOffset = int(pos - offset)
	info.tailBits = byte(bitsSz & 7)
	pos += bodyBytes

	refsSize := uint64(refsNum) * uint64(v.refSize)
	if end-pos < refsSize {
		return bocPayloadCellInfo{}, 0, errors.New("failed to read cell refs, corrupted data")
	}
	pos += refsSize
	return info, pos - offset, nil
}

// finishSimpleViewCell handles a resident record whose child metadata
// is already complete. The view and its end offsets were validated before
// this reverse pass. Publish nothing until the record is fully checked.
// Other shapes and diagnostics stay on the normal reader path.
func (v *BOCView) finishSimpleViewCell(idx uint32, data []byte, low, high *cellHashBuf) bool {
	if len(data) < 2 {
		return false
	}
	m := v.meta
	slot := len(m.hashes)
	// For ordinary cells, accept masks zero and one and no stored
	// metadata. Higher masks and stored results use the general path.
	if data[0]&^0x20 > 4 {
		// A mask-one pruned branch carries a single hash and depth in
		// a 288-bit body. The second hash is the representation itself.
		if len(data) != 38 || data[0] != 0x28 || data[1] != 72 || data[2] != byte(PrunedCellType) || data[3] != 1 {
			return false
		}
		d := binary.BigEndian.Uint16(data[36:])
		if d > maxDepth || slot+2 > cap(m.hashes) || slot+2 > cap(m.depths) {
			return false
		}
		m.offsets[idx] = uint32(slot)
		m.levelMasks[idx] = 1
		m.hashes = m.hashes[:slot+2]
		m.depths = m.depths[:slot+2]
		m.hashes[slot] = *(*Hash)(data[4:])
		m.depths[slot], m.depths[slot+1] = d, 0
		*(*[38]byte)(low[:]) = *(*[38]byte)(data)
		sumSHA256Padded(&m.hashes[slot+1], low[:], len(data))
		return true
	}
	count := int(data[0] & 7)
	mask := data[0] >> 5
	pos := len(data) - count*2 // wire references are two bytes here
	if pos != 2+cellBodyBytesSize(data[1]) || data[1]&1 != 0 && data[pos-1]&127 == 0 {
		return false
	}
	var depth0, depth1 uint16
	var childMask byte
	highPos := 2 + hashSize
	refs := data[pos:]
	for j := 0; j < count; j++ {
		child := uint32(binary.BigEndian.Uint16(refs[2*j:]))
		// Child indices are in [idx+1, v.cells). Subtracting the
		// lower bound rejects backward and out-of-range references.
		if child-idx-1 >= v.cells-idx-1 {
			return false
		}
		off := m.offsets[child]
		level := m.levelMasks[child]
		childMask |= level
		d := m.depths[off]
		depth0 = max(depth0, d)
		binary.BigEndian.PutUint16(low[pos+2*j:], d)
		delta := count*depthSize + j*hashSize
		*(*Hash)(low[pos+delta:]) = m.hashes[off]
		if mask != 0 {
			if level > 1 {
				return false
			}
			off += uint32(level)
			d = m.depths[off]
			depth1 = max(depth1, d)
			binary.BigEndian.PutUint16(high[highPos+2*j:], d)
			*(*Hash)(high[highPos+delta:]) = m.hashes[off]
		}
	}
	if childMask != mask || depth0 >= maxDepth || depth1 >= maxDepth {
		return false
	}
	end := slot + 1 + int(mask)
	if end > cap(m.hashes) || end > cap(m.depths) {
		return false
	}
	m.hashes = m.hashes[:end]
	m.depths = m.depths[:end]
	m.offsets[idx] = uint32(slot)
	m.levelMasks[idx] = mask
	copy(low[:], data[:pos])
	low[0] = byte(count)
	if count != 0 {
		depth0++
	}
	m.depths[slot] = depth0
	size := count * (hashSize + depthSize)
	sumSHA256Padded(&m.hashes[slot], low[:], pos+size)
	if mask != 0 {
		high[0], high[1] = data[0], data[1]
		*(*Hash)(high[2:]) = m.hashes[slot]
		m.depths[slot+1] = depth1 + 1
		sumSHA256Padded(&m.hashes[slot+1], high[:], highPos+size)
	}
	return true
}

func (v *BOCView) computeCellMeta(idx uint32, info bocPayloadCellInfo, data []byte, buf *cellHashBuf) error {
	typ := info.cellType(data)
	if info.isSpecial() && typ == UnknownCellType {
		return fmt.Errorf("unknown special cell type")
	}

	// special cells are validated before hashing: pruned metadata is sliced
	// from the body by the descriptor level mask, which only validation binds
	// to the body length
	if info.isSpecial() {
		if err := v.validateSpecialCell(info, data, typ); err != nil {
			return err
		}
	}
	if typ == PrunedCellType {
		if err := v.computePrunedCellMeta(idx, info, data, buf); err != nil {
			return err
		}
	} else {
		if err := v.computeRegularCellMeta(idx, info, data, typ, buf); err != nil {
			return err
		}
	}
	if info.withHashes() {
		if err := v.validateStoredCellMeta(idx, info, data); err != nil {
			return err
		}
	}
	return nil
}

func (v *BOCView) storeTrustedCellMeta(idx uint32, info bocPayloadCellInfo, data []byte) {
	hashesCount := info.levelMask().getHashesCount()
	for hashIndex := 0; hashIndex < hashesCount; hashIndex++ {
		var hash Hash
		copy(hash[:], info.storedHash(data, hashIndex))
		v.setComputedMeta(idx, hashIndex, hash, info.storedDepth(data, hashIndex))
	}
}

func (v *BOCView) computeRegularCellMeta(idx uint32, info bocPayloadCellInfo, data []byte, typ Type, buf *cellHashBuf) error {
	body := info.body(data)
	levelMask := info.levelMask()
	refCnt := info.refsCount()
	level := levelMask.GetLevel()
	isMerkle := typ == MerkleProofCellType || typ == MerkleUpdateCellType

	var refIndexes [4]uint32
	var expectedMask byte
	for ref := 0; ref < refCnt; ref++ {
		refIdx := uint32(info.refIndex(data, ref, int(v.refSize)))
		refIndexes[ref] = refIdx
		expectedMask |= v.meta.levelMasks[refIdx]
	}
	if typ == OrdinaryCellType && levelMask.Mask != expectedMask {
		return fmt.Errorf("ordinary cell level mask mismatch")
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
			hash := v.computedMetaHash(idx, hashIndex-1)
			bufPos += copy(hashBuf[bufPos:], hash[:])
		}

		childLevelIndex := levelIndex
		if isMerkle {
			childLevelIndex++
		}

		var depth uint16
		for ref := 0; ref < refCnt; ref++ {
			childDepth := v.cellMetaDepth(refIndexes[ref], childLevelIndex)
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

		for ref := 0; ref < refCnt; ref++ {
			hash := v.cellMetaHash(refIndexes[ref], childLevelIndex)
			bufPos += copy(hashBuf[bufPos:], hash[:])
		}

		var sum Hash
		sumSHA256Padded(&sum, hashBuf, bufPos)
		v.setComputedMeta(idx, hashIndex, sum, depth)
		hashIndex++
	}
	return nil
}

func (v *BOCView) computePrunedCellMeta(idx uint32, info bocPayloadCellInfo, data []byte, buf *cellHashBuf) error {
	body := info.body(data)
	levelMask := info.levelMask()
	level := levelMask.GetLevel()
	storedMask := levelMask.Apply(level - 1)
	storedCount := storedMask.getHashesCount()

	hashesOffset := 2
	depthsOffset := hashesOffset + storedCount*hashSize
	for i := 0; i < storedCount; i++ {
		var hash Hash
		copy(hash[:], body[hashesOffset+i*hashSize:hashesOffset+(i+1)*hashSize])
		depth := binary.BigEndian.Uint16(body[depthsOffset+i*depthSize : depthsOffset+(i+1)*depthSize])
		v.setComputedMeta(idx, i, hash, depth)
	}

	hashBuf := buf[:]
	hashBuf[0] = info.hashDescriptor1(levelMask)
	hashBuf[1] = info.dsc2
	bufPos := 2 + copy(hashBuf[2:2+maxCellDataBytes], body)
	hashIndex := levelMask.getHashIndex()
	var sum Hash
	sumSHA256Padded(&sum, hashBuf, bufPos)
	v.setComputedMeta(idx, hashIndex, sum, 0)
	return nil
}

func (v *BOCView) validateStoredCellMeta(idx uint32, info bocPayloadCellInfo, data []byte) error {
	hashIndex := 0
	for level := 0; level <= info.levelMask().GetLevel(); level++ {
		if !info.levelMask().IsSignificant(level) {
			continue
		}

		hash := v.computedMetaHash(idx, hashIndex)
		if !bytes.Equal(info.storedHash(data, hashIndex), hash[:]) {
			return fmt.Errorf("serialized hash mismatch at level %d", level)
		}
		if info.storedDepth(data, hashIndex) != v.computedMetaDepth(idx, hashIndex) {
			return fmt.Errorf("serialized depth mismatch at level %d", level)
		}
		hashIndex++
	}
	return nil
}

func (v *BOCView) validateSpecialCell(info bocPayloadCellInfo, data []byte, typ Type) error {
	body := info.body(data)
	switch typ {
	case PrunedCellType:
		if info.refsCount() != 0 {
			return fmt.Errorf("pruned branch special cell has a cell reference")
		}
		if len(body) < 2 {
			return fmt.Errorf("not enough data for a pruned branch special cell")
		}
		if info.levelMask().Mask != body[1] {
			return fmt.Errorf("pruned branch level mask mismatch")
		}
		level := info.levelMask().GetLevel()
		if level > _DataCellMaxLevel || level == 0 {
			return fmt.Errorf("pruned branch has an invalid level")
		}
		storedHashes := info.levelMask().Apply(level - 1).getHashesCount()
		expectedBits := (2 + storedHashes*(hashSize+depthSize)) * 8
		if int(info.bitLen()) != expectedBits {
			return fmt.Errorf("not enough data for a pruned branch special cell")
		}
		depthOffset := 2 + storedHashes*hashSize
		for i := 0; i < storedHashes; i++ {
			if binary.BigEndian.Uint16(body[depthOffset+i*depthSize:]) > maxDepth {
				return fmt.Errorf("pruned branch depth exceeds maximum")
			}
		}
	case LibraryCellType:
		if info.refsCount() != 0 {
			return fmt.Errorf("library special cell has a cell reference")
		}
		if info.bitLen() != 8+256 {
			return fmt.Errorf("not enough data for a library special cell")
		}
		// reference DataCell keeps a zero level mask for library cells, and
		// BoC deserialization rejects any descriptor that disagrees
		if info.levelMask().Mask != 0 {
			return fmt.Errorf("library level mask mismatch")
		}
	case MerkleProofCellType:
		if info.bitLen() != 8+(hashSize+depthSize)*8 {
			return fmt.Errorf("not enough data for a merkle proof special cell")
		}
		if info.refsCount() != 1 {
			return fmt.Errorf("wrong references count for a merkle proof special cell")
		}
		refIdx := uint32(info.refIndex(data, 0, int(v.refSize)))
		refHash := v.cellMetaHash(refIdx, 0)
		if !bytes.Equal(body[1:1+hashSize], refHash[:]) {
			return fmt.Errorf("hash mismatch in a merkle proof special cell")
		}
		if binary.BigEndian.Uint16(body[1+hashSize:1+hashSize+depthSize]) != v.cellMetaDepth(refIdx, 0) {
			return fmt.Errorf("depth mismatch in a merkle proof special cell")
		}
		expectedMask := v.cellLevelMask(refIdx).Mask >> 1
		if info.levelMask().Mask != expectedMask {
			return fmt.Errorf("merkle proof level mask mismatch")
		}
	case MerkleUpdateCellType:
		if info.bitLen() != 8+(hashSize+depthSize)*8*2 {
			return fmt.Errorf("not enough data for a merkle update special cell")
		}
		if info.refsCount() != 2 {
			return fmt.Errorf("wrong references count for a merkle update special cell")
		}
		leftIdx := uint32(info.refIndex(data, 0, int(v.refSize)))
		rightIdx := uint32(info.refIndex(data, 1, int(v.refSize)))
		leftHash := v.cellMetaHash(leftIdx, 0)
		rightHash := v.cellMetaHash(rightIdx, 0)
		if !bytes.Equal(body[1:1+hashSize], leftHash[:]) {
			return fmt.Errorf("first hash mismatch in a merkle update special cell")
		}
		if !bytes.Equal(body[1+hashSize:1+hashSize*2], rightHash[:]) {
			return fmt.Errorf("second hash mismatch in a merkle update special cell")
		}
		firstDepthOff := 1 + hashSize*2
		secondDepthOff := firstDepthOff + depthSize
		if binary.BigEndian.Uint16(body[firstDepthOff:firstDepthOff+depthSize]) != v.cellMetaDepth(leftIdx, 0) {
			return fmt.Errorf("first depth mismatch in a merkle update special cell")
		}
		if binary.BigEndian.Uint16(body[secondDepthOff:secondDepthOff+depthSize]) != v.cellMetaDepth(rightIdx, 0) {
			return fmt.Errorf("second depth mismatch in a merkle update special cell")
		}
		expectedMask := (v.cellLevelMask(leftIdx).Mask | v.cellLevelMask(rightIdx).Mask) >> 1
		if info.levelMask().Mask != expectedMask {
			return fmt.Errorf("merkle update level mask mismatch")
		}
	default:
		return fmt.Errorf("unknown special cell type")
	}
	return nil
}

// fillCellMeta writes a validated record into a zero-initialized
// destination, avoiding intermediate copies of four hash values.
func (v *BOCView) fillCellMeta(idx uint32, meta *BOCCellMeta) {
	m := v.meta
	mask := LevelMask{Mask: m.levelMasks[idx]}
	off := int(m.offsets[idx])
	meta.LevelMask = mask
	if len(m.stored) > 0 {
		meta.Stored = m.stored[idx/8]&(1<<(idx&7)) != 0
	}
	meta.Hashes[0] = m.hashes[off]
	meta.Depths[0] = m.depths[off]
	if mask.Mask == 0 {
		meta.Count = 1
		meta.Hash = m.hashes[off]
		return
	}
	meta.Hashes[1] = m.hashes[off+1]
	meta.Depths[1] = m.depths[off+1]
	if mask.Mask == 1 {
		meta.Count = 2
		meta.Hash = m.hashes[off+1]
		return
	}
	count := mask.getHashesCount()
	meta.Count = uint8(count)
	for j := 2; j < count; j++ {
		meta.Hashes[j] = m.hashes[off+j]
		meta.Depths[j] = m.depths[off+j]
	}
	meta.Hash = m.hashes[off+count-1]
}

func (v *BOCView) cellMetaHash(idx uint32, level int) Hash {
	hashIndex := v.cellLevelMask(idx).Apply(level).getHashIndex()
	return v.computedMetaHash(idx, hashIndex)
}

func (v *BOCView) cellMetaDepth(idx uint32, level int) uint16 {
	hashIndex := v.cellLevelMask(idx).Apply(level).getHashIndex()
	return v.computedMetaDepth(idx, hashIndex)
}

func (v *BOCView) cellLevelMask(idx uint32) LevelMask {
	return LevelMask{Mask: v.meta.levelMasks[idx]}
}

func (v *BOCView) computedMetaHash(idx uint32, hashIndex int) Hash {
	return v.meta.hashes[int(v.meta.offsets[idx])+hashIndex]
}

func (v *BOCView) computedMetaDepth(idx uint32, hashIndex int) uint16 {
	return v.meta.depths[int(v.meta.offsets[idx])+hashIndex]
}

func (v *BOCView) setComputedMeta(idx uint32, hashIndex int, hash Hash, depth uint16) {
	offset := int(v.meta.offsets[idx]) + hashIndex
	v.meta.hashes[offset] = hash
	v.meta.depths[offset] = depth
}

func (v *BOCView) setStoredMeta(idx uint32) {
	if len(v.meta.stored) == 0 {
		return
	}
	v.meta.stored[idx/8] |= 1 << (idx & 7)
}

func (v *BOCView) trustStoredMeta(info bocPayloadCellInfo) bool {
	return v.trustedHashes && info.withHashes()
}

func bocCellRefsFromInfo(info bocPayloadCellInfo, data []byte, refSize int) BOCCellRefs {
	var refs BOCCellRefs
	refs.Count = uint8(info.refsCount())
	for i := 0; i < int(refs.Count); i++ {
		refs.Items[i] = uint32(info.refIndex(data, i, refSize))
	}
	return refs
}

func (v *BOCView) cellStart(idx uint32) uint64 {
	if idx == 0 {
		return 0
	}
	return v.cellEnd(idx - 1)
}

func (v *BOCView) cellEnd(idx uint32) uint64 {
	if v.offsets32 != nil {
		return uint64(v.offsets32[idx])
	}
	return v.offsets64[idx]
}

func (v *BOCView) setCellEnd(idx uint32, offset uint64) {
	if v.offsets32 != nil {
		v.offsets32[idx] = uint32(offset)
		return
	}
	v.offsets64[idx] = offset
}

func (v *BOCView) readPayloadAt(dst []byte, offset uint64) error {
	return v.readAt(dst, v.payloadOffset+offset)
}

func (r *BOCViewReader) readPayloadAt(dst []byte, offset uint64) error {
	return r.readAt(dst, r.view.payloadOffset+offset)
}

func (v *BOCView) prepareScratch(size int) []byte {
	if cap(v.window) < size {
		v.window = make([]byte, size)
	}
	v.windowStart = 0
	return v.window[:size]
}

func (v *BOCView) releaseScratch() {
	v.window = v.window[:0]
	v.windowStart = 0
}

func (v *BOCView) readDirectAt(dst []byte, offset uint64) error {
	if len(dst) == 0 {
		return nil
	}
	if offset > uint64(v.size) || uint64(len(dst)) > uint64(v.size)-offset {
		return io.ErrUnexpectedEOF
	}

	n, err := v.r.ReadAt(dst, int64(offset))
	if n == len(dst) {
		return nil
	}
	if err == nil {
		return io.ErrUnexpectedEOF
	}
	return err
}

func (v *BOCView) readAt(dst []byte, offset uint64) error {
	v.mu.Lock()
	defer v.mu.Unlock()

	return v.readAtWithWindow(
		dst,
		offset,
		&v.windowStart,
		&v.window,
	)
}

func (r *BOCViewReader) readAt(dst []byte, offset uint64) error {
	return r.view.readAtWithWindow(
		dst,
		offset,
		&r.windowStart,
		&r.window,
	)
}

func (v *BOCView) readAtWithWindow(dst []byte, offset uint64, windowStart *uint64, window *[]byte) error {
	if len(dst) == 0 {
		return nil
	}
	if offset > uint64(v.size) || uint64(len(dst)) > uint64(v.size)-offset {
		return io.ErrUnexpectedEOF
	}
	if len(dst) > bocViewReadWindowSize/2 {
		return v.readDirectAt(dst, offset)
	}

	windowEnd := *windowStart + uint64(len(*window))
	if offset >= *windowStart && offset+uint64(len(dst)) <= windowEnd {
		copy(dst, (*window)[offset-*windowStart:])
		return nil
	}

	nextWindowStart := offset / bocViewReadWindowSize * bocViewReadWindowSize
	windowSize := bocViewReadWindowSize
	if remain := uint64(v.size) - nextWindowStart; remain < uint64(windowSize) {
		windowSize = int(remain)
	}
	if offset+uint64(len(dst)) > nextWindowStart+uint64(windowSize) {
		return v.readDirectAt(dst, offset)
	}
	if cap(*window) < windowSize {
		*window = make([]byte, windowSize)
	}
	*window = (*window)[:windowSize]
	if err := v.readDirectAt(*window, nextWindowStart); err != nil {
		*window = (*window)[:0]
		return err
	}
	*windowStart = nextWindowStart
	copy(dst, (*window)[offset-nextWindowStart:])
	return nil
}

func (v *BOCView) validateCRC() error {
	if v.crcOffset+4 > uint64(v.size) {
		return io.ErrUnexpectedEOF
	}

	var stored [4]byte
	if err := v.readDirectAt(stored[:], v.crcOffset); err != nil {
		return fmt.Errorf("failed to read crc32c trailer: %w", err)
	}

	crc := uint32(0)
	buf := v.prepareScratch(bocAdaptiveBufferSize(v.crcOffset, bocViewReadWindowSize))
	for offset := uint64(0); offset < v.crcOffset; {
		n := len(buf)
		if remain := v.crcOffset - offset; remain < uint64(n) {
			n = int(remain)
		}
		if err := v.readDirectAt(buf[:n], offset); err != nil {
			return err
		}
		crc = crc32.Update(crc, castTable, buf[:n])
		offset += uint64(n)
	}
	if binary.LittleEndian.Uint32(stored[:]) != crc {
		return errors.New("checksum not matches")
	}
	// Reuse the checked input in buildMeta. A multi-window check leaves
	// only a partial final chunk in this scratch, so invalidate it.
	if uint64(len(buf)) == v.crcOffset {
		v.window = buf
	} else {
		v.releaseScratch()
	}
	return nil
}
