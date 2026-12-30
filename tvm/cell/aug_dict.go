package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"sync"
)

var ErrAugmentationSemanticsUnavailable = errors.New("augmented dict was loaded without augmentation semantics; provide an augmentation in LoadAugDict to enable mutation and extra validation")

// EmptyExtra may change availability between calls. Reuse its destination
// and the temporary read cursor, never a result of the implementation.
type augExtraScratch struct {
	empty Builder
	view  Slice
}

var augExtraPool = sync.Pool{New: func() any { return new(augExtraScratch) }}

func (s *augExtraScratch) release() {
	*s = augExtraScratch{}
	augExtraPool.Put(s)
}

type AugmentedExtraSkipper func(*Slice) error

// Augmentation computes HashmapAug extras directly into an empty destination
// builder. Inputs are synchronous borrowed views that support Slice parsing
// methods, ToCell and BaseCell; both return an owned, finalized cell.
// Implementations must not use RawCell identity, hashes, levels, or metadata —
// it exposes an unfinalized shell over reused mutation scratch — and must not
// retain the Slice pointers after returning. Bulk mutations with parallelism
// greater than one may call the implementation concurrently.
type Augmentation interface {
	SkipExtra(*Slice) error
	EmptyExtra(dst *Builder) error
	LeafExtra(value *Slice, dst *Builder) error
	CombineExtra(leftExtra, rightExtra *Slice, dst *Builder) error
}

type ReadOnlyAugmentation struct {
	SkipExtraFn AugmentedExtraSkipper
}

func (a ReadOnlyAugmentation) SkipExtra(loader *Slice) error {
	if a.SkipExtraFn == nil {
		return fmt.Errorf("augmented dict extra skipper is nil")
	}
	return a.SkipExtraFn(loader)
}

func (a ReadOnlyAugmentation) EmptyExtra(*Builder) error {
	return ErrAugmentationSemanticsUnavailable
}

func (a ReadOnlyAugmentation) LeafExtra(*Slice, *Builder) error {
	return ErrAugmentationSemanticsUnavailable
}

func (a ReadOnlyAugmentation) CombineExtra(*Slice, *Slice, *Builder) error {
	return ErrAugmentationSemanticsUnavailable
}

type AugmentedDictionary struct {
	keySz uint

	root      *Cell
	rootExtra *Cell
	wrapped   bool

	// bornEmpty marks a dictionary that started as NewAugDict rather than as a
	// view of an existing tree. Such a dictionary owns every node it ever
	// builds, so its bulk writes may carve nodes out of shared slabs: the tree
	// is retained or dropped as a whole, exactly the trade dictBuildArena
	// documents. A dictionary loaded from state stays off the slabs, because
	// nodes it builds replace nodes of a long-lived tree one path at a time and
	// a surviving node would pin its whole birth slab.
	bornEmpty bool

	aug Augmentation

	trace *Trace
}

// Only single-key mutations borrow this state. All returned views point
// to the old tree or newly finalized cells, never to the builder shell.
// A panic in an augmentation discards the state like a local variable.
var augmentedMutationPool = sync.Pool{New: func() any { return new(augmentedMutationState) }}

func (st *augmentedMutationState) release() {
	*st = augmentedMutationState{}
	augmentedMutationPool.Put(st)
}

type augmentedMutationState struct {
	extra                 Builder
	node                  Builder
	valueCell             Cell
	value                 Slice
	leftExtra, rightExtra Slice
	// skipScratch backs the sibling-extra reads of the walk. The skipper is an
	// opaque function value, so a slice whose address reaches it is forced to
	// the heap; keeping one per mutation instead of one per visited fork turns
	// a per-node allocation into a per-operation one.
	skipScratch Slice
	// pathResolver is set only by SetManyWithLoadedPaths. Other mutations keep
	// their existing loader behavior.
	pathResolver *augBulkPathResolver
	// parallelism is the maximum number of branch workers, including the current
	// goroutine, available to this subtree. Bulk mutations split the budget
	// between independent children instead of recursively acquiring a semaphore,
	// which keeps the bound exact and cannot deadlock.
	parallelism int
	// captureDiff enables the receipt-only metadata maintained by bulk writes.
	// Ordinary mutation APIs keep this false and allocate no replay nodes.
	captureDiff bool
	// arena, when armed, carves the nodes this mutation builds out of shared
	// slabs instead of one size-classed allocation each. Only bulk writes on a
	// bornEmpty dictionary arm it; the single-key paths and every delete keep
	// it nil. Each parallel branch works on a disjoint window of the slabs —
	// the branch on the spawning goroutine inherits this arena, which is idle
	// until the join, and the spawned branch gets carvedArena.
	arena *dictBuildArena
	// carvedArena backs arena for a spawned parallel branch: a window carved
	// out of the parent's slabs, held by value here so the split costs no
	// allocation of its own.
	carvedArena dictBuildArena
}

func NewAugDict(keySz uint, aug Augmentation) (*AugmentedDictionary, error) {
	if aug == nil {
		return nil, fmt.Errorf("augmentation is nil")
	}

	scratch := augExtraPool.Get().(*augExtraScratch)
	defer scratch.release()
	rootExtra := &scratch.empty
	if err := aug.EmptyExtra(rootExtra); err != nil {
		return nil, fmt.Errorf("failed to compute empty extra: %w", err)
	}

	return &AugmentedDictionary{
		keySz:     keySz,
		rootExtra: finishAugExtra(rootExtra),
		wrapped:   true,
		bornEmpty: true,
		aug:       aug,
	}, nil
}

func (c *Cell) AsAugDict(keySz uint, aug Augmentation) *AugmentedDictionary {
	return &AugmentedDictionary{
		keySz: keySz,
		root:  c,
		aug:   aug,
	}
}

// ErrNotInlineAugDictNode reports that the slice does not hold an inline
// HashmapAug root node. The most common cause is feeding the HashmapAugE form
// produced by (*AugmentedDictionary).ToCell back into a ToAugDict* loader:
// that form is `1 root:^HashmapAug extra:Y` (or `0 extra:Y` when empty), not a
// node, and must be read with Slice.LoadAugDict instead.
var ErrNotInlineAugDictNode = errors.New("slice is not an inline HashmapAug root node, use LoadAugDict for the HashmapAugE form returned by AugmentedDictionary.ToCell")

func (c *Slice) ToAugDict(keySz uint, skipExtra AugmentedExtraSkipper) (*AugmentedDictionary, error) {
	return c.ToAugDictWithValue(keySz, skipExtra, nil)
}

// ToAugDictWithAugmentation reads an inline HashmapAug whose root node starts
// at the slice position and occupies the rest of the slice. It is the inverse
// of (*AugmentedDictionary).RootCell, not of ToCell: the wrapped HashmapAugE
// cell that ToCell returns is read back with LoadAugDict.
func (c *Slice) ToAugDictWithAugmentation(keySz uint, aug Augmentation) (*AugmentedDictionary, error) {
	return c.ToAugDictWithValueAndAugmentation(keySz, aug, nil)
}

// ToAugDictWithValue is the safe inline HashmapAug loader when the augmented
// leaf value does not consume the whole remainder of the current slice.
// Pass nil skipValue only when the augmented dict occupies the rest of the slice.
func (c *Slice) ToAugDictWithValue(keySz uint, skipExtra AugmentedExtraSkipper, skipValue AugmentedExtraSkipper) (*AugmentedDictionary, error) {
	return c.ToAugDictWithValueAndAugmentation(keySz, ReadOnlyAugmentation{SkipExtraFn: skipExtra}, skipValue)
}

func (c *Slice) ToAugDictWithValueAndAugmentation(keySz uint, aug Augmentation, skipValue AugmentedExtraSkipper) (*AugmentedDictionary, error) {
	if aug == nil {
		return nil, fmt.Errorf("augmentation is nil")
	}

	if err := validateDictKeySize(keySz); err != nil {
		return nil, fmt.Errorf("failed to validate augmented dict: %w", err)
	}

	var (
		root *Cell
		err  error
	)

	if skipValue == nil {
		// The dict owns the rest of the slice, so the remainder is the root node
		// verbatim and nothing has to be measured. Parse it anyway on a throwaway
		// copy: a slice that is not a node at all still captures cleanly here and
		// would only blow up later, inside an unrelated trie walk. A pruned root
		// carries no node to check, exactly as in validateAugmentedDictNode.
		if raw := c.RawCell(); raw == nil || !raw.IsSpecial() {
			probe := c.WithoutTrace()
			isLeaf, perr := parseAugDictRootNode(keySz, probe, aug, nil, nil)
			if perr != nil {
				return nil, perr
			}
			if !isLeaf && (probe.BitsLeft() != 0 || probe.RefsNum() != 0) {
				return nil, fmt.Errorf("%w: %d bits and %d refs left after the root fork node",
					ErrNotInlineAugDictNode, probe.BitsLeft(), probe.RefsNum())
			}
		}

		root, err = c.ToCell()
		if err != nil {
			return nil, err
		}
	} else {
		root, err = captureConsumedPrefix(c, func(loader *Slice) error {
			_, err := parseAugDictRootNode(keySz, loader, aug, skipValue, nil)
			return err
		})
		if err != nil {
			return nil, err
		}
	}

	return &AugmentedDictionary{
		keySz: keySz,
		root:  root,
		aug:   aug,
	}, nil
}

// LoadAugDictInlineRootExtraInto reads an inline HashmapAug and returns a view
// bounded to its root extra. skipValue consumes the leaf value, or may be nil
// when the dictionary occupies the rest of the slice. The skippers must
// consume exactly their encoded field and may be called more than once.
// On success c advances past the dictionary; on error both cursors are
// unchanged. dst must not alias c.
func (c *Slice) LoadAugDictInlineRootExtraInto(keySz uint, aug Augmentation, skipValue AugmentedExtraSkipper, dst *Slice) error {
	// The materialized loader parses extras twice. On traced paths this is
	// observable through child/load hooks. Lazy or proof refs may also yield
	// a different error on their second load. Keep its exact access sequence.
	if skipValue == nil || c.trace != nil || c.cell.IsVirtualized() || c.cell.IsSpecial() {
		return c.loadInlineAugMaterialized(keySz, aug, skipValue, dst)
	}
	// Check depth while looking for references that require the materialized path.
	// Only consumed refs matter, so a suspect depth warrants a second look.
	checkDepth := false
	for _, ref := range c.cell.refs[c.refStart:c.refEnd] {
		if ref.meta != nil || ref.flags&(cellFlagLazy|cellFlagSpecial) != 0 {
			return c.loadInlineAugMaterialized(keySz, aug, skipValue, dst)
		}
		if ref.depth0 >= maxDepth || ref.flags&cellFlagLevelMaskMask != 0 {
			checkDepth = true
		}
	}

	var extra Slice
	if aug == nil {
		return fmt.Errorf("augmentation is nil")
	}
	if err := validateDictKeySize(keySz); err != nil {
		return fmt.Errorf("failed to validate augmented dict: %w", err)
	}
	// Keep the caller's cursor unchanged until both skippers and the
	// optional second read have succeeded.
	cursor := *c
	if _, err := parseAugDictRootNode(keySz, &cursor, aug, skipValue, &extra); err != nil {
		return err
	}
	// A borrowed builder value can contain a ref stored with unchecked
	// depth. Materializing the inline root would reject it here.
	if checkDepth {
		if err := validateCellRefDepthLimit(c.cell.refs[c.refStart:cursor.refStart]); err != nil {
			return err
		}
	}
	if extra.RefsNum() != 0 {
		if err := recheckInlineAugExtra(aug, &cursor, &extra); err != nil {
			return err
		}
	}
	*c = cursor
	*dst = extra
	return nil
}

func (c *Slice) loadInlineAugMaterialized(keySz uint, aug Augmentation, skipValue AugmentedExtraSkipper, dst *Slice) error {
	var extra Slice
	cursor := *c
	dict, err := cursor.ToAugDictWithValueAndAugmentation(keySz, aug, skipValue)
	if err != nil {
		return err
	}
	if err = dict.LoadRootExtraInto(&extra); err != nil {
		return err
	}
	if skipValue == nil {
		cursor.bitStart, cursor.refStart = cursor.bitEnd, cursor.refEnd
	}
	*c = cursor

	*dst = extra
	return nil
}

// A skipper can follow a plain reference to a traced or lazy descendant.
// Replay its second read within the captured node.
func recheckInlineAugExtra(aug Augmentation, c, extra *Slice) error {
	second := *extra
	second.bitEnd, second.refEnd = c.bitStart, c.refStart
	if err := aug.SkipExtra(&second); err != nil {
		return err
	}
	extra.bitEnd, extra.refEnd = second.bitStart, second.refStart
	return nil
}

