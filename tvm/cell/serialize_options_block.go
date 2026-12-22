package cell

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// ErrNotBlock reports a root that is not a well-formed block, so its
// serialization mode cannot be derived. The reference node fails the same way
// ("failed to unpack block") and never falls back to a default mode.
var ErrNotBlock = errors.New("failed to unpack block")

const (
	blockMagic     = 0x11ef55aa
	blockInfoMagic = 0x9bc7a987

	blockRootBits = 32 + 32

	// block_info#9bc7a987 without and with gen_software (flags bit 0).
	blockInfoBits             = 536
	blockInfoGenSoftwareBits  = 104
	blockInfoFlagsByte        = 9
	blockInfoSeqnoByte        = 10
	blockInfoVertSeqnoByte    = 14
	blockInfoFlagGenSoftware  = 1
	blockInfoFlagNoIntHashes  = 2
	blockInfoMaxFlags         = 3
	blockInfoBitNotMaster     = 0x80
	blockInfoBitVertSeqnoIncr = 0x01
)

// BlockBOCOptions returns the canonical file serialization of a block: the
// file hash in a block id is the SHA-256 of exactly these bytes. Blocks with
// BlockInfo.flags bit 1 set are written without per-cell hashes (reference mode
// 23), all others with them (mode 31). The choice is a pure function of the
// root, never of the config or the global version.
//
// The root must be a block: it is checked exactly like the reference
// new_serialization_mode, which unpacks Block and BlockInfo. That is the
// block#11ef55aa cell with four references, and an ordinary first reference
// holding block_info#9bc7a987 with flags <= 3, seq_no >= 1,
// vert_seq_no >= vert_seqno_incr and exactly the bits and references its own
// flags call for. Proofs, pruned roots, states and anything else fail with
// ErrNotBlock. Only the root and its first reference are read.
//
// CellsCountHint is left zero for the caller to set.
func BlockBOCOptions(root *Cell) (BOCSerializeOptions, error) {
	// The serializer resolves lazy cells outside any trace as well: choosing
	// the wire mode is not a read of block content.
	root, err := root.loadWithTrace(nil)
	if err != nil {
		return BOCSerializeOptions{}, fmt.Errorf("failed to load block root: %w", err)
	}

	if root.IsSpecial() || root.bitsSz != blockRootBits || root.refsCount() != 4 ||
		binary.BigEndian.Uint32(root.data) != blockMagic {
		return BOCSerializeOptions{}, fmt.Errorf("%w: root is not a block#11ef55aa cell", ErrNotBlock)
	}

	// Virtualization changes neither the data nor the special bit nor the
	// reference count of a cell, so the raw reference is enough here.
	info, err := root.refs[0].loadWithTrace(nil)
	if err != nil {
		return BOCSerializeOptions{}, fmt.Errorf("failed to load block info: %w", err)
	}

	if info.IsSpecial() || info.bitsSz < blockInfoBits ||
		binary.BigEndian.Uint32(info.data) != blockInfoMagic {
		return BOCSerializeOptions{}, fmt.Errorf("%w: info is not a block_info#9bc7a987 cell", ErrNotBlock)
	}

	flags := info.data[blockInfoFlagsByte]
	if flags > blockInfoMaxFlags {
		return BOCSerializeOptions{}, fmt.Errorf("%w: unsupported block info flags %#x", ErrNotBlock, flags)
	}

	bitFlags := info.data[blockInfoFlagsByte-1]
	wantBits := uint16(blockInfoBits)
	if flags&blockInfoFlagGenSoftware != 0 {
		wantBits += blockInfoGenSoftwareBits
	}

	wantRefs := 1
	if bitFlags&blockInfoBitNotMaster != 0 {
		wantRefs++
	}

	vertSeqnoIncr := uint32(bitFlags & blockInfoBitVertSeqnoIncr)
	if vertSeqnoIncr != 0 {
		wantRefs++
	}

	if info.bitsSz != wantBits || info.refsCount() != wantRefs ||
		binary.BigEndian.Uint32(info.data[blockInfoSeqnoByte:]) == 0 ||
		binary.BigEndian.Uint32(info.data[blockInfoVertSeqnoByte:]) < vertSeqnoIncr {
		return BOCSerializeOptions{}, fmt.Errorf("%w: malformed block info", ErrNotBlock)
	}

	return BOCSerializeOptions{
		WithCRC32C:    true,
		WithIndex:     true,
		WithCacheBits: true,
		WithIntHashes: flags&blockInfoFlagNoIntHashes == 0,
	}, nil
}

// ToBlockBOC serializes a block root into its canonical file bytes, see
// BlockBOCOptions. cellsCountHint pre-sizes the serializer like
// BOCSerializeOptions.CellsCountHint; zero uses default sizing.
func ToBlockBOC(root *Cell, cellsCountHint int) ([]byte, error) {
	opts, err := BlockBOCOptions(root)
	if err != nil {
		return nil, err
	}
	opts.CellsCountHint = cellsCountHint

	scratch := acquireBOCScratch()
	defer releaseBOCScratch(scratch)

	return scratch.Serialize([]*Cell{root}, opts)
}

// ComputeFileHash returns the file hash of a block root: the SHA-256 of its
// canonical file bytes (ToBlockBOC), computed without materializing them.
// It fails with ErrNotBlock for anything that is not a block; the file hash of
// other bags is the plain SHA-256 of whatever bytes they were written as.
func ComputeFileHash(root *Cell) ([sha256.Size]byte, error) {
	opts, err := BlockBOCOptions(root)
	if err != nil {
		return [sha256.Size]byte{}, err
	}

	scratch := acquireBOCScratch()
	defer releaseBOCScratch(scratch)

	return scratch.fileHash(root, opts)
}
