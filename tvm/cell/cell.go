package cell

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
)

type Type uint8

const (
	OrdinaryCellType     Type = 0x00
	PrunedCellType       Type = 0x01
	LibraryCellType      Type = 0x02
	MerkleProofCellType  Type = 0x03
	MerkleUpdateCellType Type = 0x04
	UnknownCellType      Type = 0xFF
)

type Hash [hashSize]byte

const maxDepth = 1024
const maxCellDataBytes = 128

// Cell is immutable once built or decoded. Unmarshalling JSON into an existing
// Cell overwrites it, so use a fresh destination while a parent cell, ReadSet
// or CellStorageStat still references it.
type Cell struct {
	data  []byte
	hash0 Hash
	refs  [4]*Cell
	meta  *cellMeta

	bitsSz uint16
	depth0 uint16
	flags  uint8
	// typ caches the resolved cell type in the struct padding, see resolveType.
	typ uint8
}

func (c *Cell) copy() *Cell {
	cp := *c
	cp.meta = cloneCellMeta(c.meta)
	return &cp
}

func (c *Cell) load() (*Cell, error) {
	return c.loadWithTrace(c.Trace())
}

func (c *Cell) loadWithTrace(trace *Trace) (*Cell, error) {
	if c == nil || !c.IsLazy() {
		return c, nil
	}
	return loadLazyPrunedRefWithTrace(c, trace)
}

func (c *Cell) BeginParse() (*Slice, error) {
	return c.beginParseWithTrace(c.Trace())
}

// Prewarm prepares the lazy Cell by loading its data and returns the loaded Cell or an error on failure.
func (c *Cell) Prewarm() (*Cell, error) {
	loaded, err := c.loadWithTrace(c.Trace())
	if err != nil {
		return nil, err
	}
	return loaded, nil
}

func (c *Cell) BeginParseWithoutTrace() (*Slice, error) {
	return c.beginParseWithTrace(nil)
}

// BeginParseWithTrace parses the cell using trace instead of the trace attached
// to the cell wrapper.
func (c *Cell) BeginParseWithTrace(trace *Trace) (*Slice, error) {
	return c.beginParseWithTrace(trace)
}

// BeginParseIntoWithTrace parses the cell into dst using trace instead of the
// trace attached to the cell. It is the allocation-free form of
// BeginParseWithTrace for traversal loops that keep trace context separately
// from immutable cells.
func (c *Cell) BeginParseIntoWithTrace(dst *Slice, trace *Trace) error {
	return c.beginParseIntoWithTrace(dst, trace)
}

func (c *Cell) beginParseWithTrace(trace *Trace) (*Slice, error) {
	s := new(Slice)
	if err := c.beginParseIntoWithTrace(s, trace); err != nil {
		return nil, err
	}
	return s, nil
}

// prunedParseDetector, when set, is notified every time a pruned branch is
// parsed as if it were content. Parsing one never fails — the boundary's own
// payload decodes as data, optional fields read as absent — so this is the only
// way to see the mistake on this side rather than on the far side of a proof.
var prunedParseDetector func(*Cell)

// SetPrunedParseDetector installs that notifier. It is a diagnostic, not a gate:
// legitimate readers parse boundaries (proof unwrapping, merkle updates), so the
// notifier decides what to do rather than the parser.
func SetPrunedParseDetector(fn func(*Cell)) {
	prunedParseDetector = fn
}

// Ordinary, already loaded cells need no notification or lazy resolution
// when the caller supplied no trace. Keep the cell itself, including its
// view level, so the child references are resolved at the right level.
func (c *Cell) tryParseOrdinary(dst *Slice, trace *Trace) bool {
	if trace != nil || c.flags&(cellFlagLazy|cellFlagSpecial) != 0 {
		return false
	}
	*dst = Slice{cell: c, bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}
	return true
}

