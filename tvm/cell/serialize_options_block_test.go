package cell

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const blockBOCModeTestdata = "testdata/block_boc_mode"

// blockBOCModeCase is one entry of testdata/block_boc_mode/manifest.json: a
// block root and what the reference node serializes it to. Every hash and size
// in it was produced by C++ (block::serialize_block and vm::std_boc_serialize
// with modes 23 and 31); "flipped" is the same block with BlockInfo.flags
// bit 1 toggled.
type blockBOCModeCase struct {
	Name   string `json:"name"`
	Cells  int    `json:"cells"`
	Source string `json:"source"`
	Mode23 string `json:"mode23"`
	Mode31 string `json:"mode31"`

	RootHash      string `json:"root_hash"`
	KnownFileHash string `json:"known_file_hash"`

	SerializeBlockMode     int    `json:"serialize_block_mode"`
	SerializeBlockFileHash string `json:"serialize_block_file_hash"`
	SerializeBlockSize     int    `json:"serialize_block_size"`
	Mode31FileHash         string `json:"mode31_file_hash"`
	Mode31Size             int    `json:"mode31_size"`
	Mode23FileHash         string `json:"mode23_file_hash"`
	Mode23Size             int    `json:"mode23_size"`

	FlippedRootHash               string `json:"flipped_root_hash"`
	FlippedSerializeBlockMode     int    `json:"flipped_serialize_block_mode"`
	FlippedSerializeBlockFileHash string `json:"flipped_serialize_block_file_hash"`
	FlippedSerializeBlockSize     int    `json:"flipped_serialize_block_size"`
	FlippedMode31FileHash         string `json:"flipped_mode31_file_hash"`
	FlippedMode31Size             int    `json:"flipped_mode31_size"`
	FlippedMode23FileHash         string `json:"flipped_mode23_file_hash"`
	FlippedMode23Size             int    `json:"flipped_mode23_size"`
}

func loadBlockBOCModeCases(tb testing.TB) []blockBOCModeCase {
	tb.Helper()

	data, err := os.ReadFile(filepath.Join(blockBOCModeTestdata, "manifest.json"))
	if err != nil {
		tb.Fatal(err)
	}

	var manifest struct {
		Cases []blockBOCModeCase `json:"cases"`
	}
	if err = json.Unmarshal(data, &manifest); err != nil {
		tb.Fatal(err)
	}
	if len(manifest.Cases) == 0 {
		tb.Fatal("block boc mode manifest is empty")
	}
	return manifest.Cases
}

func blockBOCModeCaseByName(tb testing.TB, name string) blockBOCModeCase {
	tb.Helper()

	for _, c := range loadBlockBOCModeCases(tb) {
		if c.Name == name {
			return c
		}
	}
	tb.Fatalf("no block boc mode case %q", name)
	return blockBOCModeCase{}
}

// load returns the block root and the stored C++ mode-23 and mode-31 bytes.
// The large case keeps no serialized copies (nil): its root comes from another
// package's testdata and the outputs are pinned by hash and size only.
func (c blockBOCModeCase) load(tb testing.TB) (root *Cell, mode23, mode31 []byte) {
	tb.Helper()

	source := c.Source
	if source == "" {
		var err error
		if mode23, err = os.ReadFile(filepath.Join(blockBOCModeTestdata, c.Mode23)); err != nil {
			tb.Fatal(err)
		}
		if mode31, err = os.ReadFile(filepath.Join(blockBOCModeTestdata, c.Mode31)); err != nil {
			tb.Fatal(err)
		}
		source = c.Mode23
	}

	data, err := os.ReadFile(filepath.Join(blockBOCModeTestdata, source))
	if err != nil {
		tb.Fatal(err)
	}

	root, err = FromBOC(data)
	if err != nil {
		tb.Fatalf("failed to parse %s: %v", source, err)
	}
	return root, mode23, mode31
}

func blockMode23Options() BOCSerializeOptions {
	return BOCSerializeOptions{WithCRC32C: true, WithIndex: true, WithCacheBits: true}
}

func blockMode31Options() BOCSerializeOptions {
	return BOCSerializeOptions{WithCRC32C: true, WithIndex: true, WithCacheBits: true, WithIntHashes: true}
}

func blockOptionsForMode(tb testing.TB, mode int) BOCSerializeOptions {
	tb.Helper()

	switch mode {
	case 23:
		return blockMode23Options()
	case 31:
		return blockMode31Options()
	}
	tb.Fatalf("unexpected block serialization mode %d", mode)
	return BOCSerializeOptions{}
}

