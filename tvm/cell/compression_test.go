package cell

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"
)

func loadReferenceFixtureRoot(tb testing.TB) (*Cell, []byte) {
	tb.Helper()

	fixture := loadBOCReferenceFixture(tb)
	rawBOC, err := base64.StdEncoding.DecodeString(fixture.RawBOCBase64)
	if err != nil {
		tb.Fatalf("failed to decode raw boc: %v", err)
	}

	root, err := FromBOC(rawBOC)
	if err != nil {
		tb.Fatalf("failed to parse raw boc: %v", err)
	}
	return root, root.ToBOCWithOptions(mode31Options())
}

func mode31Options() BOCSerializeOptions {
	return BOCSerializeOptions{
		WithCRC32C:    true,
		WithIndex:     true,
		WithCacheBits: true,
		WithTopHash:   true,
		WithIntHashes: true,
	}
}

func mustMerkleUpdateCell(tb testing.TB, left, right *Cell) *Cell {
	tb.Helper()

	builder := BeginCell().
		MustStoreUInt(uint64(MerkleUpdateCellType), 8).
		MustStoreSlice(left.getHash(0), hashSize*8).
		MustStoreSlice(right.getHash(0), hashSize*8).
		MustStoreUInt(uint64(left.getDepth(0)), depthSize*8).
		MustStoreUInt(uint64(right.getDepth(0)), depthSize*8).
		MustStoreRef(left).
		MustStoreRef(right)

	cell, err := finalizeCellFromBuilder(builder, true)
	if err != nil {
		tb.Fatalf("failed to build merkle update cell: %v", err)
	}
	return cell
}

func buildStateAwareCompressionFixture(tb testing.TB) (*Cell, *Cell, []byte) {
	tb.Helper()

	leftLeaf := BeginCell().MustStoreUInt(0x1234, 16).EndCell()
	left := BeginCell().MustStoreUInt(0x11, 8).MustStoreRef(leftLeaf).EndCell()

	rightLeaf := BeginCell().MustStoreUInt(0x5678, 16).EndCell()
	right := BeginCell().MustStoreUInt(0x22, 8).MustStoreRef(rightLeaf).EndCell()

	mu := mustMerkleUpdateCell(tb, left, right)
	first := BeginCell().MustStoreUInt(0xA1, 8).EndCell()
	second := BeginCell().MustStoreUInt(0xB2, 8).EndCell()
	root := BeginCell().
		MustStoreUInt(0xCC, 8).
		MustStoreRef(first).
		MustStoreRef(second).
		MustStoreRef(mu).
		EndCell()

	return root, left, root.ToBOCWithOptions(mode31Options())
}

// Build a compressed payload without its algorithm byte for low-level tests.
func compressWithSizeHeader(data []byte) ([]byte, error) {
	var s compressionScratch
	packet, err := s.packet(data, CompressionImprovedStructureLZ4)
	if err != nil {
		return nil, err
	}
	return packet[1:], nil
}

func decompressWithSizeHeader(compressed []byte, maxSize int) ([]byte, error) {
	var work decompressionScratch
	return work.decompressWithSizeHeader(compressed, maxSize)
}

func TestDecompressWithSizeHeaderRequiresExactSize(t *testing.T) {
	payload := bytes.Repeat([]byte{0xAB, 0xCD, 0xEF, 0x01}, 64)
	compressed, err := compressWithSizeHeader(payload)
	if err != nil {
		t.Fatalf("failed to compress payload: %v", err)
	}

	out, err := decompressWithSizeHeader(compressed, len(payload)*2)
	if err != nil {
		t.Fatalf("exact-size decompression failed: %v", err)
	}
	if !bytes.Equal(out, payload) {
		t.Fatal("decompressed payload mismatch")
	}

	// A header smaller than the actual block must fail as well: accepting a
	// truncated destination would diverge from the reference exact-size check.
	deflated := append([]byte(nil), compressed...)
	binary.BigEndian.PutUint32(deflated, uint32(len(payload)-1))
	if _, err = decompressWithSizeHeader(deflated, len(payload)*2); err == nil {
		t.Fatal("expected declared size smaller than actual to fail")
	}

	// declared size larger than the actual decompressed size must fail, like
	// the reference "decompressed size mismatch" check
	inflated := append([]byte(nil), compressed...)
	binary.BigEndian.PutUint32(inflated, uint32(len(payload)+1))
	if _, err = decompressWithSizeHeader(inflated, len(payload)*2); err == nil {
		t.Fatal("expected declared size larger than actual to fail")
	}

	// declared size above the allocation limit must fail before decompression
	if _, err = decompressWithSizeHeader(compressed, len(payload)-1); err == nil {
		t.Fatal("expected declared size above the limit to fail")
	}
}

