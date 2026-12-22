package cell

import (
	"errors"
	"testing"
)

// A dictionary walk that meets a special cell fails with ErrDictHasSpecialCells
// and says which cell it was. The cell is what lets the transaction emulator
// separate a proof boundary, which ends an emulation, from a cell that is
// special in the tree itself, which is only an invalid dictionary.

func requireDictSpecialCellError(t *testing.T, name string, err error, text string, match func(*Cell) bool) {
	t.Helper()

	if !errors.Is(err, ErrDictHasSpecialCells) {
		t.Fatalf("%s: got %v, want ErrDictHasSpecialCells", name, err)
	}
	var special *DictSpecialCellError
	if !errors.As(err, &special) {
		t.Fatalf("%s: %v does not carry the special cell", name, err)
	}
	if special.Cell == nil || !match(special.Cell) {
		t.Fatalf("%s: the error carries the wrong cell: %v", name, special.Cell)
	}
	if special.Error() != text {
		t.Fatalf("%s: message %q, want %q", name, special.Error(), text)
	}
}

func TestDictSpecialCellErrorCarriesProofBoundary(t *testing.T) {
	root, keys := buildPrunedSiblingDict(t)

	// The proof keeps the path of the lone leaf; the subtree holding the other
	// two keys is the right child of the root and stays pruned.
	prunedHash := root.MustPeekRef(1).HashKey()
	boundary := func(c *Cell) bool {
		return c.GetType() == PrunedCellType && c.IsVirtualized() && c.HashKey() == prunedHash
	}
	const text = "dict has special cells in tree structure"
	view := func() *Dictionary { return virtualizedDictProof(t, root, keys[0]) }

	_, err := view().LoadValueByBytesKey(keys[1])
	requireDictSpecialCellError(t, "lookup across the boundary", err, text, boundary)

	// the delete itself stays on the kept path; the merge loads the sibling
	err = view().DeleteByBytesKey(keys[0])
	requireDictSpecialCellError(t, "delete that merges the boundary", err, text, boundary)

	err = view().SetBuilderByBytesKey(keys[2], prunedSiblingStatValue(7))
	requireDictSpecialCellError(t, "set below the boundary", err, text, boundary)

	visited := 0
	_, err = view().Filter(func(*Slice, *Cell) (DictFilterAction, error) {
		visited++
		return DictFilterKeep, nil
	})
	requireDictSpecialCellError(t, "filter", err, text, boundary)
	if visited != 1 {
		t.Fatalf("filter visited %d leaves before the boundary, want 1", visited)
	}

	err = view().ForEachBorrowed(false, false, func(DictItemView) error { return nil })
	requireDictSpecialCellError(t, "iteration", err, text, boundary)

	budget := DefaultDictWalkBudget
	err = view().ForEachRawWithBudget(&budget, false, func([]byte, Slice) error { return nil })
	requireDictSpecialCellError(t, "raw walk", err, text, boundary)
	if err.Error() != text+", cannot load some values" {
		t.Fatalf("raw walk: message %q", err.Error())
	}

	// A walk that stays on the kept path never loads the boundary.
	if _, err = view().LoadValueByBytesKey(keys[0]); err != nil {
		t.Fatalf("lookup on the kept path: %v", err)
	}
}

func TestDictSpecialCellErrorCarriesOrdinarySpecialCell(t *testing.T) {
	library := makeManualCellForTest(true, LevelMask{}, 8, []byte{byte(LibraryCellType)}, nil)
	same := func(c *Cell) bool {
		return c == library
	}
	key := mustDictKey(t, 0x10, 8)

	_, err := library.AsDict(8).LoadValue(key)
	requireDictSpecialCellError(t, "lookup", err, "dict has special cells in tree structure", same)

	err = library.AsDict(8).Delete(key)
	requireDictSpecialCellError(t, "delete", err, "dict has special cells in tree structure", same)

	_, err = library.MustBeginParse().CountInlineDictLeaves(8)
	requireDictSpecialCellError(t, "inline leaf count", err, "dict has special cells in tree structure", same)

	_, _, err = library.AsAugDict(8, testMetricAugmentation{}).TraverseExtra(func(*Cell, *Slice, *Slice) (int, error) {
		return 0, nil
	})
	requireDictSpecialCellError(t, "augmented traversal", err, "augmented dict has special cells in tree structure", same)

	err = library.AsAugDict(8, testMetricAugmentation{}).ForEachBorrowed(false, false, func(AugDictItemView) error { return nil })
	if !errors.Is(err, ErrDictHasSpecialCells) {
		t.Fatalf("augmented iteration: got %v, want ErrDictHasSpecialCells", err)
	}
}
