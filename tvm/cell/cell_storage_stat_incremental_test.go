package cell

import "testing"

func TestStorageStatIncrementalHints(t *testing.T) {
	// Exercise both tables, including the step where an underestimated
	// hint first stops covering the walk. Copies never add a new body.
	const count = 21_000
	roots := make([]*Cell, count)
	for i := range roots {
		roots[i] = BeginCell().MustStoreUInt(uint64(i), 16).EndCell()
	}
	for _, hint := range []int{-1, 0, 1, 39, 40, 41, 300, 2000, 4096, count} {
		stat := NewCellStorageStatSized(hint, hint)
		initial, proof := len(stat.seen.slots), len(stat.proofSeen.slots)
		var want StorageStat
		add := func(i int, root *Cell, fresh bool) {
			t.Helper()
			if err := stat.AddCell(root); err != nil {
				t.Fatal(err)
			}
			if err := stat.AddProof(root, nil); err != nil {
				t.Fatal(err)
			}
			want.InternalRefs += 2
			if fresh {
				want.Bits += 32
				want.Cells += 2
			}
			if got := stat.TotalStat(); got != want {
				t.Fatalf("hint %d, root %d: %+v, want %+v", hint, i, got, want)
			}
			if i < hint && (initial != len(stat.seen.slots) || proof != len(stat.proofSeen.slots)) {
				t.Fatalf("grew at %d before using the hint %d", i, hint)
			}
		}
		for i, root := range roots {
			add(i, root, true)
			if i%127 == 0 {
				add(i, BeginCell().MustStoreUInt(uint64(i), 16).EndCell(), false)
			}
		}
		for i := len(roots) - 1; i >= 0; i -= 37 {
			add(count, roots[i], false)
		}
		if n, p := stat.CellCounts(); n != count || p != count {
			t.Fatal(n, p)
		}
	}
}

func TestStorageStatUnderestimateAndReadFrontier(t *testing.T) {
	const n = 900
	leaves := make([]*Cell, n)
	for i := range leaves {
		leaves[i] = BeginCell().MustStoreUInt(uint64(i), 12).EndCell()
	}
	rs := NewReadSet(leaves[0])
	stat := NewCellStorageStatSized(0, 1)
	var want StorageStat
	for i, c := range leaves {
		copy := BeginCell().MustStoreUInt(uint64(i), 12).EndCell()
		parent := BeginCell().MustStoreRef(copy).EndCell()
		switch i % 3 {
		case 0:
			rs.Record(copy)
		case 1:
			rs.Record(parent)
		}
		for _, root := range []*Cell{c, copy} {
			if err := stat.AddProof(root, rs); err != nil {
				t.Fatal(err)
			}
			if i%3 == 2 {
				want.InternalRefs++
				if root == c {
					// A later read must not turn a previously counted body
					// into a boundary, even if it is now read through a copy.
					rs.Record(parent)
					want.Cells++
					want.Bits += 12
				}
			} else {
				want.ExternalRefs++
			}
			if got := stat.TotalStat(); got != want {
				t.Fatalf("at %d: %+v, want %+v", i, got, want)
			}
		}
	}
}
