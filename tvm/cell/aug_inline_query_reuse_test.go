package cell

import "testing"

func TestAugInlineExactSeekReusedQuery(t *testing.T) {
	// hml_long with an 8-bit key, a one-bit augmentation and an 8-bit value.
	root := BeginCell().MustStoreUInt(2, 2).MustStoreUInt(8, 4).
		MustStoreUInt(7, 8).MustStoreUInt(1, 1).MustStoreUInt(42, 8).EndCell()
	aug := ReadOnlyAugmentation{SkipExtraFn: func(s *Slice) error { return s.SkipBits(1) }}
	want := BeginCell().MustStoreUInt(7, 8).EndCell()
	next, err := BeginCell().MustStoreUInt(8, 8).EndCell().MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}

	for _, stage := range []string{"before_next", "after_next"} {
		t.Run(stage, func(t *testing.T) {
			query := BeginCell().MustStoreUInt(7, 8).EndCell()
			s := root.MustBeginParse()
			it, err := s.AugDictInlineIteratorAt(8, aug, nil, query, false, false, true)
			if err != nil {
				t.Fatal(err)
			}
			if stage == "before_next" {
				if err = query.UnmarshalJSON(next); err != nil {
					t.Fatal(err)
				}
			}

			if !it.Next() {
				t.Fatalf("missing single leaf: %v", it.Err())
			}
			view := it.View()
			key, base, owned := it.Key(), view.Key.BaseCell(), view.Key.MustToCell()
			if stage == "after_next" {
				if err = query.UnmarshalJSON(next); err != nil {
					t.Fatal(err)
				}
			}

			if got := view.Key.MustLoadUInt(8); got != 7 {
				t.Fatalf("view key = %d, want 7", got)
			}
			if view.Extra.MustLoadUInt(1) != 1 || view.Value.MustLoadUInt(8) != 42 {
				t.Fatal("wrong extra or value")
			}
			check := func() {
				t.Helper()
				for _, got := range []*Cell{key, base, owned} {
					if got.HashKey() != want.HashKey() || got.MustBeginParse().MustLoadUInt(8) != 7 {
						t.Fatal("a retained key changed after reusing the search variable")
					}
				}
			}
			check()
			if it.Next() || it.Err() != nil {
				t.Fatalf("unexpected iterator completion: %v", it.Err())
			}
			it.Reset()
			if it.Key() != nil || it.Next() || it.Err() != nil {
				t.Fatal("reset replayed the inline root")
			}
			check()
		})
	}
}
