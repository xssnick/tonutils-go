package cell

import "testing"

func TestIteratorIntoAfterSharedBudget(t *testing.T) {
	// Both edges visit the same leaf. Its metric is one data bit.
	leaf := BeginCell().MustStoreUInt(0, 2).MustStoreUInt(1, 16).MustStoreBoolBit(true).EndCell()
	fork := BeginCell().MustStoreUInt(0, 2).MustStoreRef(leaf).MustStoreRef(leaf)
	root := fork.Copy().MustStoreUInt(2, 16).EndCell()
	budget := DictWalkBudget(2)
	it, err := root.AsAugDict(1, testMetricAugmentation{}).IteratorWithBudget(&budget, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if budget != 1 || !it.Next() {
		t.Fatalf("first edge: budget %d, err %v", budget, it.Err())
	}
	if budget != 0 || it.Next() || it.Err() != ErrDictWalkLimit {
		t.Fatalf("expected exhaustion on the second edge: %d, %v", budget, it.Err())
	}
	budget = 4
	if it.Next() || it.Err() != ErrDictWalkLimit || budget != 4 || it.Key() != nil {
		t.Fatal("refilling a shared budget restarted a failed iterator")
	}
	it.Reset()
	if it.Err() != nil || budget != 3 || it.Item() != (DictItem{}) {
		t.Fatalf("reset: budget %d, err %v", budget, it.Err())
	}
	for i := uint64(0); i < 2; i++ {
		if !it.Next() || it.Key().MustBeginParse().MustLoadUInt(1) != i {
			t.Fatalf("item %d: %v", i, it.Err())
		}
	}
	last := it.Item()
	if it.Next() || it.Next() || it.Err() != nil || budget != 1 || it.Key() == nil {
		t.Fatalf("unexpected end state: budget %d, err %v", budget, it.Err())
	}

	// A plain fork cannot contain the augmentation. Reuse must discard
	// both the previous fork rules and the previous budget.
	if err := root.AsDict(1).IteratorInto(it, true, false); err != ErrInvalidDictForkNode {
		t.Fatalf("accepted augmented fork as plain: %v", err)
	}
	it.Reset()
	if it.Err() != ErrInvalidDictForkNode || it.Next() || it.Item() != (DictItem{}) || budget != 1 {
		t.Fatalf("reset after malformed root: budget %d, err %v", budget, it.Err())
	}
	if err := fork.EndCell().AsDict(1).IteratorInto(it, true, false); err != nil {
		t.Fatal(err)
	}
	if it.Err() != nil || !it.Next() || it.Key().MustBeginParse().MustLoadUInt(1) != 1 || budget != 1 ||
		last.Key.MustBeginParse().MustLoadUInt(1) != 1 || last.Value.MustLoadUInt(17) != 3 {
		t.Fatalf("reused iterator or retained item changed: budget %d, err %v", budget, it.Err())
	}
}
