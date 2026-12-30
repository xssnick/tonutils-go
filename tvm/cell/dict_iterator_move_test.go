package cell

import "testing"

func TestDictIteratorMoveAfterNext(t *testing.T) {
	const width = 31
	keys := []uint64{0x15555555, 0x25555555, 0x65555555}
	d := NewDict(width)
	aug, err := NewAugDict(width, testMetricAugmentation{})
	if err != nil {
		t.Fatal(err)
	}
	for i, k := range keys {
		key := BeginCell().MustStoreUInt(k, width).EndCell()
		value := BeginCell().MustStoreUInt(uint64(i+1), 8).EndCell()
		// Give both raw iterators the same extra and value bits.
		raw := BeginCell().MustStoreUInt(8, 16).MustStoreUInt(uint64(i+1), 8).EndCell()
		if err := d.Set(key, raw); err != nil {
			t.Fatal(err)
		}
		if err := aug.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}

	for _, mode := range []string{"Into", "Budget", "Augmented"} {
		t.Run(mode, func(t *testing.T) {
			list := make([]DictIterator, 1)
			switch mode {
			case "Into":
				if err := d.IteratorInto(&list[0], false, false); err != nil {
					t.Fatal(err)
				}
			case "Budget":
				budget := DictWalkBudget(12)
				it, err := d.IteratorWithBudget(&budget, false, false)
				if err != nil {
					t.Fatal(err)
				}
				list[0] = *it
			case "Augmented":
				it, err := aug.Iterator(false, false)
				if err != nil {
					t.Fatal(err)
				}
				list[0] = *it
			}
			if list[0].Key() != nil || list[0].Item() != (DictItem{}) {
				t.Fatal("visible before the first advance")
			}
			var saved []DictItem
			for i, k := range keys {
				if !list[0].Next() {
					t.Fatalf("item %d: %v", i, list[0].Err())
				}
				v := list[0].View()
				if got := v.Key.MustLoadUInt(width); got != k || v.Value.MustLoadUInt(24) != uint64(0x801+i) {
					t.Errorf("view %d: got key %x, want %x or value differs", i, got, k)
				}
				// Grow the slice after each item. Only the moved cursor is used.
				list = append(list[:1:1], DictIterator{})
				if got := list[0].Key().MustBeginParse().MustLoadUInt(width); got != k {
					t.Errorf("moved key %d: got %x, want %x", i, got, k)
				}
				saved = append(saved, list[0].Item())
			}
			if list[0].Next() || list[0].Err() != nil {
				t.Fatal("unexpected end state", list[0].Err())
			}
			list[0].Reset()
			if list[0].Key() != nil || list[0].Item() != (DictItem{}) || !list[0].Next() ||
				list[0].Key().MustBeginParse().MustLoadUInt(width) != keys[0] {
				t.Fatal("reset did not restart at the first key", list[0].Err())
			}
			for i, item := range saved {
				if item.Key.MustBeginParse().MustLoadUInt(width) != keys[i] || item.Value.MustLoadUInt(24) != uint64(0x801+i) {
					t.Errorf("retained item %d changed", i)
				}
			}
		})
	}

	t.Run("Extra", func(t *testing.T) {
		it, err := aug.IteratorExtra(false, false)
		if err != nil {
			t.Fatal(err)
		}
		list := []AugDictIterator{*it}
		var saved []AugDictItem
		for i, k := range keys {
			if !list[0].Next() {
				t.Fatalf("item %d: %v", i, list[0].Err())
			}
			v := list[0].View()
			if v.Key.MustLoadUInt(width) != k || v.Extra.MustLoadUInt(16) != 8 || v.Value.MustLoadUInt(8) != uint64(i+1) {
				t.Fatalf("unexpected view %d", i)
			}
			list = append(list[:1:1], AugDictIterator{})
			if list[0].Key().MustBeginParse().MustLoadUInt(width) != k {
				t.Fatalf("unexpected moved key %d", i)
			}
			saved = append(saved, list[0].Item())
		}
		if list[0].Next() || list[0].Err() != nil {
			t.Fatal("unexpected end state", list[0].Err())
		}
		list[0].Reset()
		if list[0].Key() != nil || list[0].Item() != (AugDictItem{}) || !list[0].Next() ||
			list[0].Key().MustBeginParse().MustLoadUInt(width) != keys[0] {
			t.Fatal("reset did not restart at the first key", list[0].Err())
		}
		for i, item := range saved {
			if item.Key.MustBeginParse().MustLoadUInt(width) != keys[i] || item.Extra.MustLoadUInt(16) != 8 || item.Value.MustLoadUInt(8) != uint64(i+1) {
				t.Errorf("retained decomposed item %d changed", i)
			}
		}
	})
}