// rebuildBlockWithInfo returns root with its info cell replaced by one holding
// the given data (same references), the way the reference oracle toggles flags.
func rebuildBlockWithInfo(tb testing.TB, root *Cell, mutate func(info []byte)) *Cell {
	tb.Helper()

	info := root.refs[0]
	data := append([]byte(nil), info.data...)
	mutate(data)

	b := BeginCell().MustStoreSlice(data, uint(info.bitsSz))
	for i := 0; i < info.refsCount(); i++ {
		b.MustStoreRef(info.refs[i])
	}

	rb := BeginCell().MustStoreSlice(root.data, uint(root.bitsSz)).MustStoreRef(b.EndCell())
	for i := 1; i < root.refsCount(); i++ {
		rb.MustStoreRef(root.refs[i])
	}
	return rb.EndCell()
}

func flipBlockMode23Flag(tb testing.TB, root *Cell) *Cell {
	return rebuildBlockWithInfo(tb, root, func(info []byte) {
		info[blockInfoFlagsByte] ^= blockInfoFlagNoIntHashes
	})
}

// requireReferenceBOC compares got with what C++ produced: by hash and size
// always, and byte for byte when the reference bytes themselves are stored.
func requireReferenceBOC(tb testing.TB, what string, got, wantBytes []byte, wantHash string, wantSize int) {
	tb.Helper()

	if len(got) != wantSize {
		tb.Fatalf("%s: size %d, reference %d", what, len(got), wantSize)
	}
	if sum := sha256.Sum256(got); hex.EncodeToString(sum[:]) != wantHash {
		tb.Fatalf("%s: sha256 %x, reference %s", what, sum, wantHash)
	}
	if wantBytes != nil && !bytes.Equal(got, wantBytes) {
		tb.Fatalf("%s: bytes differ from the reference file", what)
	}
}

func requireBlockOptions(tb testing.TB, root *Cell, wantMode int) BOCSerializeOptions {
	tb.Helper()

	opts, err := BlockBOCOptions(root)
	if err != nil {
		tb.Fatalf("BlockBOCOptions: %v", err)
	}
	if opts != blockOptionsForMode(tb, wantMode) {
		tb.Fatalf("BlockBOCOptions = %+v, want reference mode %d", opts, wantMode)
	}
	return opts
}