func TestDecompressBOCRejectsInflatedSizeHeader(t *testing.T) {
	root := BeginCell().MustStoreUInt(0xAABB, 16).EndCell()
	compressed, err := CompressBOC([]*Cell{root}, CompressionImprovedStructureLZ4, nil)
	if err != nil {
		t.Fatalf("failed to compress boc: %v", err)
	}

	if _, err = DecompressBOC(compressed, 1<<20, nil); err != nil {
		t.Fatalf("untampered decompression failed: %v", err)
	}

	// data[0] is the algorithm byte, the size header follows it
	tampered := append([]byte(nil), compressed...)
	declared := binary.BigEndian.Uint32(tampered[1 : 1+kDecompressedSizeBytes])
	binary.BigEndian.PutUint32(tampered[1:], declared+1)

	if _, err = DecompressBOC(tampered, 1<<20, nil); err == nil {
		t.Fatal("expected inflated declared size to fail decompression")
	}
}

func TestCompressedBOCNonZeroLevelRoots(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(0x1234, 16).EndCell()
	source := BeginCell().MustStoreRef(leaf).EndCell()
	pruned, err := CreatePrunedBranch(source, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	parent := BeginCell().MustStoreUInt(0x55, 8).MustStoreRef(pruned).EndCell()
	roots := []*Cell{pruned, parent}

	for _, tc := range []struct {
		name      string
		algo      CompressionAlgorithm
		reference string
	}{
		// Generated by TON C++ 2fc0ce583a4e9a1d4c6ab9731672cc5d8d6d590d.
		{name: "baseline", algo: CompressionBaselineLZ4, reference: "AAAAADrwK7XunHJBAQICACoBACECVQEoSAEBvO5SykhXQU/ibZWlmCOyTTH/e8aXYhAuLkFiVmD+zsQAAXAKJ/4="},
		{name: "improved", algo: CompressionImprovedStructureLZ4, reference: "AQAAADeSAAAAAgAAAAEAAQDwGQIBiCCAVbzuUspIV0FP4m2VpZgjsk0x/3vGl2IQLi5BYlZg/s7EAAE="},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reference, err := base64.StdEncoding.DecodeString(tc.reference)
			if err != nil {
				t.Fatal(err)
			}
			compressed, err := CompressBOC(roots, tc.algo, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, input := range []struct {
				name string
				data []byte
			}{{name: "reference", data: reference}, {name: "roundtrip", data: compressed}} {
				t.Run(input.name, func(t *testing.T) {
					decoded, err := DecompressBOC(input.data, 1<<20, nil)
					if err != nil {
						t.Fatal(err)
					}
					if len(decoded) != len(roots) {
						t.Fatalf("decoded %d roots, want %d", len(decoded), len(roots))
					}
					for i, want := range roots {
						if decoded[i].Level() != 1 || !bytes.Equal(decoded[i].ToBOC(), want.ToBOC()) {
							t.Fatalf("root %d changed its level, hashes or contents", i)
						}
					}
				})
			}
		})
	}
}

