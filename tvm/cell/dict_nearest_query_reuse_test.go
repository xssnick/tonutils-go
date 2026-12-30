package cell

import "testing"

func TestNearestExactReusedQuery(t *testing.T) {
	want := BeginCell().MustStoreUInt(7, 8).EndCell()
	value := BeginCell().MustStoreRef(BeginCell().MustStoreUInt(42, 8).EndCell()).EndCell()
	d := NewDict(8)
	if err := d.Set(want, value); err != nil {
		t.Fatal(err)
	}
	aug, err := NewAugDict(8, testRefValueAug{})
	if err != nil {
		t.Fatal(err)
	}
	if err = aug.Set(want, value); err != nil {
		t.Fatal(err)
	}

	query := BeginCell().MustStoreUInt(7, 8).EndCell()
	plainKey, plain, err := d.LookupNearestKey(query, true, true, false)
	if err != nil {
		t.Fatal(err)
	}
	rawKey, raw, err := aug.LookupNearestKey(query, false, true, true)
	if err != nil {
		t.Fatal(err)
	}
	augKey, body, extra, err := aug.LookupNearestKeyExtra(query, true, true, false)
	if err != nil {
		t.Fatal(err)
	}

	next, err := BeginCell().MustStoreUInt(8, 8).EndCell().MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err = query.UnmarshalJSON(next); err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]*Cell{"plain": plainKey, "raw": rawKey, "decomposed": augKey} {
		if got.HashKey() != want.HashKey() || got.MustBeginParse().MustLoadUInt(8) != 7 {
			t.Errorf("%s key changed after reusing the search variable", name)
		}
	}
	if raw.MustLoadUInt(8) != 1 || extra.MustLoadUInt(8) != 1 {
		t.Fatal("wrong extra")
	}
	for _, v := range []*Slice{plain, raw, body} {
		if v.MustToCell().HashKey() != value.HashKey() {
			t.Fatal("wrong value")
		}
	}
}