func TestBlockBOCMode_ReferenceFixtures(t *testing.T) {
	for _, c := range loadBlockBOCModeCases(t) {
		t.Run(c.Name, func(t *testing.T) {
			root, refMode23, refMode31 := c.load(t)
			if got := hex.EncodeToString(root.Hash()); got != c.RootHash {
				t.Fatalf("root hash %s, reference %s", got, c.RootHash)
			}

			opts := requireBlockOptions(t, root, c.SerializeBlockMode)

			mode23, err := root.ToBOCWithOptionsErr(blockMode23Options())
			if err != nil {
				t.Fatal(err)
			}
			requireReferenceBOC(t, "mode 23", mode23, refMode23, c.Mode23FileHash, c.Mode23Size)

			mode31, err := root.ToBOCWithOptionsErr(blockMode31Options())
			if err != nil {
				t.Fatal(err)
			}
			requireReferenceBOC(t, "mode 31", mode31, refMode31, c.Mode31FileHash, c.Mode31Size)

			canonical, refCanonical := mode31, refMode31
			if c.SerializeBlockMode == 23 {
				canonical, refCanonical = mode23, refMode23
			}

			block, err := ToBlockBOC(root, c.Cells)
			if err != nil {
				t.Fatalf("ToBlockBOC: %v", err)
			}
			requireReferenceBOC(t, "ToBlockBOC", block, refCanonical, c.SerializeBlockFileHash, c.SerializeBlockSize)

			byOpts, err := root.ToBOCWithOptionsErr(opts)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(byOpts, block) {
				t.Fatal("BlockBOCOptions and ToBlockBOC disagree")
			}

			fileHash, err := ComputeFileHash(root)
			if err != nil {
				t.Fatalf("ComputeFileHash: %v", err)
			}
			if got := hex.EncodeToString(fileHash[:]); got != c.SerializeBlockFileHash {
				t.Fatalf("ComputeFileHash %s, reference %s", got, c.SerializeBlockFileHash)
			}
			if c.KnownFileHash != "" && c.KnownFileHash != c.SerializeBlockFileHash {
				t.Fatalf("reference file hash %s is not the block's real one %s", c.SerializeBlockFileHash, c.KnownFileHash)
			}

			// Both encodings carry the same tree, whatever the parser.
			for name, data := range map[string][]byte{"mode 23": mode23, "mode 31": mode31} {
				for _, parse := range []BOCParseOptions{
					{},
					{TrustedHashes: true, NoCopyPayload: true},
					{Lazy: true, TrustedHashes: true},
					{Lazy: true},
				} {
					parsed, err := FromBOCWithOptions(data, parse)
					if err != nil {
						t.Fatalf("%s: parse %+v: %v", name, parse, err)
					}
					if parsed.HashKey() != root.HashKey() {
						t.Fatalf("%s: parse %+v changed the root hash", name, parse)
					}

					again, err := ToBlockBOC(parsed, 0)
					if err != nil {
						t.Fatalf("%s: ToBlockBOC after parse %+v: %v", name, parse, err)
					}
					if !bytes.Equal(again, canonical) {
						t.Fatalf("%s: re-serialization after parse %+v is not idempotent", name, parse)
					}
				}

				reRoot, reBOC, err := ReserializeBlockBOC(data)
				if err != nil {
					t.Fatalf("%s: ReserializeBlockBOC: %v", name, err)
				}
				if reRoot.HashKey() != root.HashKey() || !bytes.Equal(reBOC, canonical) {
					t.Fatalf("%s: ReserializeBlockBOC is not canonical", name)
				}
			}

			for _, algo := range []CompressionAlgorithm{CompressionBaselineLZ4, CompressionImprovedStructureLZ4} {
				compressed, err := CompressBOC([]*Cell{root}, algo, nil)
				if err != nil {
					t.Fatalf("compress %d: %v", algo, err)
				}

				gotRoot, gotBOC, err := DecompressBlockBOC(compressed, len(mode31)+4096, nil)
				if err != nil {
					t.Fatalf("DecompressBlockBOC %d: %v", algo, err)
				}
				if gotRoot.HashKey() != root.HashKey() || !bytes.Equal(gotBOC, canonical) {
					t.Fatalf("DecompressBlockBOC %d is not canonical", algo)
				}
			}

			flipped := flipBlockMode23Flag(t, root)
			if got := hex.EncodeToString(flipped.Hash()); got != c.FlippedRootHash {
				t.Fatalf("flipped root hash %s, reference %s", got, c.FlippedRootHash)
			}
			if c.FlippedSerializeBlockMode == c.SerializeBlockMode {
				t.Fatal("flipping the flag did not change the reference mode")
			}
			requireBlockOptions(t, flipped, c.FlippedSerializeBlockMode)

			flippedBlock, err := ToBlockBOC(flipped, 0)
			if err != nil {
				t.Fatalf("flipped ToBlockBOC: %v", err)
			}
			requireReferenceBOC(t, "flipped ToBlockBOC", flippedBlock, nil, c.FlippedSerializeBlockFileHash, c.FlippedSerializeBlockSize)
			requireReferenceBOC(t, "flipped mode 23", flipped.ToBOCWithOptions(blockMode23Options()), nil, c.FlippedMode23FileHash, c.FlippedMode23Size)
			requireReferenceBOC(t, "flipped mode 31", flipped.ToBOCWithOptions(blockMode31Options()), nil, c.FlippedMode31FileHash, c.FlippedMode31Size)

			flippedHash, err := ComputeFileHash(flipped)
			if err != nil {
				t.Fatalf("flipped ComputeFileHash: %v", err)
			}
			if got := hex.EncodeToString(flippedHash[:]); got != c.FlippedSerializeBlockFileHash {
				t.Fatalf("flipped ComputeFileHash %s, reference %s", got, c.FlippedSerializeBlockFileHash)
			}
		})
	}
}

// testBlockInfo describes the fields of block_info#9bc7a987 that decide whether
// it unpacks; everything else is filler.
type testBlockInfo struct {
	flags         byte
	notMaster     bool
	vertSeqnoIncr bool
	seqno         uint32
	vertSeqno     uint32
}

