package cell

import (
	"fmt"
	"testing"
)

// BenchmarkBOCParseParallelFinalize parses BoCs large enough for parallel
// hash finalization (at least ParallelBOCMinCells cells), eagerly and with
// lazily computed metadata. Both run their height waves through
// runCellWavesParallel, so this is where its wave and chunk sizes show.
func BenchmarkBOCParseParallelFinalize(b *testing.B) {
	for _, target := range []int{3 << 20, 24 << 20} {
		root, cells, _ := buildLargeBOCBenchmarkRoot(b, target)
		boc := root.ToBOC()

		for _, lazy := range []bool{false, true} {
			b.Run(fmt.Sprintf("cells=%d/lazy=%t", cells, lazy), func(b *testing.B) {
				b.SetBytes(int64(len(boc)))
				b.ReportAllocs()
				for b.Loop() {
					roots, _, err := FromBOCMultiRootReader(NewBOCNoCopyReader(boc), BOCParseOptions{Lazy: lazy})
					if err != nil || len(roots) != 1 {
						b.Fatalf("parse: %v", err)
					}
					benchmarkRootsSink = roots
				}
			})
		}
	}
	benchmarkRootsSink = nil
}