func TestExtractBalanceFromDepthBalanceCellAcceptsEmptyExtraDict(t *testing.T) {
	grams := big.NewInt(123456789)
	left := BeginCell().MustStoreUInt(1, 1).EndCell()
	right := BeginCell().MustStoreUInt(0, 1).EndCell()
	depthBalance := BeginCell().
		MustStoreUInt(0, 7).
		MustStoreBigCoins(grams).
		MustStoreDict(nil).
		MustStoreRef(left).
		MustStoreRef(right).
		EndCell()

	var scratch balanceDiffScratch
	var got big.Int
	if !scratch.extractBalance(depthBalance, &got) {
		t.Fatal("failed to extract grams from depth-balance cell with empty extra currencies")
	}
	if got.Cmp(grams) != 0 {
		t.Fatalf("unexpected grams, got %s want %s", &got, grams)
	}
}

func mustDepthBalanceCell(tb testing.TB, grams int64, refs ...*Cell) *Cell {
	tb.Helper()

	b := BeginCell().
		MustStoreUInt(0, 7).
		MustStoreBigCoins(big.NewInt(grams)).
		MustStoreDict(nil)
	for _, ref := range refs {
		b.MustStoreRef(ref)
	}
	return b.EndCell()
}

func depthBalanceNodeCount(t *testing.T, compressed []byte) int {
	t.Helper()
	// Inspect the metadata header to prove that the fixture reaches the compact
	// depth-balance representation instead of merely round-tripping ordinary
	// cells through the same codec.
	serialized, err := decompressWithSizeHeader(compressed[1:], 1<<20)
	if err != nil {
		t.Fatalf("failed to inspect compressed fixture: %v", err)
	}
	reader := newBitReader(serialized)
	rootCount, err := reader.ReadUint(32)
	if err != nil {
		t.Fatal(err)
	}
	for range rootCount {
		if _, err = reader.ReadUint(32); err != nil {
			t.Fatal(err)
		}
	}
	nodeCount, err := reader.ReadUint(32)
	if err != nil {
		t.Fatal(err)
	}
	depthBalanceNodes := 0
	for range nodeCount {
		cellType, err := reader.ReadUint(4)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = reader.ReadUint(4); err != nil {
			t.Fatal(err)
		}

		if cellType == 9 {
			depthBalanceNodes++
			continue
		}
		if cellType > 1 {
			continue
		}
		if _, err = reader.ReadUint(8); err != nil {
			t.Fatal(err)
		}
	}
	return depthBalanceNodes
}

func TestCompressBOC_ImprovedStructureLZ4WithState_DepthBalanceRoundTrip(t *testing.T) {
	oldLeft := mustDepthBalanceCell(t, 10)
	oldRight := mustDepthBalanceCell(t, 20)
	oldState := mustDepthBalanceCell(t, 30, oldLeft, oldRight)

	newLeft := mustDepthBalanceCell(t, 14)
	newRight := mustDepthBalanceCell(t, 26)
	newState := mustDepthBalanceCell(t, 40, newLeft, newRight)

	mu := mustMerkleUpdateCell(t, oldState, newState)
	root := BeginCell().
		MustStoreRef(BeginCell().MustStoreUInt(1, 1).EndCell()).
		MustStoreRef(BeginCell().MustStoreUInt(0, 1).EndCell()).
		MustStoreRef(mu).
		EndCell()
	wantBOC := root.ToBOCWithOptions(mode31Options())

	compressed, err := CompressBOC([]*Cell{root}, CompressionImprovedStructureLZ4WithState, oldState)
	if err != nil {
		t.Fatalf("failed to compress depth-balance fixture: %v", err)
	}

	if depthBalanceNodeCount(t, compressed) == 0 {
		t.Fatal("fixture produced no compact depth-balance node")
	}

	roots, err := DecompressBOC(compressed, len(wantBOC)+4096, oldState)
	if err != nil {
		t.Fatalf("failed to decompress depth-balance fixture: %v", err)
	}
	if len(roots) != 1 {
		t.Fatalf("unexpected roots count: %d", len(roots))
	}
	if roots[0].HashKey() != root.HashKey() {
		t.Fatal("depth-balance reconstruction changed the root hash")
	}
	if got := roots[0].ToBOCWithOptions(mode31Options()); !bytes.Equal(got, wantBOC) {
		t.Fatal("depth-balance reconstruction changed the boc")
	}
}

