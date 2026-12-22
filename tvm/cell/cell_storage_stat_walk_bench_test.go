package cell

import (
	"fmt"
	"testing"
)

// BenchmarkCellStorageStatWalk measures the walk itself, load and kind check
// included, over a tree of the size one shard block puts through it. The
// dedup sets are presized so that growth is not what is timed.
func BenchmarkCellStorageStatWalk(b *testing.B) {
	for _, keys := range []int{512, 16000} {
		dict := NewDict(64)
		for i := 0; i < keys; i++ {
			key := BeginCell().MustStoreUInt(uint64(i)*0x9E3779B97F4A7C15, 64).EndCell()
			if err := dict.Set(key, BeginCell().MustStoreUInt(uint64(i), 64).EndCell()); err != nil {
				b.Fatal(err)
			}
		}
		root := dict.AsCell()
		cells := 2*keys - 1

		b.Run(fmt.Sprintf("cells=%d", cells), func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				stat := NewCellStorageStatSized(cells, 0)
				if err := stat.AddCell(root); err != nil {
					b.Fatal(err)
				}
				if stat.TotalStat().Cells != uint64(cells) {
					b.Fatalf("counted %d cells, want %d", stat.TotalStat().Cells, cells)
				}
			}
		})
	}
}