func (c *Cell) beginParseIntoWithTrace(dst *Slice, trace *Trace) error {
	if c.tryParseOrdinary(dst, trace) {
		return nil
	}
	// Keep the active trace on the Slice so reference descent does not clone
	// otherwise immutable cells just to attach trace metadata.
	loaded, err := c.loadWithTrace(nil)
	if err != nil {
		return err
	}

	// The special flag is already in the cell's own word and is false for every
	// ordinary parse, so an inactive detector costs one bit test on the hottest
	// path in the package.
	if loaded.IsSpecial() && prunedParseDetector != nil && loaded.GetType() == PrunedCellType {
		prunedParseDetector(loaded)
	}
	if trace != nil {
		if err = trace.NotifyLoadError(loaded); err != nil {
			return err
		}
	}
	*dst = Slice{
		cell:   loaded,
		trace:  trace,
		bitEnd: loaded.bitsSz,
		refEnd: uint8(loaded.refsCount()),
	}
	return nil
}

// BeginParseInto is the value-form of BeginParse for tight descent loops:
// the caller owns dst and reuses it across iterations, so parsing does not
// allocate a new Slice per visited cell. Traces attached to the cell are
// honored the same way BeginParse does.
func (c *Cell) BeginParseInto(dst *Slice) error {
	return c.beginParseIntoWithTrace(dst, c.Trace())
}

// BeginParseIntoWithoutTrace is the value-form of BeginParseWithoutTrace:
// like BeginParseInto, but without attaching any trace to the parsed Slice.
func (c *Cell) BeginParseIntoWithoutTrace(dst *Slice) error {
	return c.beginParseIntoWithTrace(dst, nil)
}

func (c *Cell) MustBeginParse() *Slice {
	s, err := c.BeginParse()
	if err != nil {
		panic(err)
	}
	return s
}

func (c *Cell) Trace() *Trace {
	if c == nil || c.meta == nil {
		return nil
	}
	return c.meta.trace
}

func (c *Cell) WithTrace(trace *Trace) *Cell {
	if c == nil {
		return nil
	}
	if c.Trace() == trace {
		return c
	}
	if trace != nil && c.meta == nil {
		// A cell without metadata gaining a trace is by far the most repeated
		// cell operation in a traced collation, and going through copy() would
		// allocate the cell and then its metadata as two separate objects. The
		// resulting object graph is identical either way.
		fused := new(cellWithMeta)
		fused.c = *c
		fused.m.trace = trace
		fused.c.meta = &fused.m
		return &fused.c
	}
	if c.meta.lazyFlags&cellLazyBOC != 0 {
		// A raw BoC placeholder owns a resolver extension beyond cellMeta.
		// Keep the full metadata clone instead of truncating that extension.
		cp := c.copy()
		cp.meta.trace = trace
		return cp
	}
	if trace == nil && c.meta.extraHashes == nil && c.meta.viewOf == nil &&
		c.meta.lazyLoader == nil && c.meta.lazyFlags == 0 && c.meta.viewLevel == 0 {
		cp := *c
		cp.meta = nil
		return &cp
	}

	fused := new(cellWithMeta)
	fused.c = *c
	fused.m = *c.meta
	if c.meta.extraHashes != nil {
		extra := *c.meta.extraHashes
		fused.m.extraHashes = &extra
	}
	fused.m.trace = trace
	fused.c.meta = &fused.m
	return &fused.c
}

func (c *Cell) WithoutTrace() *Cell {
	return c.WithTrace(nil)
}

func (c *Cell) withTraceCombined(trace *Trace) *Cell {
	if c == nil || trace == nil {
		return c
	}
	current := c.Trace()
	combined := CombineTraces(current, trace)
	if combined == current {
		return c
	}
	return c.WithTrace(combined)
}

func (c *Cell) ToBuilder() *Builder {
	b := new(Builder)
	return c.ToBuilderInto(b)
}

