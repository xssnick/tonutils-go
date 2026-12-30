package cell

import "testing"

func TestIteratorIntoReleasesGrownStack(t *testing.T) {
	for _, right := range []bool{false, true} {
		d := NewDict(16)
		m := BeginCell().EndCell()
		key := func(n uint64) *Cell { return BeginCell().MustStoreUInt(n, 16).EndCell() }
		put := func(n uint64) {
			t.Helper()
			if err := d.Set(key(n), m); err != nil {
				t.Fatal(err)
			}
		}
		var prefix uint64
		if right {
			put(0)
			prefix = 1 << 15
		}
		put(prefix)
		for bit := 0; bit < 15; bit++ {
			put(prefix | 1<<bit)
		}

		// Grow on the first ordinary descent, on a later fast resume
		// inside the right child, and while recording a seek path.
		for _, seek := range []bool{false, true} {
			it, err := d.Iterator(false, false)
			if err != nil {
				t.Fatal(err)
			}
			first := it.stack[:cap(it.stack)]
			if seek {
				target := key(prefix).MustBeginParse()
				if _, ok := probeNearest(d.root, 16, target, true, true, false, false, it); !ok {
					t.Fatal("expected resident path")
				}
			} else {
				if !it.Next() {
					t.Fatal("missing first", it.Err())
				}
				if right && !it.Next() {
					t.Fatal("missing second", it.Err())
				}
			}
			if cap(it.stack) <= len(first) {
				t.Fatalf("expected growth, right=%v seek=%v", right, seek)
			}
			if err = (*Dictionary)(nil).IteratorInto(it, false, false); err != nil {
				t.Fatal(err)
			}
			if it.root != nil || it.Next() || it.Err() != nil {
				t.Fatal("old traversal still visible")
			}
			for _, stack := range [][]dictIteratorFrame{first, it.stack[:cap(it.stack)]} {
				for i, frame := range stack {
					if frame.parent != nil || frame.trace != nil {
						t.Fatalf("retained frame %d, right=%v seek=%v", i, right, seek)
					}
				}
			}
			if err = d.IteratorInto(it, true, true); err != nil {
				t.Fatal(err)
			}
			seen := 0
			for it.Next() {
				seen++
			}
			want := 16
			if right {
				want++
			}
			if it.Err() != nil || seen != want {
				t.Fatalf("reused traversal: got %d want %d, %v", seen, want, it.Err())
			}
		}
	}
}