// The hml_long tag and length of a full 64-bit key take nine bits.
// They always fit in two bytes even for an unaligned inline root.
func inlineLabelHeader64(s *Slice) uint16 {
	d := s.cell.data[s.bitStart/8:]
	h := binary.BigEndian.Uint16(d)
	return (h << (s.bitStart & 7)) >> 7
}

// parseAugDictRootNode consumes one HashmapAug node from loader and reports
// whether it was a leaf. skipValue may be nil when the leaf value occupies the
// rest of the slice; the node is then left unconsumed past its extra.
func parseAugDictRootNode(keySz uint, loader *Slice, aug Augmentation, skipValue AugmentedExtraSkipper, extra *Slice) (bool, error) {
	var labelLen uint
	var err error
	if keySz == 64 && loader.BitsLeft() >= 9 {
		head := inlineLabelHeader64(loader)
		n := uint(head & 127)
		if head>>7 == 2 && n <= 64 && loader.BitsLeft() >= 9+n {
			loader.bitStart += uint16(9 + n)
			labelLen = n
		} else {
			labelLen, err = skipDictLabel(keySz, loader)
		}
	} else {
		labelLen, err = skipDictLabel(keySz, loader)
	}
	if err != nil {
		return false, fmt.Errorf("%w: failed to parse root label: %w", ErrNotInlineAugDictNode, err)
	}

	leaf := labelLen == keySz
	if !leaf && loader.trace == nil && loader.cell.meta == nil && loader.RefsNum() >= 2 {
		loader.refStart += 2
	} else if !leaf {
		if _, err = loader.LoadRefCell(); err != nil {
			return false, fmt.Errorf("%w: failed to load root fork left ref: %w", ErrNotInlineAugDictNode, err)
		}
		if _, err = loader.LoadRefCell(); err != nil {
			return false, fmt.Errorf("%w: failed to load root fork right ref: %w", ErrNotInlineAugDictNode, err)
		}
	}

	start := *loader
	if err = aug.SkipExtra(loader); err != nil {
		if leaf {
			return true, fmt.Errorf("%w: failed to skip root leaf extra: %w", ErrNotInlineAugDictNode, err)
		}
		return false, fmt.Errorf("%w: failed to skip root fork extra: %w", ErrNotInlineAugDictNode, err)
	}
	if extra != nil {
		*extra = start
		extra.bitEnd, extra.refEnd = loader.bitStart, loader.refStart
	}
	if leaf && skipValue != nil {
		if err = skipValue(loader); err != nil {
			return true, fmt.Errorf("%w: failed to skip root leaf value: %w", ErrNotInlineAugDictNode, err)
		}
	}
	return leaf, nil
}

func (c *Slice) LoadAugDict(keySz uint, aug Augmentation, asProof bool) (*AugmentedDictionary, error) {
	if asProof {
		return c.loadAugDictAsProof(keySz, aug)
	}

	return c.loadAugDictWithAugmentation(keySz, aug)
}

// AugDictInlineIterator iterates a non-empty HashmapAug whose root node is
// serialized inline starting at the slice's current position (as in an
// AccountBlock's transactions field). The slice is advanced past the
// dictionary. skipValue must consume a leaf value that does not occupy the
// rest of the node; pass nil when it does. Unlike ToAugDictWithValue no
// synthetic root cell is built, so no hashing happens. Reset is unsupported
// on the returned iterator: the inline root has no standalone cell to rewind to.
func (c *Slice) AugDictInlineIterator(keySz uint, aug Augmentation, skipValue AugmentedExtraSkipper, rev bool, sgnd bool) (*AugDictIterator, error) {
	var node fixedDictNode
	if err := parseAugDictIteratorRoot(&node, c, keySz, aug, skipValue); err != nil {
		return nil, err
	}
	if node.isLeaf(keySz) {
		return newInlineAugItem(&node.label, &node.loader, aug)
	}
	return newAugDictIteratorInline(&node, keySz, aug, rev, sgnd), nil
}

// AugDictInlineIteratorAt is AugDictInlineIterator positioned at the nearest
// key to `key` in iteration order; see (*AugmentedDictionary).IteratorExtraAt
// for the positioning semantics.
func (c *Slice) AugDictInlineIteratorAt(keySz uint, aug Augmentation, skipValue AugmentedExtraSkipper, key *Cell, rev bool, sgnd bool, allowEq bool) (*AugDictIterator, error) {
	if key == nil || key.BitsSize() != keySz {
		return nil, fmt.Errorf("incorrect key size")
	}

	var node fixedDictNode
	if err := parseAugDictIteratorRoot(&node, c, keySz, aug, skipValue); err != nil {
		return nil, err
	}
	var target Slice
	if err := key.BeginParseInto(&target); err != nil {
		return nil, fmt.Errorf("failed to load key: %w", err)
	}
	if node.isLeaf(keySz) && target.BitsLeft() == keySz {
		// A single leaf needs no path or siblings. In signed order only
		// a difference at the sign bit can reverse the comparison.
		cmp := node.label.LexCompare(&target)
		if sgnd && (node.label.PreloadUInt16Padded()^target.PreloadUInt16Padded())&0x8000 != 0 {
			cmp = -cmp
		}
		before := cmp < 0
		if rev {
			before = cmp > 0
		}
		if before || cmp == 0 && !allowEq {
			return new(inlineAugIterator).init(aug), nil
		}
		if cmp == 0 && canCopyDictKey(key, &target) {
			it := new(inlineAugIterator).init(aug)
			it.inlinePending = true
			target.cell = copyDictKey(key)
			it.view.Key = target
			it.view.Value = node.loader
			it.view.Extra = node.loader
			return it, nil
		}
		return newInlineAugItem(&node.label, &node.loader, aug)
	}
	it := newAugDictIteratorInline(&node, keySz, aug, rev, sgnd)
	if err := it.raw.seekFromTop(&target, allowEq); err != nil {
		return nil, err
	}
	return it, nil
}

// parseAugDictIteratorRoot parses the inline root node at the slice position,
// bounds its view to exactly the dictionary content (so a leaf value excludes
// unrelated payload following the dict in the same cell) and advances the caller.
func parseAugDictIteratorRoot(node *fixedDictNode, loader *Slice, keySz uint, aug Augmentation, skipValue AugmentedExtraSkipper) error {
	if aug == nil {
		return fmt.Errorf("augmentation is nil")
	}
	if err := validateDictKeySize(keySz); err != nil {
		return fmt.Errorf("failed to validate augmented dict: %w", err)
	}

	labelLen, err := loadInlineLabel(&node.label, keySz, loader)
	if err != nil {
		return err
	}

	body := *loader // positioned right after the label, like a cell-rooted node
	if labelLen != keySz {
		if loader.RefsNum() < 2 {
			return ErrNoMoreRefs
		}
		loader.refStart += 2
	}
	if err = aug.SkipExtra(loader); err != nil {
		return err
	}
	if labelLen == keySz {
		if skipValue != nil {
			if err = skipValue(loader); err != nil {
				return err
			}
		} else {
			loader.bitStart = loader.bitEnd
			loader.refStart = loader.refEnd
		}
	}
	body.bitEnd = loader.bitStart
	body.refEnd = loader.refStart

	node.loader = body
	node.cell = body.cell
	node.labelLen = labelLen
	if err = node.rejectSpecial("augmented dict"); err != nil {
		return err
	}

	return nil
}

func loadInlineLabel(dst *Slice, keySz uint, loader *Slice) (uint, error) {
	left := loader.BitsLeft()
	start := uint(loader.bitStart)
	if keySz == 64 && left >= 9 {
		head := inlineLabelHeader64(loader)
		n := uint(head & 127)
		if head>>7 == 2 && n <= 64 && left >= 9+n {
			loader.bitStart += uint16(9 + n)
			*dst = Slice{cell: loader.cell, bitStart: uint16(start) + 9, bitEnd: loader.bitStart}
			return n, nil
		}
	}
	if left >= 2 {
		d := loader.cell.data[start/8:]
		if n, end, ok := dictLabelAt(d, start&7, left, keySz); ok {
			head := loader.PreloadUInt16Padded()
			if head >= 0xc000 {
				src := dictSameZerosCell
				if head&0x2000 != 0 {
					src = dictSameOnesCell
				}
				*dst = Slice{cell: src, bitEnd: uint16(n)}
			} else {
				at := loader.bitStart + uint16(end)
				*dst = Slice{cell: loader.cell, bitStart: at - uint16(n), bitEnd: at}
			}
			loader.bitStart += uint16(end)
			return n, nil
		}
	}
	return loadLabelView(dst, keySz, loader)
}

// Keep the policy next to the inline iterator, outside the value
// callers can copy and compare. A ReadOnlyAugmentation contains a
// function, so comparing two copies of that interface can panic.
type inlineAugIterator struct {
	it  AugDictIterator
	aug Augmentation
}

func (p *inlineAugIterator) init(aug Augmentation) *AugDictIterator {
	p.aug = aug
	p.it.aug = &p.aug
	return &p.it
}

func newAugDictIteratorInline(node *fixedDictNode, keySz uint, aug Augmentation, rev, invertFirst bool) *AugDictIterator {
	// An inline dictionary rarely needs as many pending forks as a
	// standalone one. Keep four with the cursor and grow on demand.
	bundle := new(struct {
		holder inlineAugIterator
		raw    DictIterator
		frames [4]dictIteratorFrame
	})

	bundle.raw.keySz = keySz
	bundle.raw.rev = rev
	bundle.raw.invertFirst = invertFirst
	bundle.raw.lenientForkShape = true
	bundle.raw.stack = bundle.frames[:0]
	if node.labelLen != 0 {
		writeIteratorLabel(&bundle.raw.key, 0, node.label.cell.data, uint(node.label.bitStart), node.labelLen)
		bundle.raw.pos = node.labelLen
	}
	bundle.raw.view.Value = node.loader
	it := bundle.holder.init(aug)
	it.raw = &bundle.raw
	return it
}

// A one-leaf iterator has no descent stack. Give the borrowed key
// its own backing cell so BaseCell cannot expose the container.
func newInlineAugItem(label, body *Slice, aug Augmentation) (*AugDictIterator, error) {
	var it *AugDictIterator
	var k *Cell
	width := label.BitsLeft()
	size := (width + 7) / 8
	if width <= 64 {
		item := new(struct {
			holder inlineAugIterator
			key    cellWithBuf8
		})
		it = item.holder.init(aug)
		k = &item.key.c
		k.data = item.key.buf[:size:size]
		binary.BigEndian.PutUint64(item.key.buf[:], label.PreloadUInt64Padded())
	} else {
		if width <= 320 {
			item := new(struct {
				holder inlineAugIterator
				key    cellWithBuf40
			})
			it = item.holder.init(aug)
			k = &item.key.c
			k.data = item.key.buf[:size:size]
		} else {
			item := new(struct {
				holder inlineAugIterator
				key    cellWithBuf128
			})
			it = item.holder.init(aug)
			k = &item.key.c
			k.data = item.key.buf[:size:size]
		}
		if err := label.PreloadSliceInto(k.data, width); err != nil {
			return nil, err
		}
	}
	k.bitsSz = uint16(width)
	it.inlinePending = true
	it.view.Key = Slice{cell: k, bitEnd: k.bitsSz, forceCopyOnToCell: true}
	it.view.Value = *body
	it.view.Extra = *body
	return it, nil
}

