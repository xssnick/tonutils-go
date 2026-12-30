package cell_test

import (
	"runtime"
	"testing"
	"weak"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// Keep the original cursor and tree outside the frame that forces collection.
//
//go:noinline
func releasedMovedIterator(t *testing.T, augmented bool) (*cell.DictIterator, weak.Pointer[cell.Cell]) {
	t.Helper()
	leaf := func(v uint64) *cell.Cell {
		return cell.BeginCell().MustStoreUInt(0, 2).MustStoreUInt(1, 8).MustStoreUInt(v, 8).EndCell()
	}
	fork := cell.BeginCell().MustStoreUInt(0, 2).MustStoreRef(leaf(7)).MustStoreRef(leaf(9))
	if augmented {
		fork.MustStoreUInt(2, 8)
	}
	root := fork.EndCell()
	var it *cell.DictIterator
	var err error
	if augmented {
		aug := cell.ReadOnlyAugmentation{SkipExtraFn: func(s *cell.Slice) error { return s.SkipBits(8) }}
		it, err = root.AsAugDict(1, aug).Iterator(false, false)
	} else {
		it, err = root.AsDict(1).Iterator(false, false)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !it.Next() {
		t.Fatal("first leaf", it.Err())
	}
	// Transfer ownership. Never use the original cursor again. Leave the
	// ordinary walk early and let the augmented walk resume after the move.
	moved := *it
	if augmented && (!moved.Next() || moved.Value().MustLoadUInt(16) != 0x109) {
		t.Fatal("second leaf", moved.Err())
	}
	if err := (*cell.Dictionary)(nil).IteratorInto(&moved, false, false); err != nil {
		t.Fatal(err)
	}
	return &moved, weak.Make(root)
}

func TestMovedIteratorIntoReleasesPreviousRoot(t *testing.T) {
	for _, augmented := range []bool{false, true} {
		it, old := releasedMovedIterator(t, augmented)
		if it.Next() || it.Err() != nil || it.Item() != (cell.DictItem{}) {
			t.Fatalf("augmented=%t: old traversal still visible", augmented)
		}
		runtime.GC()
		runtime.GC()
		if old.Value() != nil {
			t.Errorf("augmented=%t: empty moved cursor still retains its previous root", augmented)
		}
		runtime.KeepAlive(it)
	}
}
