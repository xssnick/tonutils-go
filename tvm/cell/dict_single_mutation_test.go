package cell

import (
	"errors"
	"math/rand"
	"strconv"
	"testing"
)

func TestDictionaryEmptyForkMutationResults(t *testing.T) {
	const width = 3
	items := []DictBulkKV{
		{Key: []byte{0x00}, Value: BeginCell().MustStoreUInt(1, 8)},
		{Key: []byte{0x40}, Value: BeginCell().MustStoreUInt(2, 8)},
		{Key: []byte{0x80}, Value: BeginCell().MustStoreUInt(3, 8)},
	}
	d, err := NewDictFromItems(width, items)
	if err != nil {
		t.Fatal(err)
	}
	root := d.AsCell()
	suffixKey := BeginCell().MustStoreUInt(0b111010, 6).ToSlice()
	if err := suffixKey.SkipBits(3); err != nil {
		t.Fatal(err)
	}
	value := BeginCell().MustStoreUInt(4, 8)
	old, changed, err := d.LoadValueAndSetBuilderBySliceKeyWithMode(suffixKey, value, DictSetModeAdd)
	if err != nil || changed || old == nil || old.MustLoadUInt(8) != 2 || d.AsCell() != root {
		t.Fatalf("add existing key: old=%v changed=%v err=%v", old, changed, err)
	}

	old, changed, err = d.LoadValueAndSetBuilderBySliceKeyWithMode(suffixKey, value, DictSetModeReplace)
	if err != nil || !changed || old == nil || old.MustLoadUInt(8) != 2 {
		t.Fatalf("replace: old=%v changed=%v err=%v", old, changed, err)
	}
	var removed Slice
	if err = d.LoadValueAndDeleteBySliceKeyInto(suffixKey, &removed); err != nil || removed.MustLoadUInt(8) != 4 {
		t.Fatalf("delete: removed=%v err=%v", removed, err)
	}
	want, err := NewDictFromItems(width, []DictBulkKV{items[0], items[2]})
	if err != nil || d.AsCell().HashKey() != want.AsCell().HashKey() {
		t.Fatalf("surviving dictionary differs from a fresh bulk build: %v", err)
	}
	root = d.AsCell()
	old, changed, err = d.LoadValueAndSetBuilderBySliceKeyWithMode(suffixKey, value, DictSetModeReplace)
	if err != nil || changed || old != nil || d.AsCell() != root {
		t.Fatalf("replace absent key: old=%v changed=%v err=%v", old, changed, err)
	}
}

func TestDictionaryEmptyForkMutationHonorsChildTrace(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(0, 2).MustStoreUInt(1, 8).EndCell()
	key := BeginCell().MustStoreUInt(0, 1).EndCell()
	failed := errors.New("child load failed")
	trace := NewTrace(TraceHooks{PendingError: func() error { return failed }})
	for _, tc := range []struct {
		name   string
		child  int
		remove bool
	}{
		{"replace", 0, false},
		{"delete", 0, true},
		{"merge-survivor", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			children := [2]*Cell{leaf, leaf}
			children[tc.child] = leaf.WithTrace(trace)
			root := BeginCell().MustStoreUInt(0, 2).MustStoreRef(children[0]).MustStoreRef(children[1]).EndCell()
			d := root.AsDict(1)
			var err error
			if tc.remove {
				err = d.Delete(key)
			} else {
				err = d.Set(key, leaf)
			}
			if !errors.Is(err, failed) || d.AsCell() != root {
				t.Fatalf("err=%v, root unchanged=%v", err, d.AsCell() == root)
			}
		})
	}
}

func BenchmarkDictionarySingleMutation(b *testing.B) {
	const n = 4096
	for _, width := range []uint{64, 256} {
		b.Run(strconv.Itoa(int(width)), func(b *testing.B) {
			rng := rand.New(rand.NewSource(12451))
			keys := make([]*Cell, 2*n)
			items := make([]DictBulkKV, n)
			old := BeginCell().MustStoreUInt(1, 64)
			value := BeginCell().MustStoreUInt(2, 64).EndCell()
			for i := range keys {
				raw := make([]byte, width/8)
				_, _ = rng.Read(raw)
				keys[i] = BeginCell().MustStoreSlice(raw, width).EndCell()
				if i < n {
					items[i] = DictBulkKV{Key: raw, Value: old}
				}
			}
			base, err := NewDictFromItems(width, items)
			if err != nil {
				b.Fatal(err)
			}

			for _, tc := range []struct {
				name   string
				mutate func(d *Dictionary, i int) error
			}{
				{"Replace", func(d *Dictionary, i int) error { return d.Set(keys[i], value) }},
				{"Insert", func(d *Dictionary, i int) error { return d.Set(keys[n+i], value) }},
				{"Delete", func(d *Dictionary, i int) error { return d.Delete(keys[i]) }},
			} {
				b.Run(tc.name, func(b *testing.B) {
					d := *base
					i := 0
					b.ReportAllocs()
					for b.Loop() {
						if err := tc.mutate(&d, i); err != nil {
							b.Fatal(err)
						}
						i++
						if i == n {
							d, i = *base, 0
						}
					}
				})
			}
		})
	}
}