func (c *Slice) loadAugDictWithAugmentation(keySz uint, aug Augmentation) (*AugmentedDictionary, error) {
	scratch := augExtraPool.Get().(*augExtraScratch)
	defer scratch.release()
	hasSemantics, err := scratch.supportsSemantics(aug)
	if err != nil {
		return nil, err
	}

	hasRoot, err := c.LoadBoolBit()
	if err != nil {
		return nil, fmt.Errorf("failed to load augmented dict root flag: %w", err)
	}

	if !hasRoot {
		rootExtra, err := capturePrefixScratch(c, aug.SkipExtra, &scratch.view)
		if err != nil {
			return nil, fmt.Errorf("failed to load augmented dict empty extra: %w", err)
		}

		if hasSemantics {
			scratch.empty = Builder{}
			expected := &scratch.empty
			if err = aug.EmptyExtra(expected); err != nil {
				return nil, fmt.Errorf("failed to compute augmented dict empty extra: %w", err)
			}
			if !expected.EqualsCell(rootExtra) {
				return nil, fmt.Errorf("augmented dict empty extra mismatch")
			}
		}

		return &AugmentedDictionary{
			keySz:     keySz,
			rootExtra: rootExtra,
			wrapped:   true,
			aug:       aug,
		}, nil
	}

	root, err := c.LoadRefCell()
	if err != nil {
		return nil, fmt.Errorf("failed to load augmented dict root ref: %w", err)
	}

	rootExtra, err := capturePrefixScratch(c, aug.SkipExtra, &scratch.view)
	if err != nil {
		return nil, fmt.Errorf("failed to load augmented dict root extra: %w", err)
	}

	if err = validateDictKeySize(keySz); err != nil {
		return nil, fmt.Errorf("failed to validate augmented dict root: %w", err)
	}

	matches, err := matchesAugmentedRootExtra(root.WithTrace(nil), keySz, aug.SkipExtra, rootExtra, &scratch.view)
	if err != nil {
		return nil, fmt.Errorf("failed to extract augmented dict node extra: %w", err)
	}
	if !matches {
		return nil, fmt.Errorf("augmented dict root extra mismatch")
	}

	return (&AugmentedDictionary{
		keySz:     keySz,
		root:      root,
		rootExtra: rootExtra,
		wrapped:   true,
		aug:       aug,
	}).SetTrace(root.Trace()), nil
}

// loadAugmentedPayload skips the label and fork children without loading
// either child. A false result leaves tracing, resolution and all errors
// to the regular node parser.
func (v *Slice) loadAugmentedPayload(c *Cell, width uint) bool {
	n, end, ok := plainDictEdge(c, width, true)
	if !ok {
		return false
	}
	var first uint8
	if n < width {
		first = 2
	}
	v.cell = c
	v.trace = nil
	v.bitStart = uint16(end)
	v.bitEnd = c.bitsSz
	v.refStart = first
	v.refEnd = uint8(c.refsCount())
	v.forceCopyOnToCell = false
	return true
}

// Comparing a reference-free node extra only needs its bits. Keep the
// wrapper extra as the owned cell and avoid hashing a second temporary
// cell. Reference-bearing extras still use the full depth-checked loader.
func matchesAugmentedRootExtra(root *Cell, width uint, skip AugmentedExtraSkipper, stored *Cell, after *Slice) (bool, error) {
	if after.loadAugmentedPayload(root, width) && after.RefsNum() == 0 {
		view := *after
		if err := skip(after); err != nil {
			return false, err
		}
		size := view.BitsLeft() - after.BitsLeft()
		if size > view.BitsLeft() {
			return false, ErrNotEnoughData(int(view.BitsLeft()), int(size))
		}
		view.bitEnd = view.bitStart + uint16(size)
		wrapper := Slice{cell: stored, bitEnd: stored.bitsSz, refEnd: uint8(stored.refsCount())}
		return equalSliceContents(&view, &wrapper), nil
	}
	extra, err := extractAugmentedNodeExtra(root, width, skip)
	return err == nil && equalCellContents(stored, extra), err
}

func (c *Slice) loadAugDictAsProof(keySz uint, aug Augmentation) (*AugmentedDictionary, error) {
	scratch := augExtraPool.Get().(*augExtraScratch)
	defer scratch.release()
	hasRoot, err := c.LoadBoolBit()
	if err != nil {
		return nil, fmt.Errorf("failed to load augmented dict root flag: %w", err)
	}

	if !hasRoot {
		rootExtra, err := capturePrefixScratch(c, aug.SkipExtra, &scratch.view)
		if err != nil {
			return nil, fmt.Errorf("failed to load augmented dict empty extra: %w", err)
		}

		return &AugmentedDictionary{
			keySz:     keySz,
			rootExtra: rootExtra,
			wrapped:   true,
			aug:       aug,
		}, nil
	}

	root, err := c.LoadRefCell()
	if err != nil {
		return nil, fmt.Errorf("failed to load augmented dict root ref: %w", err)
	}

	rootExtra, err := capturePrefixScratch(c, aug.SkipExtra, &scratch.view)
	if err != nil {
		return nil, fmt.Errorf("failed to load augmented dict root extra: %w", err)
	}

	if root.GetType() != PrunedCellType {
		if err = validateDictKeySize(keySz); err != nil {
			return nil, fmt.Errorf("failed to validate augmented dict root: %w", err)
		}
	}

	return (&AugmentedDictionary{
		keySz:     keySz,
		root:      root,
		rootExtra: rootExtra,
		wrapped:   true,
		aug:       aug,
	}).SetTrace(root.Trace()), nil
}

func (d *AugmentedDictionary) GetKeySize() uint {
	if d == nil {
		return 0
	}
	return d.keySz
}

func (d *AugmentedDictionary) Copy() *AugmentedDictionary {
	if d == nil {
		return nil
	}

	return &AugmentedDictionary{
		keySz:     d.keySz,
		root:      d.root,
		rootExtra: d.rootExtra,
		wrapped:   d.wrapped,
		bornEmpty: d.bornEmpty,
		aug:       d.aug,
		trace:     d.trace,
	}
}

// CopyWithTrace returns a copy whose walks notify ONLY trace. SetTrace combines
// the given trace with whatever the root already carries, which is right for a
// reader that adds an observer; this is for a reader that must be recorded into
// its own listener and into nothing else — a collation executing several
// account lanes at once gives each lane such a view, buffers what the lane read,
// and replays it into the shared recorder in the order the lanes retire, so the
// shared record ends up exactly as a sequential walk would have left it.
//
// Only the root is rewrapped. Cells loaded beneath it inherit the root's trace
// through ChildTrace, and a copy of the root carries its own reference array, so
// what one view materializes is not seen through another.
func (d *AugmentedDictionary) CopyWithTrace(trace *Trace) *AugmentedDictionary {
	if d == nil {
		return nil
	}
	cp := d.Copy()
	cp.trace = trace
	cp.root = cp.root.WithTrace(trace)
	return cp
}

func (d *AugmentedDictionary) SetTrace(trace *Trace) *AugmentedDictionary {
	if d == nil {
		return nil
	}
	d.trace = trace
	d.root = d.root.withTraceCombined(trace)
	return d
}

func (d *AugmentedDictionary) IsEmpty() bool {
	return d == nil || d.root == nil
}

// RootCell returns the trie root without the HashmapAugE wrapper.
func (d *AugmentedDictionary) RootCell() *Cell {
	if d == nil {
		return nil
	}
	return d.root
}

func (d *AugmentedDictionary) GetRootExtra() *Cell {
	s, err := d.LoadRootExtra()
	if err != nil || s == nil {
		return nil
	}
	c, err := s.ToCell()
	if err != nil {
		return nil
	}
	return c
}

func (d *AugmentedDictionary) LoadRootExtra() (*Slice, error) {
	if d == nil {
		return nil, nil
	}

	extra := new(Slice)
	if err := d.LoadRootExtraInto(extra); err != nil {
		return nil, err
	}
	return extra, nil
}

// LoadRootExtraInto parses the root augmentation into dst without allocating
// a Slice. Unlike LoadRootExtra, the receiver must name a dictionary.
func (d *AugmentedDictionary) LoadRootExtraInto(dst *Slice) error {
	if d == nil {
		return fmt.Errorf("augmented dictionary is nil")
	}

	if d.rootExtra != nil {
		return d.rootExtra.BeginParseInto(dst)
	}

	if d.root == nil {
		if d.aug == nil {
			return fmt.Errorf("augmentation is nil")
		}
		var extra Builder
		if err := d.aug.EmptyExtra(&extra); err != nil {
			return err
		}
		return extra.EndCell().BeginParseInto(dst)
	}

	if d.aug == nil {
		return fmt.Errorf("augmentation is nil")
	}

	extra, err := extractAugmentedNodeExtra(d.root, d.keySz, d.aug.SkipExtra)
	if err != nil {
		return err
	}
	return extra.BeginParseInto(dst)
}

func (d *AugmentedDictionary) SetIntKey(key *big.Int, value *Cell) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}
	if value == nil {
		return fmt.Errorf("value is nil")
	}
	if err := d.ensureWritable(); err != nil {
		return err
	}
	var builder Builder
	initIntKeyBuilder(key, d.keySz, &builder)
	cell := Cell{data: builder.data[:builder.usedBytes()], bitsSz: uint16(builder.bitsSz)}
	keySlice := Slice{cell: &cell, bitEnd: cell.bitsSz}
	_, err := d.setCellWithModeSlice(&keySlice, value, DictSetModeSet)
	return err
}

func (d *AugmentedDictionary) DeleteIntKey(key *big.Int) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}
	if err := d.ensureWritable(); err != nil {
		return err
	}
	var builder Builder
	initIntKeyBuilder(key, d.keySz, &builder)
	cell := Cell{data: builder.data[:builder.usedBytes()], bitsSz: uint16(builder.bitsSz)}
	keySlice := Slice{cell: &cell, bitEnd: cell.bitsSz}
	_, _, err := d.lookupDeleteWithExtraSlice(&keySlice)
	return err
}

func (d *AugmentedDictionary) LoadValueByIntKey(key *big.Int) (*Slice, error) {
	value := new(Slice)
	if err := d.LoadValueByIntKeyInto(key, value); err != nil {
		return nil, err
	}
	return value, nil
}

func (d *AugmentedDictionary) LoadValueWithExtraByIntKey(key *big.Int) (*Slice, error) {
	valueExtra := new(Slice)
	if err := d.LoadValueWithExtraByIntKeyInto(key, valueExtra); err != nil {
		return nil, err
	}
	return valueExtra, nil
}

// LoadValueWithExtraByIntKeyInto is LoadValueWithExtraByIntKey with
// caller-owned result storage.
func (d *AugmentedDictionary) LoadValueWithExtraByIntKeyInto(key *big.Int, valueExtra *Slice) error {
	var builder Builder
	initIntKeyBuilder(key, d.keySz, &builder)
	cell := Cell{data: builder.data[:builder.usedBytes()], bitsSz: uint16(builder.bitsSz)}
	keySlice := Slice{cell: &cell, bitEnd: cell.bitsSz}
	plain := Dictionary{keySz: d.keySz, root: d.root, trace: d.trace}
	return plain.findKeySliceInto(&keySlice, valueExtra, dictWalk{lenient: true})
}

// LoadValueByIntKeyInto is LoadValueByIntKey with caller-owned result storage.
func (d *AugmentedDictionary) LoadValueByIntKeyInto(key *big.Int, value *Slice) error {
	var valueExtra Slice
	if err := d.LoadValueWithExtraByIntKeyInto(key, &valueExtra); err != nil {
		return err
	}
	return d.decomposeValueExtraInto(&valueExtra, value, nil)
}

func (d *AugmentedDictionary) LoadValueWithExtra(key *Cell) (*Slice, error) {
	valueExtra := new(Slice)
	if err := d.LoadValueWithExtraInto(key, valueExtra); err != nil {
		return nil, err
	}
	return valueExtra, nil
}

// LoadValueWithExtraInto is LoadValueWithExtra with caller-owned result storage.
func (d *AugmentedDictionary) LoadValueWithExtraInto(key *Cell, valueExtra *Slice) error {
	if key == nil || key.BitsSize() != d.keySz {
		return fmt.Errorf("incorrect key size")
	}
	plain := Dictionary{
		keySz: d.keySz,
		root:  d.root,
		trace: d.trace,
	}

	var keySlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return fmt.Errorf("failed to load lookup key: %w", err)
	}
	return plain.findKeySliceInto(&keySlice, valueExtra, dictWalk{lenient: true})
}

func (d *AugmentedDictionary) LoadValue(key *Cell) (*Slice, error) {
	value := new(Slice)
	if err := d.LoadValueInto(key, value); err != nil {
		return nil, err
	}
	return value, nil
}

// LoadValueInto is LoadValue with caller-owned result storage.
func (d *AugmentedDictionary) LoadValueInto(key *Cell, value *Slice) error {
	var valueExtra Slice
	if err := d.LoadValueWithExtraInto(key, &valueExtra); err != nil {
		return err
	}
	return d.decomposeValueExtraInto(&valueExtra, value, nil)
}

func (d *AugmentedDictionary) LoadValueExtra(key *Cell) (*Slice, *Slice, error) {
	value := new(Slice)
	extra := new(Slice)
	if err := d.LoadValueExtraInto(key, value, extra); err != nil {
		return nil, nil, err
	}
	return value, extra, nil
}

// LoadValueExtraInto is LoadValueExtra with caller-owned result storage. The
// value and extra destinations must be distinct.
func (d *AugmentedDictionary) LoadValueExtraInto(key *Cell, value, extra *Slice) error {
	var valueExtra Slice
	if err := d.LoadValueWithExtraInto(key, &valueExtra); err != nil {
		return err
	}
	return d.decomposeValueExtraInto(&valueExtra, value, extra)
}

