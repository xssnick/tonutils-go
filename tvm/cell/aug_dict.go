package cell

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"
	"sync"
)

var ErrAugmentationSemanticsUnavailable = errors.New("augmented dict was loaded without augmentation semantics; provide an augmentation in LoadAugDict to enable mutation and extra validation")

// EmptyExtra must be called for every mutation because implementations may
// change availability at runtime. Pool only its empty destination: this keeps
// that behavior while removing the 192-byte interface escape from the hot path.
var augmentedWritabilityBuilderPool = sync.Pool{New: func() any { return new(Builder) }}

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

	var rootExtra Builder
	if err := aug.EmptyExtra(&rootExtra); err != nil {
		return nil, fmt.Errorf("failed to compute empty extra: %w", err)
	}

	return &AugmentedDictionary{
		keySz:     keySz,
		rootExtra: rootExtra.EndCell(),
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
	cursor := *c

	// The materialized loader parses extras twice. On traced paths this is
	// observable through child/load hooks; lazy or proof refs may also yield
	// a different error on their second load. Keep its exact access sequence.
	materialize := skipValue == nil || c.trace != nil || c.cell.IsVirtualized() || c.cell.IsSpecial()
	for _, ref := range c.cell.refs[c.refStart:c.refEnd] {
		if ref.meta != nil || ref.IsSpecial() || ref.IsLazy() {
			materialize = true
			break
		}
	}
	var extra Slice
	if materialize {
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
	} else {
		if aug == nil {
			return fmt.Errorf("augmentation is nil")
		}
		if err := validateDictKeySize(keySz); err != nil {
			return fmt.Errorf("failed to validate augmented dict: %w", err)
		}
		if _, err := parseAugDictRootNode(keySz, &cursor, aug, skipValue, &extra); err != nil {
			return err
		}
		// A borrowed builder value can contain a ref stored with unchecked
		// depth. Materializing the inline root would reject it here.
		if err := validateCellRefDepthLimit(c.cell.refs[c.refStart:cursor.refStart]); err != nil {
			return err
		}
		if extra.RefsNum() != 0 {
			// A skipper can follow an ordinary ref to a traced or lazy
			// descendant. Replay its second read within the captured node.
			second := extra
			second.bitEnd, second.refEnd = cursor.bitStart, cursor.refStart
			if err := aug.SkipExtra(&second); err != nil {
				return err
			}
			extra.bitEnd, extra.refEnd = second.bitStart, second.refStart
		}
	}

	*c = cursor
	*dst = extra
	return nil
}