// ToBuilderInto copies the cell into dst without allocating a Builder.
func (c *Cell) ToBuilderInto(dst *Builder) *Builder {
	refCnt := c.refsCount()
	*dst = Builder{}
	dst.bitsSz = uint(c.bitsSz)
	copy(dst.data[:], c.data)
	if rem := dst.bitsSz % 8; rem != 0 {
		dst.data[dst.bitsSz/8] &= byte(0xFF << (8 - rem))
	}

	dst.refsNum = uint8(refCnt)
	copy(dst.refs[:], c.refs[:refCnt])

	return dst
}

func (c *Cell) BitsSize() uint {
	return uint(c.bitsSz)
}

func (c *Cell) RefsNum() uint {
	return uint(c.refsCount())
}

func (c *Cell) MustPeekRef(i int) *Cell {
	ref, err := c.PeekRef(i)
	if err != nil {
		panic(err)
	}
	return ref
}

func (c *Cell) PeekRef(i int) (*Cell, error) {
	if i >= c.refsCount() {
		return nil, ErrNoMoreRefs
	}
	if i < 0 {
		return nil, ErrNegative
	}

	ref := c.refs[i]
	if c.meta == nil || ref == nil {
		return ref, nil
	}
	if c.meta.viewLevel != 0 {
		ref = ref.Virtualize(childEffectiveLevelFor(c, c.meta.viewLevel-1))
	}
	if t := c.meta.trace; t != nil {
		ref = ref.WithTrace(t.Child(i))
	}
	return ref, nil
}

// MustRefHashAt returns the hash of the i-th reference exactly as PeekRef would
// report it, without materializing a view of the child. PeekRef has to attach
// the parent's child trace to what it returns, which copies the cell and creates
// a trace node; callers that only want the identity of a reference — proof and
// size accounting walk every reference of every loaded cell — should not pay for
// a view they immediately discard. It panics on an out-of-range index, like
// MustPeekRef.
func (c *Cell) MustRefHashAt(i int) Hash {
	if i < 0 || i >= c.refsCount() {
		panic(ErrNoMoreRefs)
	}
	ref := c.refs[i]
	if ref == nil {
		panic(ErrNoMoreRefs)
	}
	if ref.meta == nil && ref.flags&cellFlagLevelMaskMask == 0 {
		return ref.hash0
	}
	// A virtual parent caps the visible child level. Select that level
	// directly instead of constructing a temporary child view.
	if c.IsVirtualized() {
		level := c.meta.viewLevel - 1
		if c.IsSpecial() {
			level = childEffectiveLevelFor(c, level)
		}
		return ref.HashKeyAt(int(level))
	}
	return *topHashRef(ref)
}

const defaultDumpLimit = uint64(16 << 30)

func (c *Cell) Dump(limitLength ...int) string {
	lim := defaultDumpLimit
	if len(limitLength) > 0 {
		lim = uint64(limitLength[0])
	}
	return c.dump(0, false, lim)
}

func (c *Cell) DumpBits(limitLength ...int) string {
	lim := defaultDumpLimit
	if len(limitLength) > 0 {
		lim = uint64(limitLength[0])
	}
	return c.dump(0, true, lim)
}

func (c *Cell) dump(deep int, bin bool, limitLength uint64) string {
	w := dumpWriter{limit: limitLength}
	c.writeDump(&w, deep, bin)
	return w.builder.String()
}

type dumpWriter struct {
	builder strings.Builder
	limit   uint64
}

func (w *dumpWriter) done() bool {
	return uint64(w.builder.Len()) >= w.limit
}

func (w *dumpWriter) writeByte(v byte) bool {
	if w.done() {
		return false
	}
	w.builder.WriteByte(v)
	return !w.done()
}

func (w *dumpWriter) writeString(v string) bool {
	if w.done() {
		return false
	}

	left := w.limit - uint64(w.builder.Len())
	if uint64(len(v)) > left {
		w.builder.WriteString(v[:int(left)])
		return false
	}
	w.builder.WriteString(v)
	return !w.done()
}

func (w *dumpWriter) writeIndent(deep int) bool {
	const spaces = "                                                                "

	left := deep * 2
	for left > 0 {
		chunk := min(left, len(spaces))
		if !w.writeString(spaces[:chunk]) {
			return false
		}
		left -= chunk
	}
	return true
}