func (d *AugmentedDictionary) LoadValueExtraByIntKey(key *big.Int) (*Slice, *Slice, error) {
	value := new(Slice)
	extra := new(Slice)
	if err := d.LoadValueExtraByIntKeyInto(key, value, extra); err != nil {
		return nil, nil, err
	}
	return value, extra, nil
}

// LoadValueExtraByIntKeyInto is LoadValueExtraByIntKey with caller-owned
// result storage. The value and extra destinations must be distinct.
func (d *AugmentedDictionary) LoadValueExtraByIntKeyInto(key *big.Int, value, extra *Slice) error {
	var valueExtra Slice
	if err := d.LoadValueWithExtraByIntKeyInto(key, &valueExtra); err != nil {
		return err
	}
	return d.decomposeValueExtraInto(&valueExtra, value, extra)
}

// LoadValueByBytesKeyInto loads a value using the first key-size bits of a
// big-endian byte slice without materializing a key cell.
func (d *AugmentedDictionary) LoadValueByBytesKeyInto(key []byte, value *Slice) error {
	var valueExtra Slice
	if err := d.loadValueWithExtraByBytesKeyInto(key, &valueExtra); err != nil {
		return err
	}
	return d.decomposeValueExtraInto(&valueExtra, value, nil)
}

// LoadValueExtraByBytesKeyInto loads both the value and leaf augmentation using
// the first key-size bits of a big-endian byte slice. The destinations must be
// distinct.
func (d *AugmentedDictionary) LoadValueExtraByBytesKeyInto(key []byte, value, extra *Slice) error {
	var valueExtra Slice
	if err := d.loadValueWithExtraByBytesKeyInto(key, &valueExtra); err != nil {
		return err
	}
	return d.decomposeValueExtraInto(&valueExtra, value, extra)
}

func (d *AugmentedDictionary) loadValueWithExtraByBytesKeyInto(key []byte, valueExtra *Slice) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}
	if d.keySz > maxDictKeyBits {
		return fmt.Errorf("dict key size exceeds %d bits", maxDictKeyBits)
	}
	if uint(len(key))*8 < d.keySz {
		return fmt.Errorf("incorrect key size")
	}

	keyCell := Cell{data: key, bitsSz: uint16(d.keySz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.loadValueWithExtraByKeySliceInto(&keySlice, valueExtra)
}

// LoadValueBySliceKeyInto loads a value from the first key-size remaining bits
// of key without consuming it or materializing a key cell.
func (d *AugmentedDictionary) LoadValueBySliceKeyInto(key, value *Slice) error {
	var valueExtra Slice
	if err := d.loadValueWithExtraBySliceKeyInto(key, &valueExtra); err != nil {
		return err
	}
	return d.decomposeValueExtraInto(&valueExtra, value, nil)
}

// LoadValueExtraBySliceKeyInto is LoadValueBySliceKeyInto with the leaf
// augmentation returned separately. The destinations must be distinct.
func (d *AugmentedDictionary) LoadValueExtraBySliceKeyInto(key, value, extra *Slice) error {
	var valueExtra Slice
	if err := d.loadValueWithExtraBySliceKeyInto(key, &valueExtra); err != nil {
		return err
	}
	return d.decomposeValueExtraInto(&valueExtra, value, extra)
}

func (d *AugmentedDictionary) loadValueWithExtraBySliceKeyInto(key, valueExtra *Slice) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}
	keySlice, err := fixedDictKeySlice(key, d.keySz)
	if err != nil {
		return err
	}
	return d.loadValueWithExtraByKeySliceInto(&keySlice, valueExtra)
}

// LoadValueByUintKeyInto loads a zero-extended unsigned key without a big.Int
// or key-cell allocation.
func (d *AugmentedDictionary) LoadValueByUintKeyInto(key uint64, value *Slice) error {
	var valueExtra Slice
	if err := d.loadValueWithExtraByUintKeyInto(key, &valueExtra); err != nil {
		return err
	}
	return d.decomposeValueExtraInto(&valueExtra, value, nil)
}

// LoadValueExtraByUintKeyInto is LoadValueByUintKeyInto with the leaf
// augmentation returned separately. The destinations must be distinct.
func (d *AugmentedDictionary) LoadValueExtraByUintKeyInto(key uint64, value, extra *Slice) error {
	var valueExtra Slice
	if err := d.loadValueWithExtraByUintKeyInto(key, &valueExtra); err != nil {
		return err
	}
	return d.decomposeValueExtraInto(&valueExtra, value, extra)
}

func (d *AugmentedDictionary) loadValueWithExtraByUintKeyInto(key uint64, valueExtra *Slice) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}
	if key>>d.keySz != 0 {
		return ErrTooBigValue
	}
	if d.keySz > maxDictKeyBits {
		return ErrTooBigSize
	}
	return findKeyWordInto(d.root, d.trace, key, d.keySz, valueExtra, dictWalk{lenient: true})
}

func (d *AugmentedDictionary) loadValueWithExtraByKeySliceInto(key, valueExtra *Slice) error {
	plain := Dictionary{keySz: d.keySz, root: d.root, trace: d.trace}
	return plain.findKeySliceInto(key, valueExtra, dictWalk{lenient: true})
}

func (d *AugmentedDictionary) GetWithExtra(key *Cell) *Cell {
	slc, err := d.LoadValueWithExtra(key)
	if err != nil {
		return nil
	}

	c, err := slc.ToCell()
	if err != nil {
		return nil
	}
	return c
}

func (d *AugmentedDictionary) Get(key *Cell) *Cell {
	slc, err := d.LoadValue(key)
	if err != nil {
		return nil
	}

	c, err := slc.ToCell()
	if err != nil {
		return nil
	}
	return c
}

func (d *AugmentedDictionary) LoadValueWithExtraAndDelete(key *Cell) (*Slice, error) {
	valueExtra, changed, err := d.lookupDeleteWithExtra(key)
	if err != nil {
		return nil, err
	}
	if !changed {
		return nil, ErrNoSuchKeyInDict
	}
	return valueExtra, nil
}

func (d *AugmentedDictionary) LoadValueAndDelete(key *Cell) (*Slice, error) {
	valueExtra, err := d.LoadValueWithExtraAndDelete(key)
	if err != nil {
		return nil, err
	}
	value := new(Slice)
	if err = d.decomposeValueExtraInto(valueExtra, value, nil); err != nil {
		return nil, err
	}
	return value, nil
}

func (d *AugmentedDictionary) LoadValueExtraAndDelete(key *Cell) (*Slice, *Slice, error) {
	valueExtra, err := d.LoadValueWithExtraAndDelete(key)
	if err != nil {
		return nil, nil, err
	}
	return d.decomposeValueExtra(valueExtra)
}

// LoadValueAndDeleteByBytesKeyInto removes a byte-backed key and writes its
// value into caller-owned storage without materializing the key.
func (d *AugmentedDictionary) LoadValueAndDeleteByBytesKeyInto(key []byte, value *Slice) error {
	return d.loadValueExtraAndDeleteByBytesKeyInto(key, value, nil)
}

// LoadValueExtraAndDeleteByBytesKeyInto is LoadValueAndDeleteByBytesKeyInto
// with the removed leaf augmentation returned separately.
func (d *AugmentedDictionary) LoadValueExtraAndDeleteByBytesKeyInto(key []byte, value, extra *Slice) error {
	return d.loadValueExtraAndDeleteByBytesKeyInto(key, value, extra)
}

func (d *AugmentedDictionary) loadValueExtraAndDeleteByBytesKeyInto(key []byte, value, extra *Slice) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}
	if d.keySz > maxDictKeyBits {
		return fmt.Errorf("dict key size exceeds %d bits", maxDictKeyBits)
	}
	if uint(len(key))*8 < d.keySz {
		return fmt.Errorf("incorrect key size")
	}

	keyCell := Cell{data: key, bitsSz: uint16(d.keySz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.loadValueExtraAndDeleteByKeySliceInto(&keySlice, value, extra)
}

// LoadValueAndDeleteBySliceKeyInto removes a key from the first key-size
// remaining bits without consuming the source slice.
func (d *AugmentedDictionary) LoadValueAndDeleteBySliceKeyInto(key, value *Slice) error {
	return d.loadValueExtraAndDeleteBySliceKeyInto(key, value, nil)
}

// LoadValueExtraAndDeleteBySliceKeyInto is LoadValueAndDeleteBySliceKeyInto
// with the removed leaf augmentation returned separately.
func (d *AugmentedDictionary) LoadValueExtraAndDeleteBySliceKeyInto(key, value, extra *Slice) error {
	return d.loadValueExtraAndDeleteBySliceKeyInto(key, value, extra)
}

func (d *AugmentedDictionary) loadValueExtraAndDeleteBySliceKeyInto(key, value, extra *Slice) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}
	keySlice, err := fixedDictKeySlice(key, d.keySz)
	if err != nil {
		return err
	}
	return d.loadValueExtraAndDeleteByKeySliceInto(&keySlice, value, extra)
}

// LoadValueAndDeleteByUintKeyInto removes a zero-extended unsigned key without
// a big.Int or key-cell allocation.
func (d *AugmentedDictionary) LoadValueAndDeleteByUintKeyInto(key uint64, value *Slice) error {
	return d.loadValueExtraAndDeleteByUintKeyInto(key, value, nil)
}

// LoadValueExtraAndDeleteByUintKeyInto is LoadValueAndDeleteByUintKeyInto with
// the removed leaf augmentation returned separately.
func (d *AugmentedDictionary) LoadValueExtraAndDeleteByUintKeyInto(key uint64, value, extra *Slice) error {
	return d.loadValueExtraAndDeleteByUintKeyInto(key, value, extra)
}

func (d *AugmentedDictionary) loadValueExtraAndDeleteByUintKeyInto(key uint64, value, extra *Slice) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}

	var keyBuilder Builder
	if err := initUintKeyBuilder(key, d.keySz, &keyBuilder); err != nil {
		return err
	}
	keyCell := Cell{data: keyBuilder.data[:keyBuilder.usedBytes()], bitsSz: uint16(keyBuilder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.loadValueExtraAndDeleteByKeySliceInto(&keySlice, value, extra)
}

func (d *AugmentedDictionary) loadValueExtraAndDeleteByKeySliceInto(key, value, extra *Slice) error {
	if value == extra && extra != nil {
		return fmt.Errorf("value and extra destinations must be distinct")
	}
	if err := d.ensureWritable(); err != nil {
		return err
	}
	valueExtra, changed, err := d.lookupDeleteWithExtraSlice(key)
	if err != nil {
		return err
	}
	if !changed {
		return ErrNoSuchKeyInDict
	}
	return d.decomposeValueExtraInto(&valueExtra, value, extra)
}

func (d *AugmentedDictionary) Delete(key *Cell) error {
	_, _, err := d.lookupDeleteWithExtra(key)
	return err
}

// DeleteByBytesKey removes a key using the first key-size bits of a big-endian
// byte slice without materializing a key cell. An absent key is a no-op, as it
// is for Delete.
func (d *AugmentedDictionary) DeleteByBytesKey(key []byte) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}
	if d.keySz > maxDictKeyBits {
		return fmt.Errorf("dict key size exceeds %d bits", maxDictKeyBits)
	}
	if uint(len(key))*8 < d.keySz {
		return fmt.Errorf("incorrect key size")
	}

	keyCell := Cell{data: key, bitsSz: uint16(d.keySz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.deleteByKeySlice(&keySlice)
}

// DeleteBySliceKey removes a key using the first key-size remaining bits
// without consuming the source slice.
func (d *AugmentedDictionary) DeleteBySliceKey(key *Slice) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}
	keySlice, err := fixedDictKeySlice(key, d.keySz)
	if err != nil {
		return err
	}
	return d.deleteByKeySlice(&keySlice)
}