func (i testBlockInfo) cell() *Cell {
	b := BeginCell().
		MustStoreUInt(blockInfoMagic, 32).
		MustStoreUInt(0, 32).
		MustStoreBoolBit(i.notMaster).
		MustStoreUInt(0, 6).
		MustStoreBoolBit(i.vertSeqnoIncr).
		MustStoreUInt(uint64(i.flags), 8).
		MustStoreUInt(uint64(i.seqno), 32).
		MustStoreUInt(uint64(i.vertSeqno), 32).
		MustStoreUInt(0, 2+6).
		MustStoreInt(-1, 32).
		MustStoreUInt(1<<63, 64).
		MustStoreUInt(1700000000, 32).
		MustStoreUInt(1000, 64).
		MustStoreUInt(1001, 64).
		MustStoreUInt(0, 32*4)

	if i.flags&blockInfoFlagGenSoftware != 0 {
		b.MustStoreUInt(0xc4, 8).MustStoreUInt(19, 32).MustStoreUInt(0, 64)
	}

	leaf := BeginCell().MustStoreUInt(uint64(i.seqno), 32).EndCell()
	if i.notMaster {
		b.MustStoreRef(leaf)
	}
	b.MustStoreRef(leaf)
	if i.vertSeqnoIncr {
		b.MustStoreRef(leaf)
	}
	return b.EndCell()
}

func testBlockRoot(info, valueFlow, update, extra *Cell) *Cell {
	return BeginCell().
		MustStoreUInt(blockMagic, 32).
		MustStoreInt(-239, 32).
		MustStoreRef(info).
		MustStoreRef(valueFlow).
		MustStoreRef(update).
		MustStoreRef(extra).
		EndCell()
}

func testTinyBlock(info testBlockInfo) *Cell {
	leaf := func(v uint64) *Cell {
		return BeginCell().MustStoreUInt(v, 64).EndCell()
	}
	return testBlockRoot(info.cell(), leaf(1), leaf(2), leaf(3))
}

type blockRootCase struct {
	name  string
	root  *Cell
	valid bool
	mode  int
}

