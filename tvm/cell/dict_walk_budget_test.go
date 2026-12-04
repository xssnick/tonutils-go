package cell

import (
	"errors"
	"testing"
)

func TestDictWalkBudget(t *testing.T) {
	d := NewDict(1)
	for key := uint64(0); key < 2; key++ {
		if err := d.Set(mustDictKey(t, key, 1), mustDictKey(t, 1, 1)); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("shared budget", func(t *testing.T) {
		budget := DictWalkBudget(5)
		items, err := d.LoadAllWithBudget(&budget)
		if err != nil || len(items) != 2 || budget != 2 {
			t.Fatalf("LoadAllWithBudget: len=%d remaining=%d err=%v", len(items), budget, err)
		}

		ranged, err := d.RangeWithBudget(&budget, true, false)
		if !errors.Is(err, ErrDictWalkLimit) || ranged != nil || budget != 0 {
			t.Fatalf("RangeWithBudget: items=%v remaining=%d err=%v", ranged, budget, err)
		}

		items, err = NewDict(1).LoadAllWithBudget(&budget)
		if err != nil || len(items) != 0 || budget != 0 {
			t.Fatalf("empty dictionary: len=%d remaining=%d err=%v", len(items), budget, err)
		}
	})

	t.Run("materialization", func(t *testing.T) {
		budget := DictWalkBudget(2)
		items, err := d.LoadAllWithBudget(&budget)
		if !errors.Is(err, ErrDictWalkLimit) || items != nil {
			t.Fatalf("got partial result: items=%v err=%v", items, err)
		}

		aug := d.AsCell().AsAugDict(1, nil)
		budget = 3
		ranged, err := aug.RangeWithBudget(&budget, true, false)
		if err != nil || len(ranged) != 2 || budget != 0 {
			t.Fatalf("augmented range: len=%d remaining=%d err=%v", len(ranged), budget, err)
		}
	})

	t.Run("iterator", func(t *testing.T) {
		budget := DictWalkBudget(2)
		it, err := d.IteratorWithBudget(&budget, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if !it.Next() || it.Key().MustBeginParse().MustLoadUInt(1) != 0 {
			t.Fatal("missing first key")
		}
		if it.Next() || !errors.Is(it.Err(), ErrDictWalkLimit) || budget != 0 {
			t.Fatalf("exhaustion: remaining=%d err=%v", budget, it.Err())
		}
		it.Reset()
		if it.Next() || !errors.Is(it.Err(), ErrDictWalkLimit) {
			t.Fatalf("Reset replenished budget: %v", it.Err())
		}
	})

	t.Run("pruned root", func(t *testing.T) {
		root := mustCreateLazyPrunedRef(t, lazyRefFromCell(d.AsCell()))
		budget := DictWalkBudget(1)
		items, err := root.AsDict(1).LoadAllWithBudget(&budget, true)
		if err != nil || len(items) != 0 || budget != 0 {
			t.Fatalf("skip pruned: len=%d remaining=%d err=%v", len(items), budget, err)
		}
		_, err = root.AsDict(1).LoadAllWithBudget(&budget)
		if !errors.Is(err, ErrDictWalkLimit) {
			t.Fatalf("wanted limit error before loading root, got %v", err)
		}
	})
}