// DeleteByUintKey removes a zero-extended unsigned key without a big.Int or
// key-cell allocation.
func (d *AugmentedDictionary) DeleteByUintKey(key uint64) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}

	var keyBuilder Builder
	if err := initUintKeyBuilder(key, d.keySz, &keyBuilder); err != nil {
		return err
	}
	keyCell := Cell{data: keyBuilder.data[:keyBuilder.usedBytes()], bitsSz: uint16(keyBuilder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.deleteByKeySlice(&keySlice)
}

func (d *AugmentedDictionary) deleteByKeySlice(key *Slice) error {
	if err := d.ensureWritable(); err != nil {
		return err
	}
	_, _, err := d.lookupDeleteWithExtraSlice(key)
	return err
}

func (d *AugmentedDictionary) Set(key, value *Cell) error {
	_, err := d.SetWithMode(key, value, DictSetModeSet)
	return err
}

func (d *AugmentedDictionary) SetWithMode(key, value *Cell, mode DictSetMode) (bool, error) {
	if value == nil {
		return false, fmt.Errorf("value is nil")
	}
	if d == nil {
		return false, fmt.Errorf("dict is nil")
	}
	if key == nil || key.BitsSize() != d.keySz {
		return false, fmt.Errorf("invalid key size")
	}
	if err := d.ensureWritable(); err != nil {
		return false, err
	}

	var keySlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return false, fmt.Errorf("failed to load key: %w", err)
	}
	return d.setCellWithModeSlice(&keySlice, value, mode)
}

func (d *AugmentedDictionary) SetBuilder(key *Cell, value *Builder) error {
	_, err := d.SetBuilderWithMode(key, value, DictSetModeSet)
	return err
}

func (d *AugmentedDictionary) SetBuilderWithMode(key *Cell, value *Builder, mode DictSetMode) (bool, error) {
	if d == nil {
		return false, fmt.Errorf("dict is nil")
	}
	if key == nil || key.BitsSize() != d.keySz {
		return false, fmt.Errorf("invalid key size")
	}
	if value == nil {
		return false, fmt.Errorf("value builder is nil")
	}
	if err := d.ensureWritable(); err != nil {
		return false, err
	}

	var keySlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return false, fmt.Errorf("failed to load key: %w", err)
	}
	return d.setBuilderWithModeSlice(&keySlice, value, mode)
}

// SetBuilderByBytesKey stores a value using the first key-size bits of a
// big-endian byte slice without materializing a key cell.
func (d *AugmentedDictionary) SetBuilderByBytesKey(key []byte, value *Builder) error {
	_, err := d.SetBuilderByBytesKeyWithMode(key, value, DictSetModeSet)
	return err
}

