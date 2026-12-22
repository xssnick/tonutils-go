package cell

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"testing"
)

type blockModeBenchInput struct {
	name   string
	cells  int
	root   *Cell
	mode31 []byte
	mode23 []byte
}

// blockModeBenchInputs returns the real ~600 KB shard block and a masterchain
// block, each with both of its file encodings. The stored blocks carry the
// mode-31 flag; flipped is the same block as a version-19 collator would have
// produced it (flag set, canonical mode 23).
func blockModeBenchInputs(tb testing.TB) []blockModeBenchInput {
	tb.Helper()

	inputs := make([]blockModeBenchInput, 0, 2)
	for _, name := range []string{"block_mainnet_shard_71398501", "block_mainnet_mc_58508098"} {
		c := blockBOCModeCaseByName(tb, name)
		root, _, _ := c.load(tb)

		inputs = append(inputs, blockModeBenchInput{
			name:   fmt.Sprintf("cells=%d", c.Cells),
			cells:  c.Cells,
			root:   root,
			mode31: root.ToBOCWithOptions(blockMode31Options()),
			mode23: root.ToBOCWithOptions(blockMode23Options()),
		})
	}
	return inputs
}

// BenchmarkBlockBOCSerialize is block file production: explicit modes, the
// flag-driven entry points and the streamed file hash.
func BenchmarkBlockBOCSerialize(b *testing.B) {
	for _, in := range blockModeBenchInputs(b) {
		flag31, flag23 := in.root, flipBlockMode23Flag(b, in.root)

		for _, mode := range []struct {
			name string
			root *Cell
			opts BOCSerializeOptions
			size int
		}{
			{name: "mode31", root: flag31, opts: blockMode31Options(), size: len(in.mode31)},
			{name: "mode23", root: flag23, opts: blockMode23Options(), size: len(in.mode23)},
		} {
			opts := mode.opts
			opts.CellsCountHint = in.cells

			b.Run(in.name+"/"+mode.name+"/ToBOCWithOptions", func(b *testing.B) {
				b.SetBytes(int64(mode.size))
				b.ReportAllocs()
				for b.Loop() {
					benchmarkBOCSink = mode.root.ToBOCWithOptions(opts)
				}
			})

			b.Run(in.name+"/"+mode.name+"/ToBlockBOC", func(b *testing.B) {
				b.SetBytes(int64(mode.size))
				b.ReportAllocs()
				for b.Loop() {
					boc, err := ToBlockBOC(mode.root, in.cells)
					if err != nil {
						b.Fatal(err)
					}
					benchmarkBOCSink = boc
				}
			})

			b.Run(in.name+"/"+mode.name+"/ComputeFileHash", func(b *testing.B) {
				b.SetBytes(int64(mode.size))
				b.ReportAllocs()
				for b.Loop() {
					fileHash, err := ComputeFileHash(mode.root)
					if err != nil {
						b.Fatal(err)
					}
					benchmarkFileHashSink = fileHash
				}
			})

			b.Run(in.name+"/"+mode.name+"/SerializeThenSHA256", func(b *testing.B) {
				b.SetBytes(int64(mode.size))
				b.ReportAllocs()
				for b.Loop() {
					boc, err := ToBlockBOC(mode.root, in.cells)
					if err != nil {
						b.Fatal(err)
					}
					benchmarkFileHashSink = sha256.Sum256(boc)
				}
			})
		}

		b.Run(in.name+"/BlockBOCOptions", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := BlockBOCOptions(flag23); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	benchmarkBOCSink = nil
}

// BenchmarkBlockBOCOpen is what a mode-23 file costs a reader. Without inline
// hashes there is nothing for TrustedHashes to trust, so every cell is hashed
// at open; in mode 31 that shortcut skips exactly the cells the serializer
// gave hashes to, and only when the caller asked to trust them.
func BenchmarkBlockBOCOpen(b *testing.B) {
	parsers := []struct {
		name string
		opts BOCParseOptions
	}{
		{name: "eager", opts: BOCParseOptions{}},
		{name: "eager_nocopy_trusted", opts: BOCParseOptions{NoCopyPayload: true, TrustedHashes: true}},
		{name: "lazy", opts: BOCParseOptions{Lazy: true}},
		{name: "lazy_trusted", opts: BOCParseOptions{Lazy: true, TrustedHashes: true}},
	}

	for _, in := range blockModeBenchInputs(b) {
		for _, mode := range []struct {
			name string
			data []byte
		}{
			{name: "mode31", data: in.mode31},
			{name: "mode23", data: in.mode23},
		} {
			for _, parser := range parsers {
				b.Run(in.name+"/"+mode.name+"/"+parser.name, func(b *testing.B) {
					b.SetBytes(int64(len(mode.data)))
					b.ReportAllocs()
					for b.Loop() {
						roots, _, err := FromBOCMultiRootReader(NewBOCNoCopyReader(mode.data), parser.opts)
						if err != nil || len(roots) != 1 {
							b.Fatalf("parse: %v", err)
						}
						benchmarkRootsSink = roots
					}
				})
			}

			b.Run(in.name+"/"+mode.name+"/view_trusted", func(b *testing.B) {
				b.SetBytes(int64(len(mode.data)))
				b.ReportAllocs()
				for b.Loop() {
					view, err := OpenBOCView(bytes.NewReader(mode.data), int64(len(mode.data)), BOCViewOptions{TrustedHashes: true})
					if err != nil {
						b.Fatalf("open view: %v", err)
					}
					benchmarkBOCViewSink = view
				}
			})
		}
	}
	benchmarkRootsSink = nil
	benchmarkBOCViewSink = nil
}

// BenchmarkBlockBOCReceive is the receive side of a compressed block: the
// block entry points pick the mode from the decoded root, the generic ones are
// handed it up front. The difference is the cost of asking the root.
func BenchmarkBlockBOCReceive(b *testing.B) {
	for _, in := range blockModeBenchInputs(b) {
		for _, mode := range []struct {
			name string
			root *Cell
			opts BOCSerializeOptions
			size int
		}{
			{name: "mode31", root: in.root, opts: blockMode31Options(), size: len(in.mode31)},
			{name: "mode23", root: flipBlockMode23Flag(b, in.root), opts: blockMode23Options(), size: len(in.mode23)},
		} {
			maxSize := len(in.mode31) + 4096
			for _, algo := range []CompressionAlgorithm{CompressionBaselineLZ4, CompressionImprovedStructureLZ4} {
				compressed, err := CompressBOC([]*Cell{mode.root}, algo, nil)
				if err != nil {
					b.Fatal(err)
				}

				prefix := fmt.Sprintf("%s/%s/algo%d", in.name, mode.name, algo)
				b.Run(prefix+"/DecompressBOCSerialized", func(b *testing.B) {
					b.SetBytes(int64(mode.size))
					b.ReportAllocs()
					for b.Loop() {
						roots, boc, err := DecompressBOCSerialized(compressed, maxSize, nil, mode.opts)
						if err != nil {
							b.Fatal(err)
						}
						benchmarkRootsSink, benchmarkBOCSink = roots, boc
					}
				})

				b.Run(prefix+"/DecompressBlockBOC", func(b *testing.B) {
					b.SetBytes(int64(mode.size))
					b.ReportAllocs()
					for b.Loop() {
						root, boc, err := DecompressBlockBOC(compressed, maxSize, nil)
						if err != nil {
							b.Fatal(err)
						}
						benchmarkCellSink, benchmarkBOCSink = root, boc
					}
				})
			}

			// The LZ4 broadcast forms carry a plain CRC-only BoC.
			wire := mode.root.ToBOCWithOptions(BOCSerializeOptions{WithCRC32C: true})

			b.Run(in.name+"/"+mode.name+"/ReserializeBOC", func(b *testing.B) {
				b.SetBytes(int64(mode.size))
				b.ReportAllocs()
				for b.Loop() {
					roots, boc, err := ReserializeBOC(wire, mode.opts)
					if err != nil {
						b.Fatal(err)
					}
					benchmarkRootsSink, benchmarkBOCSink = roots, boc
				}
			})

			b.Run(in.name+"/"+mode.name+"/ReserializeBlockBOC", func(b *testing.B) {
				b.SetBytes(int64(mode.size))
				b.ReportAllocs()
				for b.Loop() {
					root, boc, err := ReserializeBlockBOC(wire)
					if err != nil {
						b.Fatal(err)
					}
					benchmarkCellSink, benchmarkBOCSink = root, boc
				}
			})
		}
	}
	benchmarkRootsSink, benchmarkBOCSink, benchmarkCellSink = nil, nil, nil
}