func (c *Cell) writeDump(w *dumpWriter, deep int, bin bool) {
	var s Slice
	if err := c.beginParseIntoWithTrace(&s, nil); err != nil {
		// Keep the legacy root-error behavior: the limit historically applied
		// only after a cell was loaded successfully.
		if deep == 0 && w.builder.Len() == 0 {
			w.builder.WriteString("<failed to load cell: " + err.Error() + ">")
			return
		}
		w.writeIndent(deep)
		w.writeString("<failed to load cell: " + err.Error() + ">")
		return
	}
	base := s.cell
	sz := s.BitsLeft()

	if !w.writeIndent(deep) ||
		!w.writeString(strconv.FormatUint(uint64(sz), 10)) ||
		!w.writeByte('[') {
		return
	}
	if bin {
		for bit := uint(0); bit < sz; bit++ {
			value := (base.data[bit/8] >> (7 - bit%8)) & 1
			if !w.writeByte('0' + value) {
				return
			}
		}
	} else if !writeDumpHex(w, base.data, sz) {
		return
	}
	if !w.writeByte(']') {
		return
	}

	level := base.getLevelMask().GetLevel()
	if level > 0 {
		if !w.writeByte('{') || !w.writeString(strconv.Itoa(level)) || !w.writeByte('}') {
			return
		}
	}
	if base.IsSpecial() && !w.writeByte('*') {
		return
	}

	refCnt := base.refsCount()
	if refCnt == 0 || !w.writeString(" -> {") {
		return
	}

	refs := newCellRefView(base)
	for i := 0; i < refCnt; i++ {
		if !w.writeByte('\n') {
			return
		}
		ref, err := refs.boundaryRef(i)
		if err != nil {
			return
		}
		ref.writeDump(w, deep+1, bin)
		if w.done() {
			return
		}

		if i == refCnt-1 {
			if !w.writeByte('\n') {
				return
			}
		} else if !w.writeByte(',') {
			return
		}
	}
	w.writeIndent(deep)
	w.writeByte('}')
}

func writeDumpHex(w *dumpWriter, data []byte, bits uint) bool {
	const alphabet = "0123456789ABCDEF"

	bytesLen := (bits + 7) / 8
	rem := bits % 8
	for i := uint(0); i < bytesLen; i++ {
		value := data[i]
		if i == bytesLen-1 && rem != 0 {
			value &= byte(0xFF << (8 - rem))
		}
		if !w.writeByte(alphabet[value>>4]) {
			return false
		}
		if i == bytesLen-1 && rem > 0 && rem <= 4 {
			if !w.writeByte('_') {
				return false
			}
			continue
		}
		if !w.writeByte(alphabet[value&0x0F]) {
			return false
		}
	}
	return true
}

const _DataCellMaxLevel = 3

func equalHashWords(a, b *Hash) bool {
	return binary.LittleEndian.Uint64(a[:]) == binary.LittleEndian.Uint64(b[:]) &&
		binary.LittleEndian.Uint64(a[8:]) == binary.LittleEndian.Uint64(b[8:]) &&
		binary.LittleEndian.Uint64(a[16:]) == binary.LittleEndian.Uint64(b[16:]) &&
		binary.LittleEndian.Uint64(a[24:]) == binary.LittleEndian.Uint64(b[24:])
}

// topHashRef borrows the visible top hash of an immutable cell. The
// reference stays internal to the package and must never be written to.
func topHashRef(c *Cell) *Hash {
	if c.meta == nil && (c.flags&cellFlagLevelMaskMask == 0 || c.typ == cellTypeCachePruned) {
		return &c.hash0
	}
	return topHashSlow(c)
}

// A pruned branch keeps its own top hash and the lower significant
// hashes in the payload. A view can expose only a prefix of that mask.
func (c *Cell) prunedHash(mask LevelMask) *Hash {
	if mask == c.getLevelMask() {
		return &c.hash0
	}
	return (*Hash)(c.data[2+mask.getHashIndex()*hashSize:])
}