// SetBuilderByBytesKeyWithMode is SetBuilderWithMode for a byte-backed key.
func (d *AugmentedDictionary) SetBuilderByBytesKeyWithMode(key []byte, value *Builder, mode DictSetMode) (bool, error) {
	if d == nil {
		return false, fmt.Errorf("dict is nil")
	}
	if value == nil {
		return false, fmt.Errorf("value builder is nil")
	}
	if d.keySz > maxDictKeyBits {
		return false, fmt.Errorf("dict key size exceeds %d bits", maxDictKeyBits)
	}
	if uint(len(key))*8 < d.keySz {
		return false, fmt.Errorf("incorrect key size")
	}

	keyCell := Cell{data: key, bitsSz: uint16(d.keySz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	if err := d.ensureWritable(); err != nil {
		return false, err
	}
	return d.setBuilderWithModeSlice(&keySlice, value, mode)
}

// SetBuilderBySliceKeyWithMode stores a value using the first key-size
// remaining bits without consuming the source slice.
func (d *AugmentedDictionary) SetBuilderBySliceKeyWithMode(key *Slice, value *Builder, mode DictSetMode) (bool, error) {
	if d == nil {
		return false, fmt.Errorf("dict is nil")
	}
	if value == nil {
		return false, fmt.Errorf("value builder is nil")
	}
	keySlice, err := fixedDictKeySlice(key, d.keySz)
	if err != nil {
		return false, err
	}
	if err = d.ensureWritable(); err != nil {
		return false, err
	}
	return d.setBuilderWithModeSlice(&keySlice, value, mode)
}

// SetBuilderByUintKeyWithMode stores a value under a zero-extended unsigned
// key without a big.Int or key-cell allocation.
func (d *AugmentedDictionary) SetBuilderByUintKeyWithMode(key uint64, value *Builder, mode DictSetMode) (bool, error) {
	if d == nil {
		return false, fmt.Errorf("dict is nil")
	}
	if value == nil {
		return false, fmt.Errorf("value builder is nil")
	}

	var keyBuilder Builder
	if err := initUintKeyBuilder(key, d.keySz, &keyBuilder); err != nil {
		return false, err
	}
	keyCell := Cell{data: keyBuilder.data[:keyBuilder.usedBytes()], bitsSz: uint16(keyBuilder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	if err := d.ensureWritable(); err != nil {
		return false, err
	}
	return d.setBuilderWithModeSlice(&keySlice, value, mode)
}

func (d *AugmentedDictionary) setBuilderWithModeSlice(keySlice *Slice, value *Builder, mode DictSetMode) (bool, error) {
	return d.setValueWithModeSlice(keySlice, value, nil, mode)
}

func (d *AugmentedDictionary) setCellWithModeSlice(keySlice *Slice, value *Cell, mode DictSetMode) (bool, error) {
	return d.setValueWithModeSlice(keySlice, nil, value, mode)
}

func (d *AugmentedDictionary) setValueWithModeSlice(keySlice *Slice, value *Builder, valueCell *Cell, mode DictSetMode) (bool, error) {
	newRoot, rootExtra, _, changed, err := d.editAugKey(keySlice, value, valueCell, mode, false)
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	rootExtraCell, err := materializeRootExtra(&rootExtra)
	if err != nil {
		return false, err
	}
	if err = d.setRootWithExtra(newRoot, rootExtraCell); err != nil {
		return false, err
	}
	return true, nil
}

func (d *AugmentedDictionary) ToCell() (*Cell, error) {
	if d == nil {
		return nil, nil
	}

	if !d.wrapped {
		if d.root == nil {
			return nil, fmt.Errorf("inline augmented dict cannot be empty")
		}
		return d.root, nil
	}

	rootExtra, err := d.ensureRootExtra()
	if err != nil {
		return nil, err
	}

	if rootExtra.refsCount() == 0 && rootExtra.bitsSz <= 1022 {
		return storeAugWrapper(d.root, rootExtra)
	}
	b := BeginCell()
	var rootExtraBuilder Builder
	rootExtra.ToBuilderInto(&rootExtraBuilder)
	if d.root == nil {
		if err := b.StoreUInt(0, 1); err != nil {
			return nil, err
		}
		if err := b.StoreBuilder(&rootExtraBuilder); err != nil {
			return nil, err
		}
		return b.EndCell(), nil
	}

	if err := b.StoreUInt(1, 1); err != nil {
		return nil, err
	}
	if err := b.StoreRef(d.root); err != nil {
		return nil, err
	}
	if err := b.StoreBuilder(&rootExtraBuilder); err != nil {
		return nil, err
	}
	return b.EndCell(), nil
}

func storeAugWrapper(root, extra *Cell) (*Cell, error) {
	n := uint(extra.bitsSz)
	size := int((n + 8) / 8)
	var c *Cell
	if n < 64 {
		x := dictDataWord(extra.data, 0) >> (64 - n) << (63 - n)
		if root == nil {
			return newAugExtraWord(x, n+1), nil
		}
		item := new(cellWithBuf8)
		c = &item.c
		c.data = item.buf[:size:size]
		binary.BigEndian.PutUint64(item.buf[:], x)
	} else {
		c = newCellWithData(size)
		if n >= 72 {
			writeDictKeyTail(c.data, n+1, 1, extra.data, 0)
		} else {
			appendBitRange(c.data, 1, extra.data, 0, n)
		}
	}
	c.bitsSz = uint16(n + 1)
	if root == nil {
		if n == 64 && binary.BigEndian.Uint64(extra.data) == 0 {
			c.typ = encodeCellTypeCache(OrdinaryCellType)
			c.hash0 = zeroAugHashes[65]
		} else {
			finishOrdinaryLeaf(c)
		}
		return c, nil
	}
	c.data[0] |= 0x80
	c.refs[0] = root
	c.setRefsCount(1)
	if err := finishOrdinaryParent(c); err != nil {
		return nil, err
	}
	return c, nil
}

func (d *AugmentedDictionary) MustToCell() *Cell {
	c, err := d.ToCell()
	if err != nil {
		panic(err)
	}
	return c
}

func (d *AugmentedDictionary) AsCell() *Cell {
	return d.MustToCell()
}

func (d *AugmentedDictionary) skipExtra(loader *Slice) error {
	if d == nil || d.aug == nil {
		return fmt.Errorf("augmentation is nil")
	}
	return d.aug.SkipExtra(loader)
}

func (d *AugmentedDictionary) ensureWritable() error {
	if d == nil || d.aug == nil {
		return fmt.Errorf("augmentation is nil")
	}
	return probeEmptyExtra(d.aug)
}

func probeEmptyExtra(aug Augmentation) error {
	s := augExtraPool.Get().(*augExtraScratch)
	err := aug.EmptyExtra(&s.empty)
	s.release()
	return err
}

func (d *AugmentedDictionary) ensureRootExtra() (*Cell, error) {
	if d.rootExtra != nil {
		return d.rootExtra, nil
	}
	if d.aug == nil {
		return nil, fmt.Errorf("augmentation is nil")
	}
	if d.root == nil {
		var extra Builder
		if err := d.aug.EmptyExtra(&extra); err != nil {
			return nil, err
		}
		d.rootExtra = extra.EndCell()
		return d.rootExtra, nil
	}
	extra, err := extractAugmentedNodeExtra(d.root, d.keySz, d.aug.SkipExtra)
	if err != nil {
		return nil, err
	}
	d.rootExtra = extra
	return extra, nil
}

func (d *AugmentedDictionary) decomposeValueExtra(valueExtra *Slice) (*Slice, *Slice, error) {
	if valueExtra == nil {
		return nil, nil, ErrNoSuchKeyInDict
	}
	pair := &[2]Slice{*valueExtra, *valueExtra}
	if err := d.skipExtra(&pair[0]); err != nil {
		pair[0] = Slice{}
		return nil, nil, err
	}
	pair[1].bitEnd, pair[1].refEnd = pair[0].bitStart, pair[0].refStart
	return &pair[0], &pair[1], nil
}

func (d *AugmentedDictionary) decomposeValueExtraInto(valueExtra, value, extra *Slice) error {
	if value == extra && extra != nil {
		return fmt.Errorf("value and extra destinations must be distinct")
	}

	original := *valueExtra
	valueBefore := *value
	*value = original
	if err := d.skipExtra(value); err != nil {
		// Use the caller-owned destination as parsing scratch so the
		// interface call does not force a temporary Slice onto the heap.
		// Roll it back before returning to keep Into error paths atomic.
		*value = valueBefore
		return err
	}

	if extra != nil {
		*extra = original
		extra.bitEnd = value.bitStart
		extra.refEnd = value.refStart
	}
	return nil
}

func augmentedNodeExtraView(node fixedDictNode, remaining uint, skipExtra AugmentedExtraSkipper) (Slice, error) {
	var after Slice
	return augmentedNodeExtraViewScratch(node, remaining, skipExtra, &after)
}

// augmentedNodeExtraViewScratch is augmentedNodeExtraView with the boundary
// probe backed by caller-owned scratch. The skipper is an opaque function
// value, so a slice whose address reaches it escapes to the heap; a walk that
// visits thousands of nodes passes one scratch from its state instead of
// paying that allocation per node. The scratch holds no result — it is free
// for reuse the moment the call returns.
func augmentedNodeExtraViewScratch(node fixedDictNode, remaining uint, skipExtra AugmentedExtraSkipper, after *Slice) (Slice, error) {
	extra := node.loader
	if !node.isLeaf(remaining) {
		if err := extra.SkipBitsAndRefs(0, 2); err != nil {
			return Slice{}, err
		}
	}

	return cutAugmentedExtra(extra, skipExtra, after)
}

func cutAugmentedExtra(extra Slice, skipExtra AugmentedExtraSkipper, after *Slice) (Slice, error) {
	*after = extra
	if err := skipExtra(after); err != nil {
		return Slice{}, err
	}
	extra.bitEnd = after.bitStart
	extra.refEnd = after.refStart
	return extra, nil
}

// extractAugmentedNodeExtraViewScratch parses the node of c and returns a view
// of its extra, with the boundary probe backed by caller-owned scratch; see
// augmentedNodeExtraViewScratch.
func extractAugmentedNodeExtraViewScratch(c *Cell, keySz uint, skipExtra AugmentedExtraSkipper, after *Slice) (Slice, error) {
	return extractAugmentedNodeExtraViewWithTraceScratch(c, c.Trace(), keySz, skipExtra, after)
}

// extractAugmentedNodeExtraViewWithTraceScratch is the form that takes the
// trace beside the cell rather than attached to it. A child reached through a
// fork carries its trace on the parent's Slice, and materializing that trace
// onto the cell costs a whole cell copy per visited node; passing it as an
// argument notifies exactly the same loads without one.
func extractAugmentedNodeExtraViewWithTraceScratch(c *Cell, trace *Trace, keySz uint, skipExtra AugmentedExtraSkipper, after *Slice) (Slice, error) {
	if trace == nil && c != nil {
		if after.loadAugmentedPayload(c, keySz) {
			payload := *after
			if err := skipExtra(after); err != nil {
				return Slice{}, err
			}
			payload.bitEnd, payload.refEnd = after.bitStart, after.refStart
			return payload, nil
		}
	}
	return parseAugmentedNodeExtraView(c, trace, keySz, skipExtra, after)
}

// The simple edge path has already declined the cell. Keep label
// validation, lazy loading and trace propagation in one place.
func parseAugmentedNodeExtraView(c *Cell, trace *Trace, keySz uint, skipExtra AugmentedExtraSkipper, after *Slice) (Slice, error) {
	var node fixedDictNode
	err := node.load(c, keySz, trace)
	if err != nil {
		return Slice{}, fmt.Errorf("failed to load augmented dict node: %w", err)
	}
	if err = node.rejectSpecial("augmented dict"); err != nil {
		return Slice{}, err
	}
	return augmentedNodeExtraViewScratch(node, keySz, skipExtra, after)
}

func (d *AugmentedDictionary) lookupDeleteWithExtra(key *Cell) (*Slice, bool, error) {
	if d == nil {
		return nil, false, fmt.Errorf("dict is nil")
	}
	if key == nil || key.BitsSize() != d.keySz {
		return nil, false, fmt.Errorf("incorrect key size")
	}
	if err := d.ensureWritable(); err != nil {
		return nil, false, err
	}

	var keySlice Slice
	if err := key.BeginParseInto(&keySlice); err != nil {
		return nil, false, fmt.Errorf("failed to load key: %w", err)
	}
	removed, changed, err := d.lookupDeleteWithExtraSlice(&keySlice)
	if err != nil || !changed {
		return nil, changed, err
	}
	return &removed, true, nil
}

func (d *AugmentedDictionary) lookupDeleteWithExtraSlice(keySlice *Slice) (Slice, bool, error) {
	newRoot, rootExtra, removed, changed, err := d.editAugKey(keySlice, nil, nil, DictSetModeSet, true)
	if err != nil {
		return Slice{}, false, err
	}
	if !changed {
		return Slice{}, false, nil
	}
	var rootExtraCell *Cell
	if newRoot != nil {
		rootExtraCell, err = materializeRootExtra(&rootExtra)
		if err != nil {
			return Slice{}, false, err
		}
	}
	if err = d.setRootWithExtra(newRoot, rootExtraCell); err != nil {
		return Slice{}, false, err
	}
	return removed, true, nil
}

func materializeRootExtra(s *Slice) (*Cell, error) {
	if s.trace == nil && s.RefsNum() == 0 && s.BitsLeft() <= 64 && s.bitStart != 0 {
		return newAugExtraWord(s.PreloadUInt64Padded(), s.BitsLeft()), nil
	}
	return s.ToCell()
}

func (d *AugmentedDictionary) setRootWithExtra(root, rootExtra *Cell) error {
	root = root.withTraceCombined(d.trace)
	d.root = root
	if !d.wrapped {
		d.rootExtra = rootExtra
		return nil
	}

	if d.aug == nil {
		return fmt.Errorf("augmentation is nil")
	}

	if root == nil {
		if rootExtra == nil {
			var extra Builder
			if err := d.aug.EmptyExtra(&extra); err != nil {
				return err
			}
			rootExtra = extra.EndCell()
		}
		d.rootExtra = rootExtra
		return nil
	}

	if rootExtra == nil {
		extra, err := extractAugmentedNodeExtra(root, d.keySz, d.aug.SkipExtra)
		if err != nil {
			return err
		}
		rootExtra = extra
	}
	d.rootExtra = rootExtra
	return nil
}

// An edit reads one path to the leaf and then rebuilds the same forks
// from the bottom up. Keep only the parent and the validated label bounds.
// Read the sibling on the way back so a lazy load or trace has its usual order.
type augEditFork struct {
	cell              *Cell
	trace             *Trace
	remaining, n, end uint16
	edge              uint8
}

func (f *augEditFork) label() Slice {
	return dictEdgeLabel(f.cell, uint(f.n), uint(f.end))
}

// Full short labels of length zero through three fit in the first
// byte. Consume a run of such forks from one key word, leaving the
// first mismatch or slow cell untouched for the general parser.
func takeAugEditForks(branch *Cell, key *Slice, path []augEditFork) (*Cell, []augEditFork) {
	left := key.BitsLeft()
	word := dictDataWord(key.cell.data, uint(key.bitStart))
	// Reserve up to three label bits and the edge bit in the current word.
	stop := max(left, 64) - 60
	for left >= stop && branch != nil && branch.meta == nil && branch.bitsSz >= 2 {
		if branch.flags&(cellFlagLazy|cellFlagSpecial|cellFlagRefsNumMask) != 2<<cellFlagRefsNumShift {
			break
		}
		b := branch.data[0]
		child := branch.refs[word>>63] // Prefetch the common empty-label child.
		n := uint(0)
		if b >= 0x40 {
			if b >= 0x78 {
				break
			}
			n = uint(bits.LeadingZeros8(^(b << 1)))
			if uint(branch.bitsSz) < 2+2*n || (uint64(b)<<(58+n)^word)>>(64-n) != 0 {
				break
			}
			word <<= n
			child = branch.refs[word>>63]
		}
		edge := uint8(word >> 63)
		// Grow only when the inline stack is full. Fill the reserved
		// frame in place, including the empty trace on this path.
		if len(path) == cap(path) {
			path = append(path, augEditFork{})
		} else {
			path = path[:len(path)+1]
		}
		f := &path[len(path)-1]
		f.cell, f.trace = branch, nil
		f.remaining, f.n, f.end, f.edge = uint16(left), uint16(n), uint16(2+2*n), edge
		left -= n + 1
		branch = child
		word <<= 1
	}

	key.bitStart = key.bitEnd - uint16(left)
	return branch, path
}

func wrapAugEditError(path []augEditFork, err error) error {
	for i := len(path) - 1; i >= 0; i-- {
		err = fmt.Errorf("failed to dive into %d ref of branch: %w", path[i].edge, err)
	}
	return err
}

// Callers provide exactly keySz key bits. Delete and replace can stop
// on a mismatched label. Insertion needs the precise split position.
func (d *AugmentedDictionary) editAugKey(key *Slice, value *Builder, valueCell *Cell, mode DictSetMode, remove bool) (*Cell, Slice, Slice, bool, error) {
	var local [16]augEditFork
	path := local[:0]
	branch, trace, left := d.root, d.root.Trace(), d.keySz
	var err error
	var node fixedDictNode
	var matched uint
	var right, diverged bool
	for {
		// A parent may suppress the trace stored on its child. Enter
		// the direct walk only from a cell with no metadata of its own.
		if trace == nil && left >= 4 && branch != nil && branch.meta == nil {
			branch, path = takeAugEditForks(branch, key, path)
			trace = branch.Trace()
			left = key.BitsLeft()
		}
		if branch == nil {
			if remove || mode == DictSetModeReplace {
				return d.root, Slice{}, Slice{}, false, nil
			}
			break
		}
		if err = node.load(branch, left, trace); err != nil {
			err = fmt.Errorf("failed to load branch: %w", err)
			break
		}
		if err = node.rejectSpecial("augmented dict"); err != nil {
			break
		}
		if err = node.validateForkShape(left, true); err != nil {
			break
		}
		n := node.labelLen
		if n != 0 {
			if remove || mode == DictSetModeReplace {
				if !dictLabelMatchesKey(&node.label, key, n) {
					return d.root, Slice{}, Slice{}, false, nil
				}
				key.bitStart += uint16(n)
			} else {
				matched, right, diverged, err = matchLabelView(node.label, n, key)
				if err != nil {
					err = fmt.Errorf("failed to match key prefix: %w", err)
					break
				}
				if diverged {
					break
				}
			}
		}
		if key.BitsLeft() == 0 {
			if !remove && mode == DictSetModeAdd {
				return d.root, Slice{}, Slice{}, false, nil
			}
			break
		}

		edge := uint8(key.bitAt(0))
		key.bitStart++
		branch, trace, err = node.refAndTrace(int(edge))
		if err != nil {
			err = fmt.Errorf("failed to peek %d ref: %w", edge, err)
			break
		}
		path = append(path, augEditFork{
			cell: node.loader.cell, trace: node.loader.trace,
			remaining: uint16(left), n: uint16(n), end: node.loader.bitStart, edge: edge,
		})
		left -= n + 1
	}
	if err != nil {
		return nil, Slice{}, Slice{}, false, wrapAugEditError(path, err)
	}
	// A miss or duplicate needs no builders and touches no sibling.
	var extra, removed Slice
	state := augmentedMutationPool.Get().(*augmentedMutationState)
	switch {
	case remove:
		removed = node.loader
		branch = nil
	case branch == nil:
		branch, extra, err = d.storeSetLeafWithExtra(key, value, valueCell, left, state)
	case diverged:
		branch, extra, err = d.splitAugEdge(&node, key, left, matched, right, value, valueCell, state)
	default:
		branch, extra, err = d.storeSetLeafWithExtra(&node.label, value, valueCell, left, state)
	}

	// A deletion collapses exactly one parent into the surviving child.
	// All other ancestors use the same path for additions and deletions.
	for err == nil && len(path) != 0 {
		i := len(path) - 1
		f := &path[i]
		path = path[:i]
		var other *Cell
		var otherTrace *Trace
		idx := int(f.edge ^ 1)
		direct := f.trace == nil && f.cell.meta == nil
		if direct {
			other = f.cell.refs[idx]
			otherTrace = other.Trace()
		} else {
			v := Slice{cell: f.cell, trace: f.trace, bitStart: f.end, bitEnd: f.cell.bitsSz, refEnd: uint8(f.cell.refsCount())}
			other, otherTrace, err = v.refAndTraceAt(idx)
			if err != nil {
				if branch == nil {
					err = fmt.Errorf("failed to peek neighbour ref %d: %w", idx, err)
				}
				break
			}
		}
		if branch == nil {
			branch, extra, err = d.mergeAugNeighbour(f, other, otherTrace, state)
			continue
		}
		width := uint(f.remaining)
		var peer Slice
		after := &state.skipScratch
		childWidth := width - uint(f.n) - 1
		if otherTrace == nil && other != nil && after.loadAugmentedPayload(other, childWidth) {
			peer = *after
			err = d.aug.SkipExtra(after)
			peer.bitEnd, peer.refEnd = after.bitStart, after.refStart
		} else {
			peer, err = parseAugmentedNodeExtraView(other, otherTrace, childWidth, d.aug.SkipExtra, after)
		}
		if err != nil {
			break
		}
		// A directly reached sibling already owns exactly this trace.
		if !direct {
			other = other.WithTrace(otherTrace)
		}
		part := f.label()
		if f.edge == 0 {
			branch, extra, err = d.storeForkWithExtraSlices(&part, branch, &extra, other, &peer, width, state)
		} else {
			branch, extra, err = d.storeForkWithExtraSlices(&part, other, &peer, branch, &extra, width, state)
		}
	}
	state.release()
	if err != nil {
		return nil, Slice{}, Slice{}, false, wrapAugEditError(path, err)
	}
	return branch, extra, removed, true, nil
}

func (d *AugmentedDictionary) splitAugEdge(node *fixedDictNode, pfx *Slice, keyOffset, bitsMatches uint, isNewRight bool, value *Builder, valueCell *Cell, state *augmentedMutationState) (*Cell, Slice, error) {
	prefixLabel, labelRemainder, err := node.splitLabel(bitsMatches)
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to split old child label: %w", err)
	}

	oldChild := BeginCell().SetTrace(d.trace)
	if err = storeDictLabel(oldChild, &labelRemainder, keyOffset-(bitsMatches+1)); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to store old child label: %w", err)
	}
	node.loader.ToBuilderInto(&state.extra)
	if err = oldChild.StoreBuilderUncheckedDepth(&state.extra); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to store old child payload: %w", err)
	}
	oldExtra, err := augmentedNodeExtraViewScratch(*node, keyOffset, d.aug.SkipExtra, &state.skipScratch)
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to extract old child extra: %w", err)
	}
	oldChildCell := oldChild.EndCell()

	newChild, newExtra, err := d.storeSetLeafWithExtra(pfx, value, valueCell, keyOffset-(bitsMatches+1), state)
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to store new child leaf: %w", err)
	}

	left, right := newChild, oldChildCell
	leftExtra, rightExtra := newExtra, oldExtra
	if isNewRight {
		left, right = right, left
		leftExtra, rightExtra = rightExtra, leftExtra
	}

	return d.storeForkWithExtraSlices(&prefixLabel, left, &leftExtra, right, &rightExtra, keyOffset, state)
}