// parseAugDictRootNode consumes one HashmapAug node from loader and reports
// whether it was a leaf. skipValue may be nil when the leaf value occupies the
// rest of the slice; the node is then left unconsumed past its extra.
func parseAugDictRootNode(keySz uint, loader *Slice, aug Augmentation, skipValue AugmentedExtraSkipper, extra *Slice) (bool, error) {
	labelLen, _, err := readLabelView(keySz, loader)
	if err != nil {
		return false, fmt.Errorf("%w: failed to parse root label: %w", ErrNotInlineAugDictNode, err)
	}

	leaf := labelLen == keySz
	if !leaf {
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
		start.bitEnd, start.refEnd = loader.bitStart, loader.refStart
		*extra = start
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
	raw, dict, err := newAugDictIteratorInline(c, keySz, aug, skipValue, rev, sgnd)
	if err != nil {
		return nil, err
	}
	return newAugDictIterator(raw, dict), nil
}

// AugDictInlineIteratorAt is AugDictInlineIterator positioned at the nearest
// key to `key` in iteration order; see (*AugmentedDictionary).IteratorExtraAt
// for the positioning semantics.
func (c *Slice) AugDictInlineIteratorAt(keySz uint, aug Augmentation, skipValue AugmentedExtraSkipper, key *Cell, rev bool, sgnd bool, allowEq bool) (*AugDictIterator, error) {
	if key == nil || key.BitsSize() != keySz {
		return nil, fmt.Errorf("incorrect key size")
	}

	raw, dict, err := newAugDictIteratorInline(c, keySz, aug, skipValue, rev, sgnd)
	if err != nil {
		return nil, err
	}

	var target Slice
	if err = key.BeginParseInto(&target); err != nil {
		return nil, fmt.Errorf("failed to load key: %w", err)
	}
	if err = raw.seekFromTop(&target, allowEq); err != nil {
		return nil, err
	}
	return newAugDictIterator(raw, dict), nil
}

// newAugDictIteratorInline parses the inline root node at the slice position,
// bounds its view to exactly the dictionary content (so a leaf value excludes
// unrelated payload following the dict in the same cell) and pushes it as the
// root frame of a fresh iterator. The caller's slice is advanced past the dict.
func newAugDictIteratorInline(loader *Slice, keySz uint, aug Augmentation, skipValue AugmentedExtraSkipper, rev, invertFirst bool) (*DictIterator, *AugmentedDictionary, error) {
	if aug == nil {
		return nil, nil, fmt.Errorf("augmentation is nil")
	}
	if err := validateDictKeySize(keySz); err != nil {
		return nil, nil, fmt.Errorf("failed to validate augmented dict: %w", err)
	}

	labelLen, label, err := readLabelView(keySz, loader)
	if err != nil {
		return nil, nil, err
	}

	body := *loader // positioned right after the label, like a cell-rooted node
	if labelLen == keySz {
		if err = aug.SkipExtra(loader); err != nil {
			return nil, nil, err
		}
		if skipValue != nil {
			if err = skipValue(loader); err != nil {
				return nil, nil, err
			}
		} else {
			loader.bitStart = loader.bitEnd
			loader.refStart = loader.refEnd
		}
	} else {
		if err = loader.SkipBitsAndRefs(0, 2); err != nil {
			return nil, nil, err
		}
		if err = aug.SkipExtra(loader); err != nil {
			return nil, nil, err
		}
	}
	body.bitEnd = loader.bitStart
	body.refEnd = loader.refStart

	node := fixedDictNode{
		cell:     body.cell,
		refView:  newCellRefView(body.cell),
		loader:   body,
		label:    label,
		labelLen: labelLen,
	}
	if err = node.rejectSpecial("augmented dict"); err != nil {
		return nil, nil, err
	}

	it := &DictIterator{keySz: keySz, rev: rev, invertFirst: invertFirst, lenientForkShape: true}
	it.stack = make([]dictIteratorFrame, 0, min(int(keySz)+1, dictIteratorInitialStackDepth))
	if err = it.pushNode(node, keySz, true); err != nil {
		return nil, nil, err
	}
	return it, &AugmentedDictionary{keySz: keySz, aug: aug}, nil
}

func (c *Slice) loadAugDictWithAugmentation(keySz uint, aug Augmentation) (*AugmentedDictionary, error) {
	hasSemantics, err := augmentationSupportsSemantics(aug)
	if err != nil {
		return nil, err
	}

	hasRoot, err := c.LoadBoolBit()
	if err != nil {
		return nil, fmt.Errorf("failed to load augmented dict root flag: %w", err)
	}

	if !hasRoot {
		rootExtra, err := captureConsumedPrefix(c, aug.SkipExtra)
		if err != nil {
			return nil, fmt.Errorf("failed to load augmented dict empty extra: %w", err)
		}

		if hasSemantics {
			var expected Builder
			if err = aug.EmptyExtra(&expected); err != nil {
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

	rootExtra, err := captureConsumedPrefix(c, aug.SkipExtra)
	if err != nil {
		return nil, fmt.Errorf("failed to load augmented dict root extra: %w", err)
	}

	if err = validateDictKeySize(keySz); err != nil {
		return nil, fmt.Errorf("failed to validate augmented dict root: %w", err)
	}

	nodeExtra, err := extractAugmentedNodeExtra(root.WithTrace(nil), keySz, aug.SkipExtra)
	if err != nil {
		return nil, fmt.Errorf("failed to extract augmented dict node extra: %w", err)
	}
	if !equalCellContents(rootExtra, nodeExtra) {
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

func (c *Slice) loadAugDictAsProof(keySz uint, aug Augmentation) (*AugmentedDictionary, error) {
	hasRoot, err := c.LoadBoolBit()
	if err != nil {
		return nil, fmt.Errorf("failed to load augmented dict root flag: %w", err)
	}

	if !hasRoot {
		rootExtra, err := captureConsumedPrefix(c, aug.SkipExtra)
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

	rootExtra, err := captureConsumedPrefix(c, aug.SkipExtra)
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
	if d.keySz <= dictWordLookupMaxKeyBits {
		if key>>d.keySz != 0 {
			return ErrTooBigValue
		}
		return findKeyWordInto(d.root, d.trace, key, d.keySz, valueExtra, dictWalk{lenient: true})
	}

	var keyBuilder Builder
	if err := initUintKeyBuilder(key, d.keySz, &keyBuilder); err != nil {
		return err
	}
	keyCell := Cell{data: keyBuilder.data[:keyBuilder.usedBytes()], bitsSz: uint16(keyBuilder.bitsSz)}
	keySlice := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return d.loadValueWithExtraByKeySliceInto(&keySlice, valueExtra)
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
	var state augmentedMutationState
	newRoot, rootExtra, changed, err := d.set(d.root, d.root.Trace(), keySlice, d.keySz, value, valueCell, mode, &state)
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	rootExtraCell, err := rootExtra.ToCell()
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
	scratch := augmentedWritabilityBuilderPool.Get().(*Builder)
	err := d.aug.EmptyExtra(scratch)
	clear(scratch.data[:scratch.usedBytes()])
	clear(scratch.refs[:scratch.refsNum])
	scratch.trace = nil
	scratch.bitsSz = 0
	scratch.refsNum = 0
	augmentedWritabilityBuilderPool.Put(scratch)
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
	// Both cursors view the same original leaf, but callers may keep
	// either one. Give the pair a fresh shared allocation for each leaf.
	pair := new([2]Slice)
	value, extra := &pair[0], &pair[1]
	if err := d.decomposeValueExtraInto(valueExtra, value, extra); err != nil {
		return nil, nil, err
	}
	return value, extra, nil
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
	node, err := parseFixedDictNodeWithTrace(c, keySz, trace)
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
	var state augmentedMutationState
	newRoot, rootExtra, removed, changed, err := d.delete(d.root, d.root.Trace(), keySlice, d.keySz, &state)
	if err != nil {
		return Slice{}, false, err
	}
	if !changed {
		return Slice{}, false, nil
	}
	var rootExtraCell *Cell
	if newRoot != nil {
		rootExtraCell, err = rootExtra.ToCell()
		if err != nil {
			return Slice{}, false, err
		}
	}
	if err = d.setRootWithExtra(newRoot, rootExtraCell); err != nil {
		return Slice{}, false, err
	}
	return removed, true, nil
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

func (d *AugmentedDictionary) set(branch *Cell, trace *Trace, pfx *Slice, keyOffset uint, value *Builder, valueCell *Cell, mode DictSetMode, state *augmentedMutationState) (*Cell, Slice, bool, error) {
	if branch == nil {
		if mode == DictSetModeReplace {
			return nil, Slice{}, false, nil
		}
		leaf, leafExtra, err := d.storeSetLeafWithExtra(pfx, value, valueCell, keyOffset, state)
		return leaf, leafExtra, err == nil, err
	}

	node, err := parseFixedDictNodeWithTrace(branch, keyOffset, trace)
	if err != nil {
		return nil, Slice{}, false, fmt.Errorf("failed to load branch: %w", err)
	}
	if err = node.rejectSpecial("augmented dict"); err != nil {
		return nil, Slice{}, false, err
	}
	if err = node.validateForkShape(keyOffset, true); err != nil {
		return nil, Slice{}, false, err
	}
	sz, kPart := node.labelLen, node.label

	bitsMatches, isNewRight, diverged, err := matchLabelView(kPart, sz, pfx)
	if err != nil {
		return nil, Slice{}, false, fmt.Errorf("failed to match key prefix: %w", err)
	}

	if !diverged {
		if pfx.BitsLeft() == 0 {
			if mode == DictSetModeAdd {
				return branch, Slice{}, false, nil
			}
			kPartView := kPart
			leaf, leafExtra, err := d.storeSetLeafWithExtra(&kPartView, value, valueCell, keyOffset, state)
			return leaf, leafExtra, err == nil, err
		}

		refIdx := int(pfx.MustLoadUInt(1))
		ref, refTrace, err := node.refAndTrace(refIdx)
		if err != nil {
			return nil, Slice{}, false, fmt.Errorf("failed to peek %d ref: %w", refIdx, err)
		}

		nextKeyOffset := keyOffset - (bitsMatches + 1)
		ref, refExtra, changed, err := d.set(ref, refTrace, pfx, nextKeyOffset, value, valueCell, mode, state)
		if err != nil {
			return nil, Slice{}, false, fmt.Errorf("failed to dive into %d ref of branch: %w", refIdx, err)
		}
		if !changed {
			return branch, Slice{}, false, nil
		}

		if ref == nil {
			return nil, Slice{}, false, fmt.Errorf("set produced nil child")
		}

		other, otherTrace, err := node.refAndTrace(refIdx ^ 1)
		if err != nil {
			return nil, Slice{}, false, err
		}
		otherExtra, err := extractAugmentedNodeExtraViewWithTraceScratch(
			other, otherTrace, nextKeyOffset, d.aug.SkipExtra, &state.skipScratch)
		if err != nil {
			return nil, Slice{}, false, err
		}
		other = other.WithTrace(otherTrace)
		left, right := other, other
		leftExtra, rightExtra := otherExtra, otherExtra
		if refIdx == 0 {
			left = ref
			leftExtra = refExtra
		} else {
			right = ref
			rightExtra = refExtra
		}

		kPartView := kPart
		newBranch, branchExtra, err := d.storeForkWithExtraSlices(&kPartView, left, &leftExtra, right, &rightExtra, keyOffset, state)
		return newBranch, branchExtra, err == nil, err
	}

	if mode == DictSetModeReplace {
		return branch, Slice{}, false, nil
	}

	prefixLabel, labelRemainder, err := fixedDictNode{label: kPart, labelLen: sz}.splitLabel(bitsMatches)
	if err != nil {
		return nil, Slice{}, false, fmt.Errorf("failed to split old child label: %w", err)
	}

	oldChild := BeginCell().SetTrace(d.trace)
	if err = storeDictLabel(oldChild, &labelRemainder, keyOffset-(bitsMatches+1)); err != nil {
		return nil, Slice{}, false, fmt.Errorf("failed to store old child label: %w", err)
	}
	node.loader.ToBuilderInto(&state.extra)
	if err = oldChild.StoreBuilderUncheckedDepth(&state.extra); err != nil {
		return nil, Slice{}, false, fmt.Errorf("failed to store old child payload: %w", err)
	}
	oldExtra, err := augmentedNodeExtraViewScratch(node, keyOffset, d.aug.SkipExtra, &state.skipScratch)
	if err != nil {
		return nil, Slice{}, false, fmt.Errorf("failed to extract old child extra: %w", err)
	}
	oldChildCell := oldChild.EndCell()

	newChild, newExtra, err := d.storeSetLeafWithExtra(pfx, value, valueCell, keyOffset-(bitsMatches+1), state)
	if err != nil {
		return nil, Slice{}, false, fmt.Errorf("failed to store new child leaf: %w", err)
	}

	left, right := newChild, oldChildCell
	leftExtra, rightExtra := newExtra, oldExtra
	if isNewRight {
		left, right = right, left
		leftExtra, rightExtra = rightExtra, leftExtra
	}

	newBranch, branchExtra, err := d.storeForkWithExtraSlices(&prefixLabel, left, &leftExtra, right, &rightExtra, keyOffset, state)
	return newBranch, branchExtra, err == nil, err
}

func (d *AugmentedDictionary) delete(branch *Cell, trace *Trace, pfx *Slice, keyOffset uint, state *augmentedMutationState) (*Cell, Slice, Slice, bool, error) {
	if branch == nil {
		return nil, Slice{}, Slice{}, false, nil
	}

	node, err := parseFixedDictNodeWithTrace(branch, keyOffset, trace)
	if err != nil {
		return nil, Slice{}, Slice{}, false, fmt.Errorf("failed to load branch: %w", err)
	}
	if err = node.rejectSpecial("augmented dict"); err != nil {
		return nil, Slice{}, Slice{}, false, err
	}
	if err = node.validateForkShape(keyOffset, true); err != nil {
		return nil, Slice{}, Slice{}, false, err
	}
	sz, kPart := node.labelLen, node.label

	label := kPart
	bitsMatches, err := commonSlicePrefix(&label, pfx, sz)
	if err != nil {
		return nil, Slice{}, Slice{}, false, fmt.Errorf("failed to match key prefix: %w", err)
	}
	if bitsMatches < sz {
		return branch, Slice{}, Slice{}, false, nil
	}
	if err = pfx.SkipBits(sz); err != nil {
		return nil, Slice{}, Slice{}, false, fmt.Errorf("failed to consume key prefix: %w", err)
	}

	if pfx.BitsLeft() == 0 {
		return nil, Slice{}, node.loader, true, nil
	}

	refIdx := int(pfx.MustLoadUInt(1))
	ref, refTrace, err := node.refAndTrace(refIdx)
	if err != nil {
		return nil, Slice{}, Slice{}, false, fmt.Errorf("failed to peek %d ref: %w", refIdx, err)
	}

	nextKeyOffset := keyOffset - (bitsMatches + 1)
	ref, refExtra, removed, changed, err := d.delete(ref, refTrace, pfx, nextKeyOffset, state)
	if err != nil {
		return nil, Slice{}, Slice{}, false, fmt.Errorf("failed to dive into %d ref of branch: %w", refIdx, err)
	}
	if !changed {
		return branch, Slice{}, Slice{}, false, nil
	}

	if ref == nil {
		otherIdx := refIdx ^ 1
		otherRef, otherTrace, err := node.refAndTrace(otherIdx)
		if err != nil {
			return nil, Slice{}, Slice{}, false, fmt.Errorf("failed to peek neighbour ref %d: %w", otherIdx, err)
		}

		otherNode, err := parseFixedDictNodeWithTrace(otherRef, nextKeyOffset, otherTrace)
		if err != nil {
			return nil, Slice{}, Slice{}, false, fmt.Errorf("failed to load neighbour ref %d: %w", otherIdx, err)
		}
		if err = otherNode.rejectSpecial("augmented dict"); err != nil {
			return nil, Slice{}, Slice{}, false, err
		}
		otherExtra, err := augmentedNodeExtraViewScratch(otherNode, nextKeyOffset, d.aug.SkipExtra, &state.skipScratch)
		if err != nil {
			return nil, Slice{}, Slice{}, false, fmt.Errorf("failed to extract neighbour extra: %w", err)
		}

		var mergedLabel Builder
		if err = mergedLabel.storeSliceFromSlice(&kPart, sz); err != nil {
			return nil, Slice{}, Slice{}, false, fmt.Errorf("failed to append base label: %w", err)
		}
		if err = mergedLabel.StoreUInt(uint64(otherIdx), 1); err != nil {
			return nil, Slice{}, Slice{}, false, fmt.Errorf("failed to append neighbour edge bit: %w", err)
		}
		otherLabel := otherNode.labelSlice()
		if err = mergedLabel.storeSliceFromSlice(&otherLabel, otherNode.labelLen); err != nil {
			return nil, Slice{}, Slice{}, false, fmt.Errorf("failed to append neighbour label: %w", err)
		}
		otherNode.loader.ToBuilderInto(&state.extra)
		merged, err := d.storeNode(builderSliceView(&mergedLabel), &state.extra, keyOffset)
		if err != nil {
			return nil, Slice{}, Slice{}, false, err
		}
		return merged, otherExtra, removed, true, nil
	}

	otherRef, otherTrace, err := node.refAndTrace(refIdx ^ 1)
	if err != nil {
		return nil, Slice{}, Slice{}, false, err
	}
	otherExtra, err := extractAugmentedNodeExtraViewWithTraceScratch(
		otherRef, otherTrace, nextKeyOffset, d.aug.SkipExtra, &state.skipScratch)
	if err != nil {
		return nil, Slice{}, Slice{}, false, err
	}
	otherRef = otherRef.WithTrace(otherTrace)
	left, right := otherRef, otherRef
	leftExtra, rightExtra := otherExtra, otherExtra
	if refIdx == 0 {
		left = ref
		leftExtra = refExtra
	} else {
		right = ref
		rightExtra = refExtra
	}

	newBranch, branchExtra, err := d.storeForkWithExtraSlices(&kPart, left, &leftExtra, right, &rightExtra, keyOffset, state)
	if err != nil {
		return nil, Slice{}, Slice{}, false, err
	}
	return newBranch, branchExtra, removed, true, nil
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
	// ToBuilder here would force that 192-byte builder to survive the recursive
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
		if err = walk.node(root, keySz, 0, &rootExtra); err != nil {
			return err
		}
	}
	return nil
}

func augmentationSupportsSemantics(aug Augmentation) (bool, error) {
	if aug == nil {
		return false, fmt.Errorf("augmentation is nil")
	}

	var extra Builder
	err := aug.EmptyExtra(&extra)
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
	if err := c.BeginParseInto(&loader); err != nil {
		return fmt.Errorf("failed to load augmented dict node: %w", err)
	}
	if loader.cell.IsSpecial() {
		if loader.cell.GetType() == PrunedCellType {
			return nil
		}
		return fmt.Errorf("augmented dict has unsupported special cell in tree structure")
	}

	labelLen, _, err := readLabelView(keySz, &loader)
	if err != nil {
		return fmt.Errorf("failed to parse augmented dict label: %w", err)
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

// augValidateLevel is the scratch one tree level of a semantic validation walk
// works in. Every pointer the augmentation callbacks receive lives here: they
// are interface calls, so a Builder or Slice handed to them escapes, and one
// set per level replaces one set per node.
type augValidateLevel struct {
	computed    Builder
	rest        Slice
	left, right Slice
	buf         [maxCellDataBytes]byte
}

// augValidateWalk recomputes the augmentation of a whole subtree. Levels are
// held by pointer so that growing the stack never moves a frame's scratch out
// from under it.
type augValidateWalk struct {
	aug    Augmentation
	levels []*augValidateLevel
}

func (w *augValidateWalk) level(depth int) *augValidateLevel {
	for len(w.levels) <= depth {
		w.levels = append(w.levels, new(augValidateLevel))
	}
	return w.levels[depth]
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
func (w *augValidateWalk) node(c *Cell, keySz uint, depth int, out *Slice) error {
	lvl := w.level(depth)

	if c == nil {
		lvl.computed = Builder{}
		if err := w.aug.EmptyExtra(&lvl.computed); err != nil {
			return err
		}
		return lvl.computed.EndCell().BeginParseInto(out)
	}

	var loader Slice
	if err := c.BeginParseInto(&loader); err != nil {
		return fmt.Errorf("failed to load augmented dict node: %w", err)
	}
	if loader.cell.IsSpecial() {
		if loader.cell.GetType() == PrunedCellType {
			return ErrAugmentationSemanticsUnavailable
		}
		return fmt.Errorf("augmented dict has unsupported special cell in tree structure")
	}

	labelLen, _, err := readLabelView(keySz, &loader)
	if err != nil {
		return fmt.Errorf("failed to parse augmented dict label: %w", err)
	}

	if labelLen == keySz {
		stored := loader
		lvl.rest = loader
		if err = w.aug.SkipExtra(&lvl.rest); err != nil {
			return fmt.Errorf("invalid augmented dict leaf extra: %w", err)
		}
		stored.bitEnd, stored.refEnd = lvl.rest.bitStart, lvl.rest.refStart

		lvl.computed = Builder{}
		if err = w.aug.LeafExtra(&lvl.rest, &lvl.computed); err != nil {
			return err
		}
		if !lvl.computed.equalsSlice(&stored, &lvl.buf) {
			return fmt.Errorf("augmented dict leaf extra mismatch")
		}
		return publishAugExtra(&lvl.computed, &stored, out)
	}

	left, err := loader.LoadRefCell()
	if err != nil {
		return fmt.Errorf("invalid augmented dict fork left ref: %w", err)
	}
	right, err := loader.LoadRefCell()
	if err != nil {
		return fmt.Errorf("invalid augmented dict fork right ref: %w", err)
	}

	stored := loader
	lvl.rest = loader
	if err = w.aug.SkipExtra(&lvl.rest); err != nil {
		return fmt.Errorf("invalid augmented dict fork extra: %w", err)
	}
	stored.bitEnd, stored.refEnd = lvl.rest.bitStart, lvl.rest.refStart
	if lvl.rest.BitsLeft() != 0 || lvl.rest.RefsNum() != 0 {
		return fmt.Errorf("invalid augmented dict fork node")
	}

	childKeyBits := keySz - labelLen - 1
	if err = w.node(left, childKeyBits, depth+1, &lvl.left); err != nil {
		return fmt.Errorf("invalid left branch: %w", err)
	}
	if err = w.node(right, childKeyBits, depth+1, &lvl.right); err != nil {
		return fmt.Errorf("invalid right branch: %w", err)
	}

	lvl.computed = Builder{}
	if err = w.aug.CombineExtra(&lvl.left, &lvl.right, &lvl.computed); err != nil {
		return err
	}
	if !lvl.computed.equalsSlice(&stored, &lvl.buf) {
		return fmt.Errorf("augmented dict fork extra mismatch")
	}
	return publishAugExtra(&lvl.computed, &stored, out)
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
	beforeBits := loader.BitsLeft()
	beforeRefs := loader.RefsNum()

	tmp := *loader
	if err := consume(&tmp); err != nil {
		return nil, err
	}

	consumedBits := beforeBits - tmp.BitsLeft()
	consumedRefs := beforeRefs - tmp.RefsNum()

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