// blockRootCases is the acceptance boundary of BlockBOCOptions. The opt-in
// oracle test feeds the same roots to the reference block::serialize_block.
func blockRootCases(tb testing.TB) []blockRootCase {
	tb.Helper()

	good := testBlockInfo{seqno: 5}
	tiny := testTinyBlock(good)
	leaf := BeginCell().MustStoreUInt(7, 64).EndCell()

	withInfo := func(mutate func(b *Builder)) *Cell {
		b := BeginCell()
		mutate(b)
		return testBlockRoot(b.EndCell(), leaf, leaf, leaf)
	}

	infoBody := good.cell()
	infoBits := func(extraBits uint, refs int) *Cell {
		return withInfo(func(b *Builder) {
			b.MustStoreSlice(infoBody.data, uint(infoBody.bitsSz))
			if extraBits > 0 {
				b.MustStoreUInt(0, extraBits)
			}
			for i := 0; i < refs; i++ {
				b.MustStoreRef(leaf)
			}
		})
	}

	prunedInfo, err := CreatePrunedBranch(infoBody, 1, 0)
	if err != nil {
		tb.Fatal(err)
	}

	proof, err := CreateMerkleProof(tiny)
	if err != nil {
		tb.Fatal(err)
	}

	prunedRoot, err := CreatePrunedBranch(tiny, 1, 0)
	if err != nil {
		tb.Fatal(err)
	}

	library := BeginCell().MustStoreUInt(uint64(LibraryCellType), 8).MustStoreSlice(tiny.Hash(), 256)
	libraryCell, err := finalizeCellFromBuilder(library, true)
	if err != nil {
		tb.Fatal(err)
	}

	cases := []blockRootCase{
		{name: "flags0", root: tiny, valid: true, mode: 31},
		{name: "flags1", root: testTinyBlock(testBlockInfo{flags: 1, seqno: 1}), valid: true, mode: 31},
		{name: "flags2", root: testTinyBlock(testBlockInfo{flags: 2, seqno: 1}), valid: true, mode: 23},
		{name: "flags3", root: testTinyBlock(testBlockInfo{flags: 3, seqno: 1}), valid: true, mode: 23},
		{name: "flags2_not_master", root: testTinyBlock(testBlockInfo{flags: 2, seqno: 9, notMaster: true}), valid: true, mode: 23},
		{name: "flags3_vert_incr", root: testTinyBlock(testBlockInfo{flags: 3, seqno: 9, notMaster: true, vertSeqnoIncr: true, vertSeqno: 1}), valid: true, mode: 23},
		{name: "vert_seqno_without_incr", root: testTinyBlock(testBlockInfo{seqno: 9, vertSeqno: 4}), valid: true, mode: 31},
		{name: "max_seqno", root: testTinyBlock(testBlockInfo{flags: 2, seqno: ^uint32(0), vertSeqno: ^uint32(0), vertSeqnoIncr: true}), valid: true, mode: 23},

		{name: "flags4", root: testTinyBlock(testBlockInfo{flags: 4, seqno: 1})},
		{name: "flags6", root: testTinyBlock(testBlockInfo{flags: 6, seqno: 1})},
		{name: "flags255", root: testTinyBlock(testBlockInfo{flags: 255, seqno: 1})},
		{name: "seqno0", root: testTinyBlock(testBlockInfo{flags: 2})},
		{name: "vert_incr_with_zero_vert_seqno", root: testTinyBlock(testBlockInfo{flags: 2, seqno: 1, vertSeqnoIncr: true})},
		{name: "info_extra_bit", root: infoBits(1, 1)},
		{name: "info_gen_software_without_flag", root: infoBits(blockInfoGenSoftwareBits, 1)},
		{name: "info_no_refs", root: infoBits(0, 0)},
		{name: "info_extra_ref", root: infoBits(0, 2)},
		{name: "info_short", root: withInfo(func(b *Builder) {
			b.MustStoreSlice(infoBody.data, uint(infoBody.bitsSz)-1).MustStoreRef(leaf)
		})},
		{name: "info_tag_only", root: withInfo(func(b *Builder) { b.MustStoreUInt(blockInfoMagic, 32) })},
		{name: "info_empty", root: withInfo(func(b *Builder) {})},
		{name: "info_wrong_tag", root: rebuildBlockWithInfo(tb, tiny, func(info []byte) { info[3] ^= 1 })},
		{name: "info_pruned", root: testBlockRoot(prunedInfo, leaf, leaf, leaf)},
		{name: "info_library", root: testBlockRoot(libraryCell, leaf, leaf, leaf)},

		{name: "root_wrong_tag", root: BeginCell().MustStoreUInt(blockMagic+1, 32).MustStoreInt(-239, 32).
			MustStoreRef(infoBody).MustStoreRef(leaf).MustStoreRef(leaf).MustStoreRef(leaf).EndCell()},
		{name: "root_three_refs", root: BeginCell().MustStoreUInt(blockMagic, 32).MustStoreInt(-239, 32).
			MustStoreRef(infoBody).MustStoreRef(leaf).MustStoreRef(leaf).EndCell()},
		{name: "root_extra_bit", root: BeginCell().MustStoreUInt(blockMagic, 32).MustStoreInt(-239, 32).MustStoreUInt(0, 1).
			MustStoreRef(infoBody).MustStoreRef(leaf).MustStoreRef(leaf).MustStoreRef(leaf).EndCell()},
		{name: "root_short", root: BeginCell().MustStoreUInt(blockMagic, 32).
			MustStoreRef(infoBody).MustStoreRef(leaf).MustStoreRef(leaf).MustStoreRef(leaf).EndCell()},
		{name: "root_empty", root: BeginCell().EndCell()},
		{name: "root_is_info", root: infoBody},
		{name: "root_merkle_proof", root: proof},
		{name: "root_pruned", root: prunedRoot},
		{name: "root_library", root: libraryCell},
	}
	return cases
}

func TestBlockBOCOptions_AcceptanceBoundary(t *testing.T) {
	for _, c := range blockRootCases(t) {
		t.Run(c.name, func(t *testing.T) {
			opts, err := BlockBOCOptions(c.root)
			_, bocErr := ToBlockBOC(c.root, 0)
			_, hashErr := ComputeFileHash(c.root)

			if !c.valid {
				for what, got := range map[string]error{"BlockBOCOptions": err, "ToBlockBOC": bocErr, "ComputeFileHash": hashErr} {
					if !errors.Is(got, ErrNotBlock) {
						t.Fatalf("%s: got %v, want ErrNotBlock", what, got)
					}
				}
				if opts != (BOCSerializeOptions{}) {
					t.Fatalf("options returned with an error: %+v", opts)
				}
				return
			}

			if err != nil || bocErr != nil || hashErr != nil {
				t.Fatalf("valid block rejected: %v / %v / %v", err, bocErr, hashErr)
			}
			if opts != blockOptionsForMode(t, c.mode) {
				t.Fatalf("options %+v, want mode %d", opts, c.mode)
			}
		})
	}
}