func (d *AugmentedDictionary) mergeAugNeighbour(f *augEditFork, otherRef *Cell, otherTrace *Trace, state *augmentedMutationState) (*Cell, Slice, error) {
	otherIdx := int(f.edge) ^ 1
	keyOffset, sz := uint(f.remaining), uint(f.n)
	nextKeyOffset := keyOffset - sz - 1
	kPart := f.label()
	var otherNode fixedDictNode
	err := otherNode.load(otherRef, nextKeyOffset, otherTrace)
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to load neighbour ref %d: %w", otherIdx, err)
	}
	if err = otherNode.rejectSpecial("augmented dict"); err != nil {
		return nil, Slice{}, err
	}
	otherExtra, err := augmentedNodeExtraViewScratch(otherNode, nextKeyOffset, d.aug.SkipExtra, &state.skipScratch)
	if err != nil {
		return nil, Slice{}, fmt.Errorf("failed to extract neighbour extra: %w", err)
	}

	var mergedLabel Builder
	if err = mergedLabel.storeSliceFromSlice(&kPart, sz); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to append base label: %w", err)
	}
	if err = mergedLabel.StoreUInt(uint64(otherIdx), 1); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to append neighbour edge bit: %w", err)
	}
	otherLabel := otherNode.labelSlice()
	if err = mergedLabel.storeSliceFromSlice(&otherLabel, otherNode.labelLen); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to append neighbour label: %w", err)
	}
	otherNode.loader.ToBuilderInto(&state.extra)
	merged, err := d.storeNode(builderSliceView(&mergedLabel), &state.extra, keyOffset)
	if err != nil {
		return nil, Slice{}, err
	}
	return merged, otherExtra, nil
}

func (d *AugmentedDictionary) storeLeafWithExtra(keyPfx *Slice, value *Builder, keyOffset uint, state *augmentedMutationState) (*Cell, Slice, error) {
	if value == nil {
		return nil, Slice{}, nil
	}

	refs := value.rawRefs()
	state.valueCell = Cell{data: value.data[:value.usedBytes()], bitsSz: uint16(value.bitsSz)}
	state.valueCell.setRefs(refs)
	// The shell stands in for the cell EndCell would have produced, so it needs
	// that cell's level mask: without it a pruned-branch ref makes ToCell/BaseCell
	// on the borrowed value fail boundary validation. Refs at level 0 give 0.
	state.valueCell.setLevelMask(ordinaryLevelMask(refs))
	state.value = Slice{
		cell:              &state.valueCell,
		bitEnd:            state.valueCell.bitsSz,
		refEnd:            value.refsNum,
		forceCopyOnToCell: true,
	}
	return d.storePreparedLeafWithExtra(keyPfx, keyOffset, state)
}

func (d *AugmentedDictionary) storeSetLeafWithExtra(keyPfx *Slice, value *Builder, valueCell *Cell, keyOffset uint, state *augmentedMutationState) (*Cell, Slice, error) {
	if valueCell == nil {
		return d.storeLeafWithExtra(keyPfx, value, keyOffset, state)
	}

	// Borrow the immutable cell payload directly. Routing Cell setters through
	// ToBuilder here would force a 192-byte temporary to survive the entire
	// mutation walk and escape to the heap.
	refs := valueCell.refs[:valueCell.refsCount()]
	state.valueCell = Cell{data: valueCell.data, bitsSz: valueCell.bitsSz}
	state.valueCell.setRefs(refs)
	state.valueCell.setLevelMask(ordinaryLevelMask(refs))
	state.value = Slice{
		cell:              &state.valueCell,
		bitEnd:            state.valueCell.bitsSz,
		refEnd:            uint8(len(refs)),
		forceCopyOnToCell: true,
	}
	return d.storePreparedLeafWithExtra(keyPfx, keyOffset, state)
}

func (d *AugmentedDictionary) storePreparedLeafWithExtra(keyPfx *Slice, keyOffset uint, state *augmentedMutationState) (*Cell, Slice, error) {
	payload := state.value
	state.extra = Builder{}
	if err := d.aug.LeafExtra(&state.value, &state.extra); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to compute leaf extra: %w", err)
	}

	state.node = Builder{trace: d.trace}
	b := &state.node
	if err := storeDictLabel(b, keyPfx, keyOffset); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to store label: %w", err)
	}
	extraBitStart, extraRefStart := b.bitsSz, b.refsNum
	if err := b.StoreBuilder(&state.extra); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to store leaf extra: %w", err)
	}
	extraBitEnd, extraRefEnd := b.bitsSz, b.refsNum
	if err := b.StoreSliceFrom(&payload); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to store value: %w", err)
	}
	leaf := endNodeCellArena(b, state.arena)
	return leaf, Slice{
		cell:     leaf,
		bitStart: uint16(extraBitStart),
		bitEnd:   uint16(extraBitEnd),
		refStart: extraRefStart,
		refEnd:   extraRefEnd,
	}, nil
}

func (d *AugmentedDictionary) storeLeaf(keyPfx *Slice, value *Builder, keyOffset uint) (*Cell, error) {
	var state augmentedMutationState
	leaf, _, err := d.storeLeafWithExtra(keyPfx, value, keyOffset, &state)
	return leaf, err
}

func (d *AugmentedDictionary) storeForkWithExtra(label *Slice, left, leftExtra, right, rightExtra *Cell, keyOffset uint) (*Cell, *Cell, error) {
	if left == nil || right == nil {
		return nil, nil, fmt.Errorf("augmented dict fork child is nil")
	}

	labelLen := label.BitsLeft()
	if labelLen >= keyOffset {
		return nil, nil, fmt.Errorf("invalid fork label length")
	}

	var leftExtraSlice, rightExtraSlice Slice
	if err := leftExtra.BeginParseInto(&leftExtraSlice); err != nil {
		return nil, nil, fmt.Errorf("failed to load left extra: %w", err)
	}
	if err := rightExtra.BeginParseInto(&rightExtraSlice); err != nil {
		return nil, nil, fmt.Errorf("failed to load right extra: %w", err)
	}
	var state augmentedMutationState
	fork, extraView, err := d.storeForkWithExtraSlices(label, left, &leftExtraSlice, right, &rightExtraSlice, keyOffset, &state)
	if err != nil {
		return nil, nil, err
	}
	extraCell, err := extraView.ToCell()
	if err != nil {
		return nil, nil, err
	}
	return fork, extraCell, nil
}

func (d *AugmentedDictionary) storeForkWithExtraSlices(label *Slice, left *Cell, leftExtra *Slice, right *Cell, rightExtra *Slice, keyOffset uint, state *augmentedMutationState) (*Cell, Slice, error) {
	state.leftExtra = *leftExtra
	state.rightExtra = *rightExtra
	state.extra = Builder{}
	if err := d.aug.CombineExtra(&state.leftExtra, &state.rightExtra, &state.extra); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to compute fork extra: %w", err)
	}

	if d.trace == nil && state.extra.refsNum == 0 {
		n := label.BitsLeft()
		if n == 0 && state.extra.bitsSz <= 1021 {
			return state.storeAugForkBits(0, 2, left, right)
		}
		// When even a run of identical bits is no shorter as hml_same,
		// hml_short is the canonical encoding, with the highest bit zero.
		width := dictLabelSizeBits(keyOffset)
		size := 2 + 2*n
		if n > 0 && n <= width && size <= 3+width && size+state.extra.bitsSz <= 1023 {
			value, err := label.LoadUInt(n)
			if err != nil {
				return nil, Slice{}, fmt.Errorf("failed to store label: %w", err)
			}
			tag := ((uint64(1)<<n - 1) << (n + 1)) | value
			return state.storeAugForkBits(tag, size, left, right)
		}
	}
	state.node = Builder{trace: d.trace}
	b := &state.node
	if err := storeDictLabel(b, label, keyOffset); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to store label: %w", err)
	}
	if err := b.StoreRef(left); err != nil {
		return nil, Slice{}, err
	}
	if err := b.StoreRef(right); err != nil {
		return nil, Slice{}, err
	}
	extraBitStart, extraRefStart := b.bitsSz, b.refsNum
	if err := b.StoreBuilder(&state.extra); err != nil {
		return nil, Slice{}, fmt.Errorf("failed to store fork extra: %w", err)
	}
	fork := endNodeCellArena(b, state.arena)
	return fork, Slice{
		cell:     fork,
		bitStart: uint16(extraBitStart),
		bitEnd:   uint16(b.bitsSz),
		refStart: extraRefStart,
		refEnd:   b.refsNum,
	}, nil
}

// Pack a short label and an already encoded, reference-free extra
// directly into the output cell. The slab and single-key allocation
// share the same depth, mask and hash checks.
func (st *augmentedMutationState) storeAugForkBits(tag uint64, prefix uint, left, right *Cell) (*Cell, Slice, error) {
	n := st.extra.bitsSz
	total := prefix + n
	size := int((total + 7) / 8)
	c, data := st.arena.take(size)
	if c != nil {
		c.data = data
	}
	word := tag<<((-prefix)&63) | binary.BigEndian.Uint64(st.extra.data[:])>>(prefix&63)
	if size <= 8 {
		// Every label has a nonempty prefix, so 1 <= total <= 64.
		word &= ^uint64(0) << ((-total) & 63)
		if c == nil {
			item := new(cellWithBuf8)
			c = &item.c
			c.data = item.buf[:size:size]
			binary.BigEndian.PutUint64(item.buf[:], word)
		} else {
			var buf [8]byte
			binary.BigEndian.PutUint64(buf[:], word)
			copy(c.data, buf[:])
		}
	} else {
		if c == nil {
			c = newCellWithData(size)
		}
		// In a Builder the backing array has 128 bytes, including any
		// partial word. Start the remaining bytes at the first output
		// byte that is not already covered by the first word.
		binary.BigEndian.PutUint64(c.data, word)
		src := st.extra.data[:]
		at := 64 - prefix
		if size >= 16 {
			writeDictKeyTail(c.data, total, 64, src, at)
		} else {
			var tail [8]byte
			binary.BigEndian.PutUint64(tail[:], binary.BigEndian.Uint64(src[at/8:])<<(at&7))
			copy(c.data[8:], tail[:])
			c.data[size-1] &= 0xff << ((-total) & 7)
		}
	}
	c.refs[0], c.refs[1] = left, right
	c.setRefsCount(2)
	c.bitsSz = uint16(total)
	if err := finishOrdinaryParent(c); err != nil {
		return nil, Slice{}, err
	}
	return c, Slice{cell: c, bitStart: uint16(prefix), bitEnd: c.bitsSz, refStart: 2, refEnd: 2}, nil
}

func (d *AugmentedDictionary) storeFork(label *Slice, left, right *Cell, keyOffset uint) (*Cell, error) {
	labelLen := label.BitsLeft()
	childKeyBits := keyOffset - labelLen - 1

	leftExtra, err := extractAugmentedNodeExtra(left, childKeyBits, d.aug.SkipExtra)
	if err != nil {
		return nil, fmt.Errorf("failed to extract left child extra: %w", err)
	}
	rightExtra, err := extractAugmentedNodeExtra(right, childKeyBits, d.aug.SkipExtra)
	if err != nil {
		return nil, fmt.Errorf("failed to extract right child extra: %w", err)
	}

	fork, _, err := d.storeForkWithExtra(label, left, leftExtra, right, rightExtra, keyOffset)
	return fork, err
}

func (d *AugmentedDictionary) storeNode(label *Slice, payload *Builder, keyOffset uint) (*Cell, error) {
	return storeDictNodeTraced(label, payload, keyOffset, d.trace)
}

func validateAugmentedDictRoot(root *Cell, keySz uint, aug Augmentation) error {
	return validateAugmentedDictRootWithTrace(root, keySz, aug, false)
}

func validateAugmentedDictRootWithTrace(root *Cell, keySz uint, aug Augmentation, preserveTrace bool) error {
	if root == nil {
		return validateDictKeySize(keySz)
	}
	if err := validateDictKeySize(keySz); err != nil {
		return err
	}
	if !preserveTrace {
		root = root.WithTrace(nil)
	}

	if err := validateAugmentedDictNode(root, keySz, aug.SkipExtra); err != nil {
		return err
	}

	hasSemantics, err := augmentationSupportsSemantics(aug)
	if err != nil {
		return err
	}
	if hasSemantics {
		walk := augValidateWalk{aug: aug}
		var rootExtra Slice
		if err = walk.node(root, keySz, &rootExtra); err != nil {
			return err
		}
	}
	return nil
}

