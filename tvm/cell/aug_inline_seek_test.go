package cell

import "testing"

func TestAugInlineSeekSingle(t *testing.T) {
	ref := BeginCell().MustStoreUInt(0x99, 8).EndCell()
	val := BeginCell().MustStoreRef(ref).EndCell()
	for _, width := range []uint{0, 1, 2, 7, 8, 9, 16, 31, 32, 55, 56, 57, 60, 63, 64, 65, 91, 256, 512, 960} {
		for _, split := range []uint{0, width / 2, width} {
			d, err := NewAugDict(width, testRefValueAug{})
			if err != nil {
				t.Fatal(err)
			}
			k := wideTransitionKey(split, width)
			if err = d.Set(k, val); err != nil {
				t.Fatal(err)
			}
			for off := uint(0); off < 8; off++ {
				root := BeginCell().MustStoreUInt(0, off).MustStoreRef(ref).
					MustStoreBuilder(d.RootCell().ToBuilder()).MustStoreUInt(7, 3).MustStoreRef(ref).EndCell()
				for _, rev := range []bool{false, true} {
					for _, sgnd := range []bool{false, true} {
						for _, eq := range []bool{false, true} {
							for _, p := range []uint{0, width / 2, width} {
								target := wideTransitionKey(p, width)
								cmp := compareKeyCells(k, target, sgnd)
								expect := cmp == 0 && eq || cmp < 0 && rev || cmp > 0 && !rev
								var loads int
								trace := NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }})
								s := root.MustBeginParse()
								s.SkipFirst(off, 1)
								it, e := s.AugDictInlineIteratorAt(width, testRefValueAug{}, skipOneRefValue, target.WithTrace(trace), rev, sgnd, eq)
								if e != nil || loads != 1 || s.BitsLeft() != 3 || s.RefsNum() != 1 || it.Key() != nil {
									t.Fatalf("width=%d offset=%d consumed the wrong prefix, loads %d, err=%v", width, off, loads, e)
								}
								if got := it.Next(); got != expect {
									t.Fatalf("width=%d pos=%d target=%d rev=%v signed=%v eq=%v got %v want %v", width, split, p, rev, sgnd, eq, got, expect)
								}
								if expect {
									v := it.View()
									if v.Key.BaseCell().HashKey() != k.HashKey() || v.Value.MustToCell().HashKey() != val.HashKey() || v.Extra.MustLoadUInt(8) != 1 || it.Key().HashKey() != k.HashKey() {
										t.Fatal("wrong key, extra or transaction")
									}
								}
								if it.Next() || it.Err() != nil {
									t.Fatal("unexpected successor", it.Err())
								}
								it.Reset()
								if it.Key() != nil || it.Next() || it.Err() != nil {
									t.Fatal("inline reset must not replay the parent")
								}
							}
						}
					}
				}
			}
		}
	}
}

func TestAugInlineExactKeyOwnership(t *testing.T) {
	val := BeginCell().MustStoreRef(BeginCell().EndCell()).EndCell()
	for _, width := range []uint{0, 1, 8, 63, 64, 65, 256, 960} {
		key := wideTransitionKey(width/2, width)
		d, err := NewAugDict(width, testRefValueAug{})
		if err != nil {
			t.Fatal(err)
		}
		if err = d.Set(key, val); err != nil {
			t.Fatal(err)
		}
		refKey := key.ToBuilder().MustStoreRef(val).EndCell()
		loads := 0
		traced := key.WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }}))
		scratch := &Cell{data: append([]byte(nil), key.data...), bitsSz: key.bitsSz}
		for _, query := range []*Cell{key, refKey, traced, scratch} {
			s := d.RootCell().MustBeginParse()
			it, e := s.AugDictInlineIteratorAt(width, testRefValueAug{}, skipOneRefValue, query, false, false, true)
			if e != nil || !it.Next() {
				t.Fatalf("width %d seek: %v", width, e)
			}
			if query == scratch && len(query.data) > 0 {
				query.data[0] ^= 0x80
			}
			v := it.View()
			got, base := it.Key(), v.Key.BaseCell()
			if got == query || base == query || v.Key.RefsNum() != 0 || got.Trace() != nil ||
				base.HashKey() != key.HashKey() || got.HashKey() != key.HashKey() || v.Value.MustToCell().HashKey() != val.HashKey() {
				t.Fatalf("width %d leaked references, a trace or temporary key storage", width)
			}
			if it.Next() || it.Err() != nil {
				t.Fatalf("width %d completion: %v", width, it.Err())
			}
			it.Reset()
			if it.Key() != nil || it.Next() || got.HashKey() != key.HashKey() {
				t.Fatalf("width %d invalidated the key on reset", width)
			}
		}
		if loads != 1 {
			t.Fatalf("width %d got %d traced loads, want 1", width, loads)
		}
	}
}
