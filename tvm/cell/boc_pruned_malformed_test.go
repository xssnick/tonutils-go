package cell

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// testPrunedBOC serializes a single pruned-branch cell as an unindexed BoC.
// descMask goes to the cell descriptor, bodyMask to the second body byte, and
// the body stores hashesCount hash/depth pairs copied from source level 0.
func testPrunedBOC(descMask, bodyMask byte, hashesCount int, source *Cell) []byte {
	body := []byte{byte(PrunedCellType), bodyMask}
	for i := 0; i < hashesCount; i++ {
		body = append(body, source.Hash(0)...)
	}
	for i := 0; i < hashesCount; i++ {
		body = binary.BigEndian.AppendUint16(body, source.Depth(0))
	}

	cellBytes := append([]byte{0b1000 | descMask<<5, byte(len(body) * 2)}, body...)
	boc := []byte{
		0xB5, 0xEE, 0x9C, 0x72,
		0x01,             // no index, no crc, 1-byte cell refs
		0x01,             // 1-byte offsets
		0x01, 0x01, 0x00, // cells, roots, absent
		byte(len(cellBytes)),
		0x00, // root index
	}
	return append(boc, cellBytes...)
}

type testBOCLoader struct {
	name string
	load func(boc []byte) (Hash, error)
}

func testPrunedBOCLoaders() []testBOCLoader {
	view := func(opts BOCViewOptions) func([]byte) (Hash, error) {
		return func(boc []byte) (Hash, error) {
			v, err := OpenBOCView(bytes.NewReader(boc), int64(len(boc)), opts)
			if err != nil {
				return Hash{}, err
			}
			meta, err := v.CellMeta(v.Roots()[0])
			if err != nil {
				return Hash{}, err
			}
			return meta.Hash, nil
		}
	}
	parsed := func(opts BOCParseOptions) func([]byte) (Hash, error) {
		return func(boc []byte) (Hash, error) {
			root, err := FromBOCWithOptions(boc, opts)
			if err != nil {
				return Hash{}, err
			}
			return root.HashKey(), nil
		}
	}

	return []testBOCLoader{
		{name: "view", load: view(BOCViewOptions{BuildIndex: true, ValidateCRC: true})},
		{name: "view-trusted", load: view(BOCViewOptions{BuildIndex: true, TrustedHashes: true})},
		{name: "lazy", load: parsed(BOCParseOptions{Lazy: true, AllowNonZeroLevelRoot: true})},
		{name: "lazy-trusted", load: parsed(BOCParseOptions{Lazy: true, TrustedHashes: true, AllowNonZeroLevelRoot: true})},
		{name: "eager", load: parsed(BOCParseOptions{AllowNonZeroLevelRoot: true})},
	}
}

func TestBOCLoadersRejectMalformedPrunedBranch(t *testing.T) {
	source := testBOCViewCellTree()
	pruned, err := CreatePrunedBranch(source, 1, 0)
	if err != nil {
		t.Fatalf("create pruned branch: %v", err)
	}

	valid := testPrunedBOC(0b001, 0b001, 1, source)
	for _, loader := range testPrunedBOCLoaders() {
		hash, err := loader.load(valid)
		if err != nil {
			t.Fatalf("%s: load well-formed pruned branch: %v", loader.name, err)
		}
		if hash != pruned.HashKey() {
			t.Fatalf("%s: pruned branch hash = %x, want %x", loader.name, hash, pruned.HashKey())
		}
	}

	for _, tc := range []struct {
		name string
		boc  []byte
	}{
		// the descriptor mask asks for more stored hashes than the body holds
		{name: "descriptor mask 111 over one stored hash", boc: testPrunedBOC(0b111, 0b001, 1, source)},
		{name: "descriptor mask 011 over one stored hash", boc: testPrunedBOC(0b011, 0b001, 1, source)},
		{name: "descriptor mask 111 over two stored hashes", boc: testPrunedBOC(0b111, 0b001, 2, source)},
		{name: "descriptor mask 111 over body mask 011", boc: testPrunedBOC(0b111, 0b011, 2, source)},
		{name: "descriptor level 0", boc: testPrunedBOC(0b000, 0b001, 1, source)},
		{name: "body too short for its mask", boc: testPrunedBOC(0b111, 0b111, 1, source)},
		{name: "extra stored hash", boc: testPrunedBOC(0b001, 0b001, 2, source)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, loader := range testPrunedBOCLoaders() {
				if _, err := loader.load(tc.boc); err == nil {
					t.Fatalf("%s: malformed pruned branch accepted", loader.name)
				}
			}
		})
	}
}