// A file hash that silently assumes inline hashes is the bug this API exists
// to prevent: for a flag-2 block the mode-31 bytes are a different file.
func TestComputeFileHash_FollowsBlockFlag(t *testing.T) {
	c := blockBOCModeCaseByName(t, "block_synth_random_extra_0")
	root, mode23, mode31 := c.load(t)
	if bytes.Equal(mode23, mode31) {
		t.Fatal("fixture does not tell the modes apart")
	}

	for _, block := range []struct {
		root  *Cell
		opts  BOCSerializeOptions
		other BOCSerializeOptions
	}{
		{root: root, opts: blockMode23Options(), other: blockMode31Options()},
		{root: flipBlockMode23Flag(t, root), opts: blockMode31Options(), other: blockMode23Options()},
	} {
		got, err := ComputeFileHash(block.root)
		if err != nil {
			t.Fatal(err)
		}
		if want := sha256.Sum256(block.root.ToBOCWithOptions(block.opts)); got != want {
			t.Fatalf("file hash %x, want %x", got, want)
		}
		if wrong := sha256.Sum256(block.root.ToBOCWithOptions(block.other)); got == wrong {
			t.Fatal("file hash does not depend on the block flag")
		}
	}
}

func TestBlockBOCOptions_NoAllocs(t *testing.T) {
	root, _, _ := blockBOCModeCaseByName(t, "block_mainnet_mc_58508098").load(t)

	allocs := testing.AllocsPerRun(100, func() {
		if _, err := BlockBOCOptions(root); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("BlockBOCOptions allocates %v times", allocs)
	}
}

func TestBlockBOCOptions_LazyAndVirtualizedRoots(t *testing.T) {
	c := blockBOCModeCaseByName(t, "block_synth_random_extra_1")
	root, mode23, _ := c.load(t)

	t.Run("lazy", func(t *testing.T) {
		lazy, err := FromBOCWithOptions(mode23, BOCParseOptions{Lazy: true, DisableLazyCache: true})
		if err != nil {
			t.Fatal(err)
		}
		if !lazy.refs[0].IsLazy() {
			t.Fatal("fixture does not exercise a lazy info cell")
		}
		requireBlockOptions(t, lazy, c.SerializeBlockMode)
	})

	t.Run("virtualized", func(t *testing.T) {
		// A block proof keeps the info and prunes the rest. Its unwrapped root
		// still says which mode the block file has, but it is not the block:
		// serializing it must fail instead of producing some other file.
		pruned := make([]*Cell, 4)
		pruned[0] = root.refs[0]
		for i := 1; i < 4; i++ {
			var err error
			if pruned[i], err = CreatePrunedBranch(root.refs[i], 1, 0); err != nil {
				t.Fatal(err)
			}
		}

		body, err := root.RebuildWithRefs(pruned)
		if err != nil {
			t.Fatal(err)
		}
		proof, err := CreateMerkleProof(body)
		if err != nil {
			t.Fatal(err)
		}

		virt, err := UnwrapProofVirtualized(proof, root.Hash())
		if err != nil {
			t.Fatal(err)
		}
		if !virt.IsVirtualized() {
			t.Fatal("proof root is not virtualized")
		}
		requireBlockOptions(t, virt, c.SerializeBlockMode)

		if _, err = ToBlockBOC(virt, 0); !errors.Is(err, ErrVirtualizedCell) {
			t.Fatalf("ToBlockBOC over a virtualized root: %v", err)
		}
		if _, err = ComputeFileHash(virt); !errors.Is(err, ErrVirtualizedCell) {
			t.Fatalf("ComputeFileHash over a virtualized root: %v", err)
		}
	})
}

// randomBlockTree builds a tree with shared subtrees, cells of every size and
// multi-hash cells (under nested Merkle proofs), so that weights, cache bits
// and hash counts all vary between cases.
func randomBlockTree(tb testing.TB, rnd *rand.Rand, cells int) *Cell {
	tb.Helper()

	pool := make([]*Cell, 0, cells)
	for len(pool) < cells {
		b := BeginCell()

		bits := uint(rnd.Intn(1024))
		if rnd.Intn(4) == 0 {
			bits = uint(rnd.Intn(16))
		}
		data := make([]byte, (bits+7)/8)
		rnd.Read(data)
		b.MustStoreSlice(data, bits)

		refs := 0
		if len(pool) > 0 {
			refs = rnd.Intn(5)
		}
		for i := 0; i < refs; i++ {
			// Mostly recent cells: deep, heavy subtrees with some sharing.
			idx := len(pool) - 1 - rnd.Intn(min(len(pool), 6))
			if rnd.Intn(8) == 0 {
				idx = rnd.Intn(len(pool))
			}
			b.MustStoreRef(pool[idx])
		}

		c := b.EndCell()
		if c.Level() == 0 && c.refsCount() > 0 && rnd.Intn(12) == 0 {
			// Prune one child and seal the result in a proof cell: the cell
			// under it has two hashes, the proof cell is level 0 again.
			pruned, err := CreatePrunedBranch(c.refs[0], 1, 0)
			if err != nil {
				tb.Fatal(err)
			}

			refs := append([]*Cell{pruned}, c.refs[1:c.refsCount()]...)
			body, err := c.RebuildWithRefs(refs)
			if err != nil {
				tb.Fatal(err)
			}
			if c, err = CreateMerkleProof(body); err != nil {
				tb.Fatal(err)
			}
		}
		if c.Level() != 0 {
			continue
		}
		pool = append(pool, c)
	}

	top := BeginCell().MustStoreUInt(rnd.Uint64(), 64)
	for i := 0; i < 4 && i < len(pool); i++ {
		top.MustStoreRef(pool[len(pool)-1-i])
	}
	return top.EndCell()
}

func randomBlockRoot(tb testing.TB, rnd *rand.Rand, flags byte) *Cell {
	tb.Helper()

	info := testBlockInfo{
		flags:     flags,
		notMaster: rnd.Intn(2) == 0,
		seqno:     1 + rnd.Uint32()%1000000,
	}
	if rnd.Intn(4) == 0 {
		info.vertSeqnoIncr = true
		info.vertSeqno = 1 + rnd.Uint32()%8
	}

	shared := randomBlockTree(tb, rnd, 1+rnd.Intn(40))
	part := func(maxCells int) *Cell {
		tree := randomBlockTree(tb, rnd, 1+rnd.Intn(maxCells))
		if rnd.Intn(3) == 0 {
			return BeginCell().MustStoreUInt(rnd.Uint64(), 64).MustStoreRef(tree).MustStoreRef(shared).EndCell()
		}
		return tree
	}

	sizes := []int{4, 60, 600, 4000}
	return testBlockRoot(info.cell(), part(sizes[rnd.Intn(len(sizes))]), part(sizes[rnd.Intn(len(sizes))]), part(sizes[rnd.Intn(len(sizes))]))
}

// The serializer has to agree with itself across every entry point on blocks
// it has never seen, in both modes. The reference-bytes side of the same
// corpus is TestBlockBOCMode_ReferenceOracle.
func TestBlockBOCMode_RandomBlocks(t *testing.T) {
	rnd := rand.New(rand.NewSource(0x23))

	for i := 0; i < 60; i++ {
		flags := byte(i % 4)
		root := randomBlockRoot(t, rnd, flags)

		wantMode := 31
		if flags&2 != 0 {
			wantMode = 23
		}
		opts := requireBlockOptions(t, root, wantMode)

		canonical, err := ToBlockBOC(root, 0)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(canonical, root.ToBOCWithOptions(opts)) {
			t.Fatalf("case %d: ToBlockBOC differs from its own options", i)
		}

		fileHash, err := ComputeFileHash(root)
		if err != nil {
			t.Fatal(err)
		}
		if fileHash != sha256.Sum256(canonical) {
			t.Fatalf("case %d: streamed file hash differs from the bytes", i)
		}

		mode23 := root.ToBOCWithOptions(blockMode23Options())
		mode31 := root.ToBOCWithOptions(blockMode31Options())
		if mode23[4] != mode31[4] {
			t.Fatalf("case %d: modes differ in the header flags byte", i)
		}

		for _, data := range [][]byte{mode23, mode31, root.ToBOC()} {
			gotRoot, gotBOC, err := ReserializeBlockBOC(data)
			if err != nil {
				t.Fatal(err)
			}
			if gotRoot.HashKey() != root.HashKey() || !bytes.Equal(gotBOC, canonical) {
				t.Fatalf("case %d: ReserializeBlockBOC is not canonical", i)
			}
		}

		for _, algo := range []CompressionAlgorithm{CompressionBaselineLZ4, CompressionImprovedStructureLZ4} {
			compressed, err := CompressBOC([]*Cell{root}, algo, nil)
			if err != nil {
				t.Fatal(err)
			}

			gotRoot, gotBOC, err := DecompressBlockBOC(compressed, len(mode31)+4096, nil)
			if err != nil {
				t.Fatal(err)
			}
			if gotRoot.HashKey() != root.HashKey() || !bytes.Equal(gotBOC, canonical) {
				t.Fatalf("case %d: DecompressBlockBOC %d is not canonical", i, algo)
			}
		}
	}
}

// TestBlockBOCMode_ReferenceOracle compares with the reference node directly.
// Point TONUTILS_CPP_MU_ORACLE at a mu-oracle binary (built from the C++ node,
// subcommand block-serialize) to run it.
func TestBlockBOCMode_ReferenceOracle(t *testing.T) {
	oracle := os.Getenv("TONUTILS_CPP_MU_ORACLE")
	if oracle == "" {
		t.Skip("TONUTILS_CPP_MU_ORACLE is not set")
	}

	dir := t.TempDir()
	input := filepath.Join(dir, "in.boc")
	output := filepath.Join(dir, "out.boc")

	// run returns the oracle's verdict line and, on OK, the bytes it wrote.
	run := func(t *testing.T, root *Cell, args ...string) (string, []byte) {
		t.Helper()

		// The input encoding must not matter: feed the plain CRC-only form.
		if err := os.WriteFile(input, root.ToBOCWithOptions(BOCSerializeOptions{WithCRC32C: true}), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(output)

		cmd := exec.Command(oracle, append(append([]string{"block-serialize"}, args...), "--out="+output, input)...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("oracle failed: %v (%s)", err, out)
		}

		line := strings.TrimSpace(string(out))
		if !strings.HasPrefix(line, "OK ") {
			return line, nil
		}

		data, err := os.ReadFile(output)
		if err != nil {
			t.Fatal(err)
		}
		return line, data
	}

	requireSame := func(t *testing.T, what string, root *Cell, got []byte, args ...string) {
		t.Helper()

		line, want := run(t, root, args...)
		if want == nil {
			t.Fatalf("%s: oracle rejected the block: %s", what, line)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: %d bytes differ from the %d reference bytes (%s)", what, len(got), len(want), line)
		}

		sum := sha256.Sum256(got)
		if !strings.Contains(line, "file_hash="+hex.EncodeToString(sum[:])) || !strings.Contains(line, "root_hash="+hex.EncodeToString(root.Hash())) {
			t.Fatalf("%s: oracle reports other hashes: %s", what, line)
		}
	}

	t.Run("boundary", func(t *testing.T) {
		for _, c := range blockRootCases(t) {
			t.Run(c.name, func(t *testing.T) {
				line, want := run(t, c.root)
				if !c.valid {
					if line != "ERR failed to unpack block" {
						t.Fatalf("oracle accepted a root BlockBOCOptions rejects: %s", line)
					}
					return
				}

				if !strings.Contains(line, fmt.Sprintf("mode=%d ", c.mode)) {
					t.Fatalf("oracle chose another mode: %s", line)
				}

				got, err := ToBlockBOC(c.root, 0)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("bytes differ from the reference (%s)", line)
				}
			})
		}
	})

	t.Run("random", func(t *testing.T) {
		rnd := rand.New(rand.NewSource(0x2331))

		for i := 0; i < 200; i++ {
			root := randomBlockRoot(t, rnd, byte(i%4))

			canonical, err := ToBlockBOC(root, 0)
			if err != nil {
				t.Fatal(err)
			}
			requireSame(t, fmt.Sprintf("case %d by flag", i), root, canonical)
			requireSame(t, fmt.Sprintf("case %d mode 23", i), root, root.ToBOCWithOptions(blockMode23Options()), "--mode=23")
			requireSame(t, fmt.Sprintf("case %d mode 31", i), root, root.ToBOCWithOptions(blockMode31Options()), "--mode=31")

			fileHash, err := ComputeFileHash(root)
			if err != nil {
				t.Fatal(err)
			}
			if fileHash != sha256.Sum256(canonical) {
				t.Fatalf("case %d: streamed file hash differs", i)
			}
		}
	})

	t.Run("fixtures", func(t *testing.T) {
		for _, c := range loadBlockBOCModeCases(t) {
			root, _, _ := c.load(t)
			for _, block := range []*Cell{root, flipBlockMode23Flag(t, root)} {
				canonical, err := ToBlockBOC(block, c.Cells)
				if err != nil {
					t.Fatal(err)
				}
				requireSame(t, c.Name, block, canonical)
			}
		}
	})
}
