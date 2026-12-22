package cell

import "testing"

// The transition is shaped like the largest dictionary case of the reference
// corpus (20000 keys of 256 bits, 1500 operations), for which the reference
// implementation measures 3.6 ms apply, 8.7 ms generate and 1.2 ms estimate on
// the same class of machine. Every benchmark runs the compact and the classic
// format over the same record.
const (
	cmuBenchEntries = 20000
	cmuBenchOps     = 1500
	cmuBenchSeed    = 2026121110
)

type cmuBenchCase struct {
	cmuDictCase
	compact *Cell
	classic *Cell
	memo    int
}

func newCMUBenchCase(b *testing.B) cmuBenchCase {
	b.Helper()

	c := cmuBenchCase{cmuDictCase: newCMUDictCase(b, cmuBenchEntries, cmuBenchOps, cmuBenchSeed)}
	build, err := c.rs.CreateCompactMerkleUpdateApplied(c.to, 0)
	if err != nil {
		b.Fatal(err)
	}
	classic, err := c.rs.CreateMerkleUpdate(c.to)
	if err != nil {
		b.Fatal(err)
	}

	// Updates are applied as they arrive: parsed from bytes.
	if c.compact, err = FromBOC(build.Update.ToBOC()); err != nil {
		b.Fatal(err)
	}
	if c.classic, err = FromBOC(classic.ToBOC()); err != nil {
		b.Fatal(err)
	}
	c.memo = build.MemoCells
	b.Logf("bitmap %d bits, %d ones; compact update %d bytes, classic %d bytes",
		build.OldBits, len(build.OldVisited), len(build.Update.ToBOC()), len(classic.ToBOC()))
	return c
}

func BenchmarkCompactMerkleUpdateApply(b *testing.B) {
	c := newCMUBenchCase(b)
	want := c.to.HashKey()

	run := func(name string, from func() *Cell, update *Cell, apply func(from, update *Cell) (*Cell, error)) {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				root, err := apply(from(), update)
				if err != nil {
					b.Fatal(err)
				}
				if root.HashKey() != want {
					b.Fatal("wrong root")
				}
			}
		})
	}
	resident := func() *Cell { return c.from }
	lazy := func() *Cell { return newPreparedLoaderShared(c.from).lazyRoot(c.from) }

	run("resident/compact", resident, c.compact, cmuNoCancel(ApplyCompactMerkleUpdate))
	run("resident/compact_hinted", resident, c.compact, cmuNoCancel(ApplyCompactMerkleUpdateHinted))
	run("resident/classic", resident, c.classic, ApplyMerkleUpdate)
	run("lazy/compact", lazy, c.compact, cmuNoCancel(ApplyCompactMerkleUpdate))
	run("lazy/compact_hinted", lazy, c.compact, cmuNoCancel(ApplyCompactMerkleUpdateHinted))
	run("lazy/classic", lazy, c.classic, ApplyMerkleUpdate)
}

// cmuBenchIndex is the cell index of the benchmark state, built once: the
// lazy benchmarks measure the walk and its loads, not indexing the state.
var cmuBenchIndex struct {
	root   *Cell
	loader *preparedLoader
}

func newPreparedLoaderShared(root *Cell) *preparedLoader {
	if cmuBenchIndex.root != root {
		cmuBenchIndex.root, cmuBenchIndex.loader = root, newPreparedLoader(root)
	}
	return &preparedLoader{cells: cmuBenchIndex.loader.cells, calls: map[Hash]int{}, missing: map[Hash]bool{}}
}

func BenchmarkCompactMerkleUpdateHeader(b *testing.B) {
	c := newCMUBenchCase(b)
	for name, update := range map[string]*Cell{"compact": c.compact, "classic": c.classic} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := UnpackMerkleUpdateHeader(update); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCompactMerkleUpdateGenerate(b *testing.B) {
	c := newCMUBenchCase(b)

	for _, workers := range []int{1, 4} {
		suffix := "/sequential"
		if workers > 1 {
			suffix = "/workers=4"
		}
		b.Run("compact"+suffix, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := c.rs.CreateCompactMerkleUpdateApplied(c.to, c.memo, workers); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("classic"+suffix, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, _, _, err := c.rs.CreateMerkleUpdateAppliedSized(c.to, c.memo, workers); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkCompactMerkleUpdateEstimate(b *testing.B) {
	c := newCMUBenchCase(b)

	b.Run("compact_right_stat", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			stat := NewCompactMerkleUpdateRightStat(c.rs)
			if err := stat.AddRoot(c.to); err != nil {
				b.Fatal(err)
			}
		}
	})
	sized := NewCompactMerkleUpdateRightStat(c.rs)
	if err := sized.AddRoot(c.to); err != nil {
		b.Fatal(err)
	}
	b.Run("compact_right_stat_sized", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			stat := NewCompactMerkleUpdateRightStatSized(c.rs, sized.Cells())
			if err := stat.AddRoot(c.to); err != nil {
				b.Fatal(err)
			}
		}
	})
	// The scan Recheck performs once the record has grown: one lookup per
	// cell costed as a body.
	b.Run("compact_right_stat_recheck", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			sized.recheckedAt = -1
			sized.Recheck()
		}
	})
	b.Run("classic_add_proof", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			stat := NewCellStorageStat()
			if err := stat.AddProof(c.to, c.rs); err != nil {
				b.Fatal(err)
			}
		}
	})
}