func topHashSlow(c *Cell) *Hash {
	if c.flags&(cellFlagLevelMaskMask|cellFlagSpecial) == 1<<cellFlagLevelMaskShift {
		if m := c.meta; m != nil && m.viewLevel == 0 && m.extraHashes != nil {
			return &m.extraHashes[0]
		}
	}
	// A virtual view already carries the visible prefix of the
	// mask. Look up that prefix in the original immutable storage.
	raw := c.rawCell()
	if !raw.IsSpecial() {
		if h := raw.ordinaryHash(c.getLevelMask()); h != nil {
			return h
		}
	} else if raw.typ == cellTypeCachePruned {
		return raw.prunedHash(c.getLevelMask())
	}
	return visibleHashRef(c)
}

func visibleHashRef(c *Cell) *Hash {
	raw := c.getHash(_DataCellMaxLevel)
	if len(raw) == hashSize {
		return (*Hash)(raw)
	}
	// Match HashKey's zero padding for a cell without a computed level.
	h := new(Hash)
	copy(h[:], raw)
	return h
}

// Hash returns an independent copy of the stored hash at the requested
// level. With no level, or a negative one, it returns the visible top.
func (c *Cell) Hash(level ...int) []byte {
	key := c.HashKey(level...)
	return key[:]
}

// The index of a stored level is the number of significant levels below it.
func (c *Cell) ordinaryHash(mask LevelMask) *Hash {
	if mask.Mask == 0 {
		return &c.hash0
	}
	if c.meta == nil || c.meta.extraHashes == nil {
		return nil
	}
	return &c.meta.extraHashes[mask.getHashIndex()-1]
}

// HashKey returns the same hash as Hash by value.
func (c *Cell) HashKey(level ...int) Hash {
	if len(level) > 0 {
		return c.HashKeyAt(level[0])
	}
	if c.meta == nil && (c.flags&cellFlagLevelMaskMask == 0 || c.typ == cellTypeCachePruned) {
		return c.hash0
	}
	raw := c.rawCell()
	if !raw.IsSpecial() {
		if h := raw.ordinaryHash(c.getLevelMask()); h != nil {
			return *h
		}
		return Hash{}
	}
	if raw.typ == cellTypeCachePruned {
		return *raw.prunedHash(c.getLevelMask())
	}
	return *visibleHashRef(c)
}

// HashKeyAt returns the stored hash for one explicit level.
func (c *Cell) HashKeyAt(level int) Hash {
	raw := c.rawCell()
	if (c.flags&cellFlagLevelMaskMask == 0 || level == 0) && !raw.IsSpecial() {
		return raw.hash0
	}
	mask := c.getLevelMask()
	if uint(level) < _DataCellMaxLevel {
		mask.Mask &= 1<<uint(level) - 1
	}
	if !raw.IsSpecial() {
		if h := raw.ordinaryHash(mask); h != nil {
			return *h
		}
		return Hash{}
	}
	if raw.typ == cellTypeCachePruned {
		return *raw.prunedHash(mask)
	}
	if level < 0 {
		level = _DataCellMaxLevel
	}
	if src := c.getHash(level); len(src) == hashSize {
		return Hash(src)
	}
	return Hash{}
}

func (c *Cell) Depth(level ...int) uint16 {
	if c.flags&(cellFlagLevelMaskMask|cellFlagSpecial) == 0 {
		return c.rawCell().depth0
	}
	if len(level) == 0 && !c.IsVirtualized() {
		mask := c.getLevelMask()
		if mask.Mask == 0 || c.typ == cellTypeCachePruned {
			return c.depth0
		}
		if c.meta != nil && (!c.IsSpecial() || c.typ != cellTypeCacheNone) {
			return c.meta.extraDepths[mask.getHashIndex()-1]
		}
	}
	raw := c.rawCell()
	mask := c.getLevelMask()
	if len(level) > 0 && uint(level[0]) < _DataCellMaxLevel {
		mask.Mask &= 1<<uint(level[0]) - 1
	}
	if raw.typ == cellTypeCachePruned || raw.typ == cellTypeCacheNone && raw.IsSpecial() && raw.GetType() == PrunedCellType {
		return raw.prunedDepth(mask)
	}
	if mask.Mask == 0 {
		return raw.depth0
	}
	if raw.meta == nil {
		return 0
	}
	return raw.meta.extraDepths[mask.getHashIndex()-1]
}