func TestCompressBOC_BaselineLZ4_RoundTripReferenceFixture(t *testing.T) {
	root, rawBOC := loadReferenceFixtureRoot(t)

	compressed, err := CompressBOC([]*Cell{root}, CompressionBaselineLZ4, nil)
	if err != nil {
		t.Fatalf("failed to compress boc: %v", err)
	}

	needState, err := NeedStateForDecompression(compressed)
	if err != nil {
		t.Fatalf("failed to detect decompression requirements: %v", err)
	}
	if needState {
		t.Fatal("baseline compression unexpectedly requires state")
	}

	roots, err := DecompressBOC(compressed, 1<<20, nil)
	if err != nil {
		t.Fatalf("failed to decompress boc: %v", err)
	}
	if len(roots) != 1 {
		t.Fatalf("unexpected roots count, got %d want 1", len(roots))
	}

	if got := roots[0].ToBOCWithOptions(mode31Options()); !bytes.Equal(got, rawBOC) {
		t.Fatal("baseline compression roundtrip changed the reference boc")
	}
}

func TestCompressBOC_ImprovedStructureLZ4_RoundTripReferenceFixture(t *testing.T) {
	root, rawBOC := loadReferenceFixtureRoot(t)

	compressed, err := CompressBOC([]*Cell{root}, CompressionImprovedStructureLZ4, nil)
	if err != nil {
		t.Fatalf("failed to compress boc: %v", err)
	}

	needState, err := NeedStateForDecompression(compressed)
	if err != nil {
		t.Fatalf("failed to detect decompression requirements: %v", err)
	}
	if needState {
		t.Fatal("improved compression without state unexpectedly requires state")
	}

	roots, err := DecompressBOC(compressed, 1<<20, nil)
	if err != nil {
		t.Fatalf("failed to decompress boc: %v", err)
	}
	if len(roots) != 1 {
		t.Fatalf("unexpected roots count, got %d want 1", len(roots))
	}

	if got := roots[0].ToBOCWithOptions(mode31Options()); !bytes.Equal(got, rawBOC) {
		t.Fatal("improved compression roundtrip changed the reference boc")
	}
}

func TestCompressBOC_ImprovedStructureLZ4WithState_RoundTrip(t *testing.T) {
	root, left, wantBOC := buildStateAwareCompressionFixture(t)

	compressed, err := CompressBOC([]*Cell{root}, CompressionImprovedStructureLZ4WithState, left)
	if err != nil {
		t.Fatalf("failed to compress boc with state: %v", err)
	}

	needState, err := NeedStateForDecompression(compressed)
	if err != nil {
		t.Fatalf("failed to detect decompression requirements: %v", err)
	}
	if !needState {
		t.Fatal("state-aware compression unexpectedly does not require state")
	}

	if _, err = DecompressBOC(compressed, 1<<20, nil); err == nil {
		t.Fatal("expected decompression without state to fail")
	}

	roots, err := DecompressBOC(compressed, 1<<20, left)
	if err != nil {
		t.Fatalf("failed to decompress boc with state: %v", err)
	}
	if len(roots) != 1 {
		t.Fatalf("unexpected roots count, got %d want 1", len(roots))
	}

	if got := roots[0].ToBOCWithOptions(mode31Options()); !bytes.Equal(got, wantBOC) {
		t.Fatal("state-aware compression roundtrip changed the boc")
	}
}

