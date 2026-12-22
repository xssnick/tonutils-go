package tvm

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// proofBoundaryBenchTree builds a full tree of distinct ordinary cells: every
// cell carries its own index, so no two share a hash and the walkers visit
// each one.
func proofBoundaryBenchTree(depth, fan int) *cell.Cell {
	var next uint64
	var build func(level int) *cell.Cell
	build = func(level int) *cell.Cell {
		b := cell.BeginCell().MustStoreUInt(next, 64)
		next++
		if level > 0 {
			for i := 0; i < fan; i++ {
				b.MustStoreRef(build(level - 1))
			}
		}
		return b.EndCell()
	}
	return build(depth)
}

// The size walkers below run once per outbound message (and once per inbound
// external one), so the per-cell cost of the proof-boundary check is measured
// on the three trees a send action actually meets: a tiny body, a typical
// one and one near the message cell limit.
var proofBoundaryBenchShapes = []struct {
	name       string
	depth, fan int
}{
	{name: "cells_4", depth: 1, fan: 3},
	{name: "cells_40", depth: 3, fan: 3},
	{name: "cells_341", depth: 4, fan: 4},
}

func BenchmarkMessageScanWalk(b *testing.B) {
	for _, shape := range proofBoundaryBenchShapes {
		body := proofBoundaryBenchTree(shape.depth, shape.fan)
		b.Run(shape.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				scan := transactionMessageScan{limit: transactionUsage{cells: 1 << 20, bits: 1 << 40}}
				if _, err := scan.message(nil, body, transactionOutboundLayout{bodyInRef: true}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkMessageStatsWalk(b *testing.B) {
	for _, shape := range proofBoundaryBenchShapes {
		body := proofBoundaryBenchTree(shape.depth, shape.fan)
		b.Run(shape.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := transactionMessageStats(body, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkUsageCollectorWalk(b *testing.B) {
	for _, shape := range proofBoundaryBenchShapes {
		body := proofBoundaryBenchTree(shape.depth, shape.fan)
		b.Run(shape.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := newTransactionUsageCollector().addCell(body, false); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCellStatsWalk(b *testing.B) {
	for _, shape := range proofBoundaryBenchShapes {
		body := proofBoundaryBenchTree(shape.depth, shape.fan)
		b.Run(shape.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := transactionCellStatsForRoots(false, body); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