func (c *Cell) prunedDepth(mask LevelMask) uint16 {
	physical := c.getLevelMask().getHashIndex()
	if mask == c.getLevelMask() {
		return c.depth0
	}
	off := 2 + hashSize*physical + depthSize*mask.getHashIndex()
	return binary.BigEndian.Uint16(c.data[off : off+2])
}

func (c *Cell) Sign(key ed25519.PrivateKey) []byte {
	return ed25519.Sign(key, c.Hash())
}

func (c *Cell) Verify(key ed25519.PublicKey, signature []byte) bool {
	return ed25519.Verify(key, c.Hash(), signature)
}

func (c *Cell) GetType() Type {
	if t := c.typ; t != cellTypeCacheNone {
		return decodeCellTypeCache(t)
	}
	return c.computeType()
}

// resolveType computes the cell type and caches it. It must only be called
// while the cell is exclusively owned (during finalization), never on cells
// already shared for parallel reads.
func (c *Cell) resolveType() Type {
	t := c.computeType()
	c.typ = encodeCellTypeCache(t)
	return t
}

func (c *Cell) computeType() Type {
	if !c.IsSpecial() {
		return OrdinaryCellType
	}
	if c.BitsSize() < 8 {
		return UnknownCellType
	}

	switch Type(c.data[0]) {
	case PrunedCellType:
		if c.BitsSize() >= 288 {
			msk := LevelMask{c.data[1]}
			lvl := msk.GetLevel()
			if c.IsLazy() && lvl == 0 && c.RefsNum() == 0 && c.BitsSize() == 16+(256+16) {
				return PrunedCellType
			}
			if lvl > 0 && lvl <= 3 && c.BitsSize() >= 16+(256+16)*(uint(msk.Apply(lvl-1).getHashIndex()+1)) {
				return PrunedCellType
			}
		}
	case MerkleProofCellType:
		if c.RefsNum() == 1 && c.BitsSize() == 280 {
			return MerkleProofCellType
		}
	case MerkleUpdateCellType:
		if c.RefsNum() == 2 && c.BitsSize() == 552 {
			return MerkleUpdateCellType
		}
	case LibraryCellType:
		if c.BitsSize() == 8+256 {
			return LibraryCellType
		}
	}
	return UnknownCellType
}

func (c *Cell) UnmarshalJSON(bytes []byte) error {
	if len(bytes) < 2 || bytes[0] != '"' || bytes[len(bytes)-1] != '"' {
		return fmt.Errorf("invalid cell data")
	}
	bytes = bytes[1 : len(bytes)-1]

	if len(bytes) == 0 {
		return nil
	}

	data := make([]byte, base64.StdEncoding.DecodedLen(len(bytes)))

	n, err := base64.StdEncoding.Decode(data, bytes)
	if err != nil {
		return err
	}
	data = data[:n]

	cl, err := FromBOC(data)
	if err != nil {
		return err
	}
	*c = *cl
	return nil
}

func (c *Cell) MarshalJSON() ([]byte, error) {
	// Standard base64 contains no characters that need JSON escaping.
	boc := c.ToBOC()
	out := make([]byte, base64.StdEncoding.EncodedLen(len(boc))+2)
	out[0], out[len(out)-1] = '"', '"'
	base64.StdEncoding.Encode(out[1:], boc)
	return out, nil
}

func (c *Cell) String() string {
	return c.Dump()
}