func TestImprovedCompressionSharedBalanceEdges(t *testing.T) {
	tail := BeginCell().MustStoreUInt(0x77000003, 32).EndCell()
	for _, tc := range []struct {
		name                 string
		oldChildren          []int64
		oldParent, newParent int64
		elisions             int
	}{
		{"two equal edges keep explicit sum", []int64{0, 0}, 100, 105, 0},
		{"two equal edges reconstruct", []int64{0, 0}, 100, 110, 1},
		{"two distinct left cells keep explicit sum", []int64{0, 2}, 100, 105, 0},
		{"two distinct left cells reconstruct", []int64{0, 2}, 100, 108, 1},
		{"negative deltas across Grams byte boundary", []int64{10, 10}, 260, 250, 1},
		{"four edges", []int64{0, 0, 0, 0}, 100, 120, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shared := mustDepthBalanceCell(t, 5, tail)
			var oldRefs, newRefs []*Cell
			for _, grams := range tc.oldChildren {
				oldRefs = append(oldRefs, mustDepthBalanceCell(t, grams, tail))
				newRefs = append(newRefs, shared)
			}
			testImprovedBalanceUpdate(t, mustDepthBalanceCell(t, tc.oldParent, oldRefs...), mustDepthBalanceCell(t, tc.newParent, newRefs...), tc.elisions)
		})
	}
}

func TestImprovedCompressionPreservesNoncanonicalGrams(t *testing.T) {
	tail := BeginCell().MustStoreUInt(0x7700000c, 32).EndCell()
	parent := func(grams uint64, child *Cell) *Cell {
		// Two bytes for a one-byte amount: valid cell bits, which a
		// type-9 balance marker could not reconstruct byte for byte.
		return BeginCell().MustStoreUInt(0, 7).MustStoreUInt(2, 4).
			MustStoreUInt(grams, 16).MustStoreDict(nil).MustStoreRef(child).EndCell()
	}
	testImprovedBalanceUpdate(t, parent(100, mustDepthBalanceCell(t, 0, tail)), parent(105, mustDepthBalanceCell(t, 5, tail)), 0)
}

func testImprovedBalanceUpdate(t *testing.T, left, right *Cell, elisions int) {
	t.Helper()

	update, err := CreateMerkleUpdate(left, right)
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateMerkleUpdate(update); err != nil {
		t.Fatal(err)
	}
	applied, err := ApplyMerkleUpdate(left, update)
	if err != nil {
		t.Fatal(err)
	}
	if applied.HashKey() != right.HashKey() {
		t.Fatal("Merkle update changed the expected state")
	}

	first := BeginCell().MustStoreUInt(1, 32).EndCell()
	second := BeginCell().MustStoreUInt(2, 32).EndCell()
	block := BeginCell().MustStoreRef(first).MustStoreRef(second).MustStoreRef(update).EndCell()
	compressed, err := CompressBOC([]*Cell{block}, CompressionImprovedStructureLZ4, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := depthBalanceNodeCount(t, compressed); got != elisions {
		t.Fatalf("compact balances = %d, want %d", got, elisions)
	}
	roots, serialized, err := DecompressBOCSerialized(compressed, 1<<20, nil, mode31Options())
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 1 || roots[0].HashKey() != block.HashKey() || !bytes.Equal(serialized, block.ToBOCWithOptions(mode31Options())) {
		t.Fatal("compressed block changed canonical BOC")
	}
}

func TestImprovedCompressionCellLimit(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(7, 8).EndCell()
	root := BeginCell().MustStoreRef(leaf).MustStoreRef(leaf).EndCell()
	roots := []*Cell{root, root}
	if _, err := compressImprovedStructureLZ4(roots, false, 2, 0); err != nil {
		t.Fatalf("exact limit with shared references and roots: %v", err)
	}
	if _, err := compressImprovedStructureLZ4(roots, false, 1, 0); err == nil {
		t.Fatal("compressed more unique cells than allowed")
	}

	header := make([]byte, 12)
	binary.BigEndian.PutUint32(header, 1)
	binary.BigEndian.PutUint32(header[8:], maxImprovedStructureCells+1)
	payload, err := compressWithSizeHeader(header)
	if err != nil {
		t.Fatal(err)
	}
	wire := append([]byte{byte(CompressionImprovedStructureLZ4)}, payload...)
	oldLimit := MaxBOCCells
	t.Cleanup(func() { MaxBOCCells = oldLimit })
	for _, limit := range []int{2 * maxImprovedStructureCells, 0} {
		MaxBOCCells = limit
		if _, err := DecompressBOC(wire, 64, nil); err == nil || !strings.Contains(err.Error(), "too many nodes") {
			t.Fatalf("parser limit %d: expected improved format cell limit, got %v", limit, err)
		}
	}
	valid, err := CompressBOC(roots, CompressionImprovedStructureLZ4, nil)
	if err != nil {
		t.Fatal(err)
	}
	MaxBOCCells = 1
	if _, err := DecompressBOC(valid, 1024, nil); err == nil {
		t.Fatal("ignored smaller caller limit")
	}
}

// IndependentWireGoldens in TON tests records the structure before LZ4,
// allowing different valid choices of LZ4 block encoding.
func TestImprovedCompressionWireGoldens(t *testing.T) {
	empty := BeginCell().EndCell()
	shared := BeginCell().MustStoreRef(empty).MustStoreRef(empty).EndCell()
	for _, tc := range []struct {
		name  string
		roots []*Cell
		wire  string
	}{
		{"empty", []*Cell{empty}, "0000000100000000000000010080"},
		{"one bit", []*Cell{BeginCell().MustStoreUInt(1, 1).EndCell()}, "000000010000000000000001008180"},
		{"shared refs", []*Cell{shared}, "00000001000000000000000202800080c0"},
		{"duplicate roots", []*Cell{empty, empty}, "000000020000000000000000000000010080"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want, err := hex.DecodeString(tc.wire)
			if err != nil {
				t.Fatal(err)
			}
			for _, hint := range []int{-1, 0, 64} {
				wire, err := CompressBOCWithCellHint(tc.roots, CompressionImprovedStructureLZ4, nil, hint)
				if err != nil {
					t.Fatal(err)
				}
				data, err := decompressWithSizeHeader(wire[1:], 1024)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(data, want) {
					t.Fatalf("hint %d: got %x want %x", hint, data, want)
				}
			}
		})
	}
}