func augmentationSupportsSemantics(aug Augmentation) (bool, error) {
	scratch := augExtraPool.Get().(*augExtraScratch)
	ok, err := scratch.supportsSemantics(aug)
	scratch.release()
	return ok, err
}

func (scratch *augExtraScratch) supportsSemantics(aug Augmentation) (bool, error) {
	if aug == nil {
		return false, fmt.Errorf("augmentation is nil")
	}

	err := aug.EmptyExtra(&scratch.empty)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, ErrAugmentationSemanticsUnavailable) {
		return false, nil
	}
	return false, err
}

func validateAugmentedDictNode(c *Cell, keySz uint, skipExtra AugmentedExtraSkipper) error {
	if c == nil {
		return fmt.Errorf("augmented dict branch is nil")
	}

	var loader Slice
	labelLen, err := loadCheckedAugNode(c, keySz, &loader)
	if err == ErrAugmentationSemanticsUnavailable {
		// Structural validation accepts a pruned boundary. Recomputing
		// the subtree's extra requires the actual node.
		return nil
	}
	if err != nil {
		return err
	}

	// The extra is only skipped here, never kept, so the walk consumes it in
	// place instead of cutting a cell out of the bits it just stepped over.
	if labelLen == keySz {
		leaf := loader
		if err = skipExtra(&leaf); err != nil {
			return fmt.Errorf("invalid augmented dict leaf extra: %w", err)
		}
		return nil
	}

	fork := loader
	if _, err = fork.LoadRefCell(); err != nil {
		return fmt.Errorf("invalid augmented dict fork left ref: %w", err)
	}
	if _, err = fork.LoadRefCell(); err != nil {
		return fmt.Errorf("invalid augmented dict fork right ref: %w", err)
	}
	if err = skipExtra(&fork); err != nil {
		return fmt.Errorf("invalid augmented dict fork extra: %w", err)
	}
	if fork.BitsLeft() != 0 || fork.RefsNum() != 0 {
		return fmt.Errorf("invalid augmented dict fork node")
	}
	return nil
}

// No callback overlaps a recursive call. Save the verified child views
// by value on the Go stack, and reuse one set of interface arguments for
// the entire validation. An extra with references is finalized before the
// next call can overwrite the builder.
type augValidateWalk struct {
	aug         Augmentation
	computed    Builder
	rest        Slice
	left, right Slice
}

// node recomputes one node's extra from its children (or, at a leaf, from its
// value) and checks it against the extra the node stores, then publishes the
// subtree's extra into out for the parent to combine.
//
// What it publishes is the stored extra itself, as a view into the node cell.
// The check that just passed proves the stored bits are the recomputed ones —
// bit for bit and reference hash for reference hash, and an equal hash means
// equal descriptors, so a stored reference reads exactly like the recomputed
// one it matched. Nothing has to be built to carry the extra upwards.
func (w *augValidateWalk) node(c *Cell, keySz uint, out *Slice) error {
	if c == nil {
		w.computed = Builder{}
		if err := w.aug.EmptyExtra(&w.computed); err != nil {
			return err
		}
		return w.computed.EndCell().BeginParseInto(out)
	}

	var err error
	var left, right *Cell
	// The parent's working cursor is free until both children have
	// completed. Retain the stored window on the stack during descent.
	loader := &w.rest
	labelLen, end, plain := plainDictEdge(c, keySz, true)
	if plain {
		*loader = Slice{cell: c, bitStart: uint16(end), bitEnd: c.bitsSz, refEnd: uint8(c.refsCount())}
		if labelLen < keySz {
			left, right = c.refs[0], c.refs[1]
			loader.refStart = 2
		}
	} else {
		labelLen, err = loadCheckedAugNode(c, keySz, loader)
		if err != nil {
			return err
		}
	}
	if labelLen == keySz {
		stored := *loader
		if err = w.aug.SkipExtra(loader); err != nil {
			return fmt.Errorf("invalid augmented dict leaf extra: %w", err)
		}
		stored.bitEnd, stored.refEnd = loader.bitStart, loader.refStart

		w.computed = Builder{}
		if err = w.aug.LeafExtra(loader, &w.computed); err != nil {
			return err
		}
		if !w.computed.equalsSlice(&stored) {
			return fmt.Errorf("augmented dict leaf extra mismatch")
		}
		return publishAugExtra(&w.computed, &stored, out)
	}

	if !plain {
		left, err = loader.LoadRefCell()
		if err != nil {
			return fmt.Errorf("invalid augmented dict fork left ref: %w", err)
		}
		right, err = loader.LoadRefCell()
		if err != nil {
			return fmt.Errorf("invalid augmented dict fork right ref: %w", err)
		}
	}

	stored := *loader
	if err = w.aug.SkipExtra(loader); err != nil {
		return fmt.Errorf("invalid augmented dict fork extra: %w", err)
	}
	stored.bitEnd, stored.refEnd = loader.bitStart, loader.refStart
	if loader.BitsLeft() != 0 || loader.RefsNum() != 0 {
		return fmt.Errorf("invalid augmented dict fork node")
	}

	childKeyBits := keySz - labelLen - 1
	var l Slice
	if err = w.node(left, childKeyBits, &l); err != nil {
		return fmt.Errorf("invalid left branch: %w", err)
	}
	// The left result must survive recursion. The right child can
	// publish directly into its argument for CombineExtra.
	if err = w.node(right, childKeyBits, &w.right); err != nil {
		return fmt.Errorf("invalid right branch: %w", err)
	}

	w.computed = Builder{}
	w.left = l
	if err = w.aug.CombineExtra(&w.left, &w.right, &w.computed); err != nil {
		return err
	}
	if !w.computed.equalsSlice(&stored) {
		return fmt.Errorf("augmented dict fork extra mismatch")
	}
	return publishAugExtra(&w.computed, &stored, out)
}

// loadCheckedAugNode resolves traced, virtual and lazy nodes. It is also
// used for the structural root check and precise errors on malformed labels.
func loadCheckedAugNode(c *Cell, keySz uint, dst *Slice) (uint, error) {
	if err := c.BeginParseInto(dst); err != nil {
		return 0, fmt.Errorf("failed to load augmented dict node: %w", err)
	}
	if dst.cell.IsSpecial() {
		if dst.cell.GetType() == PrunedCellType {
			return 0, ErrAugmentationSemanticsUnavailable
		}
		return 0, fmt.Errorf("augmented dict has unsupported special cell in tree structure")
	}

	labelLen, err := skipDictLabel(keySz, dst)
	if err != nil {
		return 0, fmt.Errorf("failed to parse augmented dict label: %w", err)
	}

	return labelLen, nil
}

// publishAugExtra hands the parent the subtree extra. Equal bits and equal
// reference hashes make the stored view interchangeable with the recomputed
// builder for a ref-free extra, so that costs no cell. A stored reference can
// still read differently from the one it matched - a pruned stand-in under a
// virtualized view reports the represented hash - so an extra that carries
// references publishes the recomputed cell, exactly as the pre-change walk did.
// The stored view is also published without the node's trace, so recomputing a
// parent extra marks no cell the old walk left unmarked.
func publishAugExtra(computed *Builder, stored *Slice, out *Slice) error {
	if computed.refsNum != 0 {
		return computed.EndCell().BeginParseInto(out)
	}
	*out = *stored
	out.trace = nil
	return nil
}

func extractAugmentedNodeExtra(c *Cell, keySz uint, skipExtra AugmentedExtraSkipper) (*Cell, error) {
	if c == nil {
		return nil, fmt.Errorf("augmented dict branch is nil")
	}

	loader, err := c.BeginParse()
	if err != nil {
		return nil, fmt.Errorf("failed to load augmented dict node: %w", err)
	}
	if trace := loader.Trace(); trace != nil {
		if err = trace.PendingError(); err != nil {
			return nil, err
		}
	}

	labelLen, _, err := loadLabel(keySz, loader, BeginCell())
	if err != nil {
		return nil, fmt.Errorf("failed to parse augmented dict label: %w", err)
	}

	if labelLen == keySz {
		return captureConsumedPrefix(loader.Copy(), skipExtra)
	}

	fork := loader.Copy()
	if _, err = fork.LoadRefCell(); err != nil {
		return nil, fmt.Errorf("failed to load augmented dict left ref: %w", err)
	}
	if _, err = fork.LoadRefCell(); err != nil {
		return nil, fmt.Errorf("failed to load augmented dict right ref: %w", err)
	}
	return captureConsumedPrefix(fork, skipExtra)
}

func captureConsumedPrefix(loader *Slice, consume func(*Slice) error) (*Cell, error) {
	var tmp Slice
	return capturePrefixScratch(loader, consume, &tmp)
}

func capturePrefixScratch(loader *Slice, consume func(*Slice) error, tmp *Slice) (*Cell, error) {
	beforeBits := loader.BitsLeft()
	beforeRefs := loader.RefsNum()

	*tmp = *loader
	if err := consume(tmp); err != nil {
		return nil, err
	}

	consumedBits := beforeBits - tmp.BitsLeft()
	consumedRefs := beforeRefs - tmp.RefsNum()

	// The skipper measured an exact bit window. Reference-bearing
	// prefixes still go through LoadRefCell and the depth checks below.
	if consumedRefs == 0 && consumedBits <= beforeBits {
		if consumedBits <= 64 {
			x := loader.PreloadUInt64Padded() & (^uint64(0) << (64 - consumedBits))
			loader.bitStart += uint16(consumedBits)
			return newAugExtraWord(x, consumedBits), nil
		}

		c := newCellWithData(int((consumedBits + 7) / 8))
		c.bitsSz = uint16(consumedBits)
		writeDictKeyTail(c.data, consumedBits, 0, loader.cell.data, uint(loader.bitStart))
		loader.bitStart += c.bitsSz
		finishOrdinaryLeaf(c)
		return c, nil
	}

	b := BeginCell()
	if consumedBits > 0 {
		if err := loader.loadSliceInto(b.data[:], consumedBits, false); err != nil {
			return nil, err
		}
		b.bitsSz = consumedBits
	}
	for i := 0; i < consumedRefs; i++ {
		ref, err := loader.LoadRefCell()
		if err != nil {
			return nil, err
		}
		if err = b.StoreRef(ref); err != nil {
			return nil, err
		}
	}
	return b.EndCell(), nil
}

func equalCellContents(a, b *Cell) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a == b {
		return true
	}
	if a.bitsSz != b.bitsSz || a.refsCount() != b.refsCount() {
		return false
	}

	fullBytes := int(a.bitsSz / 8)
	if !bytes.Equal(a.data[:fullBytes], b.data[:fullBytes]) {
		return false
	}
	if rem := a.bitsSz % 8; rem != 0 {
		mask := byte(0xFF << (8 - rem))
		if a.data[fullBytes]&mask != b.data[fullBytes]&mask {
			return false
		}
	}

	for i := 0; i < a.refsCount(); i++ {
		if a.ref(i).HashKey() != b.ref(i).HashKey() {
			return false
		}
	}
	return true
}

// The bits in x are left-aligned. These extras have no references and
// require the same finalization as an owned dictionary key.
func newAugExtraWord(x uint64, n uint) *Cell {
	item := new(cellWithBuf8)
	c := &item.c
	c.bitsSz = uint16(n)
	if n != 0 {
		used := (n + 7) / 8
		c.data = item.buf[:used:used]
		binary.BigEndian.PutUint64(item.buf[:], x)
	}
	if x == 0 {
		c.typ = encodeCellTypeCache(OrdinaryCellType)
		c.hash0 = zeroAugHashes[n]
	} else {
		finishOrdinaryLeaf(c)
	}
	return c
}

// The all-zero encoding is common for empty dictionaries and zero
// currencies. The cell and its data stay private to each result.
var zeroAugHashes = func() (out [66]Hash) {
	var data [9]byte
	for i := range out {
		c := Cell{data: data[:(i+7)/8], bitsSz: uint16(i)}
		finishOrdinaryLeaf(&c)
		out[i] = c.hash0
	}
	return
}()

func finishAugExtra(b *Builder) *Cell {
	if b.bitsSz <= 64 && b.refsNum == 0 && b.trace == nil {
		return newAugExtraWord(binary.BigEndian.Uint64(b.data[:]), b.bitsSz)
	}
	return b.EndCell()
}
