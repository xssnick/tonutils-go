package cell

import (
	"bytes"
	"testing"
)

func FuzzFromBOCMultiRoot(f *testing.F) {
	valid := BeginCell().
		MustStoreUInt(0x99, 8).
		MustStoreRef(BeginCell().MustStoreUInt(0xABCD, 16).EndCell()).
		EndCell()

	seeds := [][]byte{
		nil,
		{},
		valid.ToBOC(),
		valid.ToBOCWithOptions(BOCSerializeOptions{WithIndex: true}),
		valid.ToBOCWithOptions(BOCSerializeOptions{
			WithCRC32C:    true,
			WithIndex:     true,
			WithCacheBits: true,
			WithTopHash:   true,
			WithIntHashes: true,
		}),
		{
			0xB5, 0xEE, 0x9C, 0x72,
			0x81, 0x01,
			0x02, 0x01, 0x00, 0x06,
			0x00,
			0x03, 0x06,
			0x01, 0x00, 0x01,
			0x01, 0x00, 0x00,
		},
	}

	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		roots, err := FromBOCMultiRoot(data)
		if err != nil {
			return
		}
		if len(roots) == 0 {
			if len(data) != 0 {
				t.Fatal("expected parsed non-empty boc to contain at least one root")
			}
			return
		}
		reboc := ToBOCWithOptions(roots, BOCSerializeOptions{
			WithCRC32C:    true,
			WithIndex:     true,
			WithCacheBits: true,
			WithTopHash:   true,
			WithIntHashes: true,
		})
		if len(reboc) == 0 {
			t.Fatal("expected parsed roots to serialize back into a boc")
		}

		reparsed, err := FromBOCMultiRoot(reboc)
		if err != nil {
			t.Fatalf("failed to parse reserialized boc: %v", err)
		}

		if len(reparsed) == 0 {
			t.Fatal("expected reparsed canonical boc to contain at least one root")
		}
	})
}

func FuzzOpenBOCView(f *testing.F) {
	source := testBOCViewCellTree()
	pruned, err := CreatePrunedBranch(source, 1, 0)
	if err != nil {
		f.Fatalf("create pruned branch: %v", err)
	}
	proof, err := CreateMerkleProof(BeginCell().MustStoreUInt(0x5A, 8).MustStoreRef(pruned).MustStoreRef(source).EndCell())
	if err != nil {
		f.Fatalf("create merkle proof: %v", err)
	}

	f.Add(source.ToBOC())
	f.Add(proof.ToBOC())
	f.Add(proof.ToBOCWithOptions(BOCSerializeOptions{
		WithCRC32C:    true,
		WithIndex:     true,
		WithCacheBits: true,
		WithTopHash:   true,
		WithIntHashes: true,
	}))
	f.Add(testPrunedBOC(0b001, 0b001, 1, source))
	f.Add(testPrunedBOC(0b111, 0b001, 1, source))

	f.Fuzz(func(t *testing.T, data []byte) {
		for _, opts := range []BOCViewOptions{
			{BuildIndex: true, ValidateCRC: true},
			{BuildIndex: true, TrustedHashes: true},
		} {
			view, err := OpenBOCView(bytes.NewReader(data), int64(len(data)), opts)
			if err != nil {
				continue
			}
			for idx := uint32(0); idx < view.Cells(); idx++ {
				if _, err = view.Cell(idx); err != nil {
					t.Fatalf("read cell #%d of an opened view: %v", idx, err)
				}
			}
		}

		_, _ = FromBOCWithOptions(data, BOCParseOptions{Lazy: true, AllowNonZeroLevelRoot: true})
	})
}
