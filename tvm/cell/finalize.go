package cell

import "fmt"

// cellWithBuf* combine a finalized Cell and its data into one size-classed
// allocation, halving the allocation count of EndCell. Cells are immutable
// after finalization and nothing grows c.data (the slice is capped to its
// length, so any append reallocates), which makes the data aliasing a larger
// allocation safe — BoC parsing already aliases cell data into shared payload
// buffers the same way.
type cellWithBuf8 struct {
	c   Cell
	buf [8]byte
}

type cellWithBuf24 struct {
	c   Cell
	buf [24]byte
}

type cellWithBuf40 struct {
	c   Cell
	buf [40]byte
}

type cellWithBuf56 struct {
	c   Cell
	buf [56]byte
}

type cellWithBuf128 struct {
	c   Cell
	buf [maxCellDataBytes]byte
}

// cellWithMeta fuses a cell with the metadata it is known to need, on the same
// reasoning as the buffers above. Attaching a trace to an untraced cell is the
// single most repeated cell operation a traced collation performs, and it
// otherwise costs two objects where one will do — the collector charges by
// object count, not by bytes.
type cellWithMeta struct {
	c Cell
	m cellMeta
}

// newCellWithData allocates a Cell and its immutable payload in one object.
// The returned data slice has no spare capacity, so callers cannot append into
// the fused allocation after the cell has been finalized.
func newCellWithData(usedBytes int) *Cell {
	switch {
	case usedBytes == 0:
		return &Cell{}
	case usedBytes <= 8:
		x := new(cellWithBuf8)
		x.c.data = x.buf[:usedBytes:usedBytes]
		return &x.c
	case usedBytes <= 24:
		x := new(cellWithBuf24)
		x.c.data = x.buf[:usedBytes:usedBytes]
		return &x.c
	case usedBytes <= 40:
		x := new(cellWithBuf40)
		x.c.data = x.buf[:usedBytes:usedBytes]
		return &x.c
	case usedBytes <= 56:
		x := new(cellWithBuf56)
		x.c.data = x.buf[:usedBytes:usedBytes]
		return &x.c
	default:
		x := new(cellWithBuf128)
		x.c.data = x.buf[:usedBytes:usedBytes]
		return &x.c
	}
}

func finalizeCellFromBuilder(builder *Builder, special bool) (*Cell, error) {
	c := newCellWithData(builder.usedBytes())
	if len(c.data) != 0 {
		copy(c.data, builder.data[:len(c.data)])
	}
	if err := finalizeBuilder(c, builder, special); err != nil {
		return nil, err
	}
	return c, nil
}

// finalizeBuilder completes a zeroed cell whose bounded payload is in
// place. Only refs in rawRefs belong to this version of the builder.
func finalizeBuilder(c *Cell, b *Builder, special bool) error {
	if special {
		if err := fillCellShell(c, b.rawRefs(), b, true); err != nil {
			return err
		}
		return c.calculateHashes()
	}
	c.bitsSz = uint16(b.bitsSz)
	n := int(b.refsNum)
	c.setRefsCount(n)
	if n == 0 {
		finishOrdinaryLeaf(c)
		return nil
	}
	switch n {
	case 4:
		c.refs[3] = b.refs[3]
		fallthrough
	case 3:
		c.refs[2] = b.refs[2]
		fallthrough
	case 2:
		c.refs[1] = b.refs[1]
		fallthrough
	case 1:
		c.refs[0] = b.refs[0]
	}
	return finishOrdinaryParent(c)
}

// finishOrdinaryLeaf completes a fresh ordinary cell with no references.
// A payload up to 53 bytes fits a single padded block.
func finishOrdinaryLeaf(c *Cell) {
	if len(c.data) > 53 {
		if err := c.calculateHashes(); err != nil {
			panic(err)
		}
		return
	}
	c.typ = encodeCellTypeCache(OrdinaryCellType)
	var buf [64]byte
	buf[0], buf[1] = c.descriptors(LevelMask{})
	n := 2 + c.SerializeBOCBodyTo(buf[2:])
	sumSHA256Padded(&c.hash0, buf[:], n)
}

// Every reference of an ordinary zero-mask cell has the same
// visible hash at all levels. Use the existing ordinary path once the
// child references have been checked. Keep the general path for views.
func finishOrdinaryParent(c *Cell) error {
	for _, ref := range c.rawRefs() {
		if ref == nil || ref.meta != nil || ref.flags&cellFlagLevelMaskMask != 0 || ref.depth0 >= maxDepth {
			if err := c.refreshLevelMaskForRefs(); err != nil {
				return err
			}
			return c.calculateHashes()
		}
	}
	c.typ = encodeCellTypeCache(OrdinaryCellType)
	var buf cellHashBuf
	return c.calculateHashesOrdinary(&buf)
}

// fillCellShell sets up references and the level mask without hashing.
// The deferred decompressor also needs ordinary cells in this state.
func fillCellShell(c *Cell, refs []*Cell, builder *Builder, special bool) error {
	c.bitsSz = uint16(builder.bitsSz)
	c.setSpecial(special)
	copy(c.refs[:], refs)
	c.setRefsCount(len(refs))
	if !special {
		// A fresh ordinary cell derives its mask from these same refs.
		// Validate depth and build that mask in a single pass.
		return c.refreshLevelMaskForRefs()
	}
	if err := validateCellRefDepthLimit(refs); err != nil {
		return err
	}
	if err := refreshSpecialCellLevelMask(c); err != nil {
		return err
	}
	return validateBoundaryCell(c)
}

// finalizeCellInto uses space supplied by the caller. A bulk
// dictionary build can allocate nodes and payloads in two slabs.
func finalizeCellInto(dst *Cell, buf []byte, builder *Builder, special bool) error {
	usedBytes := builder.usedBytes()
	if usedBytes > len(buf) {
		return fmt.Errorf("cell data of %d bytes does not fit the %d byte arena window", usedBytes, len(buf))
	}

	*dst = Cell{}
	if usedBytes > 0 {
		copy(buf, builder.data[:usedBytes])
		dst.data = buf[:usedBytes:usedBytes]
	}
	return finalizeBuilder(dst, builder, special)
}

func refreshSpecialCellLevelMask(c *Cell) error {
	if c.bitsSz < 8 {
		return fmt.Errorf("not enough data for a special cell")
	}

	switch Type(c.data[0]) {
	case PrunedCellType:
		if _, err := specialCellRefs(c, PrunedCellType, false); err != nil {
			return err
		}
		if c.bitsSz < 16 {
			return fmt.Errorf("not enough data for a pruned branch special cell")
		}
		c.setLevelMask(LevelMask{c.data[1]})
	case LibraryCellType:
		if _, err := specialCellRefs(c, LibraryCellType, false); err != nil {
			return err
		}
		c.setLevelMask(LevelMask{})
	case MerkleProofCellType:
		refs, err := specialCellRefs(c, MerkleProofCellType, false)
		if err != nil {
			return err
		}
		c.setLevelMask(LevelMask{refs[0].getLevelMask().Mask >> 1})
	case MerkleUpdateCellType:
		refs, err := specialCellRefs(c, MerkleUpdateCellType, false)
		if err != nil {
			return err
		}
		left, right := refs[0], refs[1]
		c.setLevelMask(LevelMask{(left.getLevelMask().Mask | right.getLevelMask().Mask) >> 1})
	default:
		return fmt.Errorf("unknown special cell type")
	}
	return nil
}