func TestImprovedCompressionLoadsLazyCells(t *testing.T) {
	tail := BeginCell().MustStoreUInt(7, 8).EndCell()
	child := mustDepthBalanceCell(t, 5, tail)
	left := mustDepthBalanceCell(t, 100, mustDepthBalanceCell(t, 0, tail), mustDepthBalanceCell(t, 2, tail))
	right := mustDepthBalanceCell(t, 108, child, child)
	update := mustMerkleUpdateCell(t, left, right)
	block := BeginCell().MustStoreRef(tail).MustStoreRef(child).MustStoreRef(update).EndCell()
	want, err := CompressBOC([]*Cell{block}, CompressionImprovedStructureLZ4, nil)
	if err != nil {
		t.Fatal(err)
	}

	loader := &testLazyLoader{cells: map[Hash]*Cell{}}
	var store func(*Cell)
	store = func(c *Cell) {
		key := c.HashKey()
		if _, ok := loader.cells[key]; ok {
			return
		}
		loader.cells[key] = cellWithLazyRefsFromCell(c, loader.LoadCell)
		for _, child := range c.rawRefs() {
			store(child)
		}
	}
	store(block)
	lazyBlock := mustCreateLazyPrunedRef(t, lazyRefFromCell(block), loader.LoadCell)
	got, err := CompressBOC([]*Cell{lazyBlock}, CompressionImprovedStructureLZ4, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("lazy source changed the compressed block")
	}
	if loader.calls != len(loader.cells) {
		t.Fatalf("loaded %d cells for %d unique cells", loader.calls, len(loader.cells))
	}

	unavailable := mustCreateLazyPrunedRef(t, lazyRefFromCell(tail))
	if _, err := CompressBOC([]*Cell{unavailable}, CompressionImprovedStructureLZ4, nil); err != ErrLazyLoaderNotSet {
		t.Fatalf("expected unavailable loader error, got %v", err)
	}
}
