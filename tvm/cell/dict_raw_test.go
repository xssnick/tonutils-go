package cell

import (
	"bytes"
	"errors"
	"testing"
)

func TestDictionaryForEachRaw(t *testing.T) {
	for _, width := range []uint{0, 1, 7, 8, 13, 31, 256, 288, 511, 999, maxDictKeyBits} {
		d := NewDict(width)
		for i := range min(17, 1<<min(width, uint(5))) {
			key := BeginCell().MustStoreUInt(uint64(i), min(width, 5))
			if width > 5 {
				if err := key.StoreSameBit(i%2 != 0, width-5); err != nil {
					t.Fatal(err)
				}
			}
			if err := d.Set(key.EndCell(), BeginCell().MustStoreUInt(uint64(i), 8).EndCell()); err != nil {
				t.Fatalf("width %d: %v", width, err)
			}
		}
		items, err := d.LoadAll()
		if err != nil {
			t.Fatal(err)
		}
		idx := 0
		err = d.ForEachRaw(func(key []byte, value Slice) error {
			want := items[idx].Key.MustLoadSlice(width)
			if cap(key) != len(key) || !bytes.Equal(key, want) || value.MustLoadUInt(8) != items[idx].Value.MustLoadUInt(8) {
				t.Fatalf("width %d key %d: got %x want %x", width, idx, key, want)
			}
			idx++
			return nil
		})
		if err != nil || idx != len(items) {
			t.Fatalf("width %d: count %d want %d err=%v", width, idx, len(items), err)
		}
	}
}

func TestDictionaryForEachRawStops(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(0, 2).MustStoreUInt(7, 3).EndCell()
	// Shared leaves with distinct key prefixes. An augmented fork has bits
	// after the label and must follow LoadAll's raw walker rules.
	d := BeginCell().MustStoreUInt(0, 2).MustStoreUInt(5, 3).MustStoreRef(leaf).MustStoreRef(leaf).EndCell().AsDict(1)
	count := 0
	if err := d.ForEachRaw(func(key []byte, value Slice) error {
		if key[0] != byte(count<<7) || value.MustLoadUInt(3) != 7 {
			t.Fatal("unexpected leaf")
		}
		count++
		return nil
	}); err != nil || count != 2 {
		t.Fatalf("count=%d error=%v", count, err)
	}
	stop := errors.New("stop")
	count = 0
	loads := 0
	traced := d.Copy().SetTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }}))
	err := traced.ForEachRaw(func([]byte, Slice) error {
		count++
		return stop
	})
	if !errors.Is(err, stop) || count != 1 || loads != 2 {
		t.Fatalf("count=%d loads=%d error=%v", count, loads, err)
	}
	if err := NewDict(288).ForEachRaw(func([]byte, Slice) error { return stop }); err != nil {
		t.Fatal(err)
	}
	broken := BeginCell().MustStoreUInt(0, 2).MustStoreRef(leaf).EndCell().AsDict(1)
	if err := broken.ForEachRaw(func([]byte, Slice) error { return nil }); err == nil {
		t.Fatal("accepted fork without right child")
	}
}

func TestDictionaryForEachRawLimits(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(0, 2).EndCell()
	for _, width := range []uint{maxDictKeyBits + 1, ^uint(0)} {
		for _, d := range []*Dictionary{NewDict(width), leaf.AsDict(width)} {
			err := d.ForEachRaw(func([]byte, Slice) error {
				t.Fatal("visited a key wider than a cell")
				return nil
			})
			if err == nil {
				t.Fatalf("accepted key width %d", width)
			}
		}
	}

	// Sharing both children keeps the physical tree tiny, but each path
	// must still consume a separate visit from the traversal budget.
	root := leaf
	for range 20 {
		root = BeginCell().MustStoreUInt(0, 2).MustStoreRef(root).MustStoreRef(root).EndCell()
	}
	count := 0
	err := root.AsDict(20).ForEachRaw(func([]byte, Slice) error {
		count++
		return nil
	})
	if !errors.Is(err, ErrDictWalkLimit) || count != int(DefaultDictWalkBudget)/2 {
		t.Fatalf("callbacks=%d err=%v", count, err)
	}
}

func TestDictionaryForEachRawWithBudget(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(0, 2).MustStoreUInt(5, 3).EndCell()
	pruned := mustCreateLazyPrunedRef(t, lazyRefFromCell(leaf))
	d := BeginCell().MustStoreUInt(0, 2).MustStoreRef(leaf).MustStoreRef(pruned).EndCell().AsDict(1)
	var values []Slice
	visit := func(key []byte, value Slice) error {
		if !bytes.Equal(key, []byte{0}) {
			t.Fatalf("unexpected key %x", key)
		}
		values = append(values, value)
		return nil
	}

	budget := DictWalkBudget(5)
	if err := d.ForEachRawWithBudget(&budget, true, visit); err != nil || budget != 2 || len(values) != 1 {
		t.Fatalf("skip pruned: remaining=%d visits=%d err=%v", budget, len(values), err)
	}
	err := d.ForEachRawWithBudget(&budget, true, visit)
	if !errors.Is(err, ErrDictWalkLimit) || budget != 0 || len(values) != 2 {
		t.Fatalf("short budget: remaining=%d visits=%d err=%v", budget, len(values), err)
	}
	for i := range values {
		if values[i].MustLoadUInt(3) != 5 {
			t.Fatalf("lost value at %d", i)
		}
	}

	budget = 3
	if err := d.ForEachRawWithBudget(&budget, false, visit); err == nil || budget != 0 {
		t.Fatalf("walk accepted an unresolved branch: remaining=%d err=%v", budget, err)
	}

	stop := errors.New("stop")
	budget = 3
	err = d.ForEachRawWithBudget(&budget, false, func([]byte, Slice) error { return stop })
	if !errors.Is(err, stop) || budget != 1 {
		t.Fatalf("early stop: remaining=%d err=%v", budget, err)
	}
}

func TestDictionaryStringStreaming(t *testing.T) {
	var empty *Dictionary
	if empty.String() != "{}" || NewDict(1).String() != "{}" {
		t.Fatal("unexpected empty dictionary format")
	}

	leaf := BeginCell().MustStoreUInt(0, 2).MustStoreUInt(3, 2).MustStoreRef(BeginCell().EndCell()).EndCell()
	fork := BeginCell().MustStoreUInt(0, 2).MustStoreRef(leaf)
	if got := fork.EndCell().AsDict(1).String(); got != "{Corrupted Dict}" {
		t.Fatalf("partial output after error: %q", got)
	}
	pruned := mustCreateLazyPrunedRef(t, lazyRefFromCell(leaf))
	if got := fork.Copy().MustStoreRef(pruned).EndCell().AsDict(1).String(); got != "{\n\tKey 1[0_]: Value 2 bits, 1 refs\n}" {
		t.Fatalf("with pruned branch: %q", got)
	}
	if got := fork.MustStoreRef(leaf).EndCell().AsDict(1).String(); got != "{\n\tKey 1[0_]: Value 2 bits, 1 refs\n\tKey 1[8_]: Value 2 bits, 1 refs\n}" {
		t.Fatalf("full dictionary: %q", got)
	}
}
