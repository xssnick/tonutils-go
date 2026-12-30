package cell

import (
	"errors"
	"testing"
)

func TestExtraValueViewOwnershipAndStop(t *testing.T) {
	var empty *AugmentedDictionary
	cb := func(v, e Slice) (bool, error) { t.Fatal("empty dictionary"); return false, nil }
	if err := empty.ForEachValueExtraView(cb); err != nil {
		t.Fatal(err)
	}
	d, err := NewAugDict(16, testMetricAugmentation{})
	if err != nil {
		t.Fatal(err)
	}
	if err = d.ForEachValueExtraView(cb); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 160; i++ {
		if err = d.SetBuilderByBytesKey([]byte{0, byte(i)}, BeginCell().MustStoreUInt(uint64(i), 16).MustStoreRef(BeginCell().EndCell())); err != nil {
			t.Fatal(err)
		}
	}
	if err = d.ForEachValueExtraView(nil); err != nil {
		t.Fatal(err)
	}
	var saved [][2]Slice
	var ptrs [][2]*Slice
	if err := d.ForEachValueExtra(func(v, e *Slice) (bool, error) { ptrs = append(ptrs, [2]*Slice{v, e}); return true, nil }); err != nil {
		t.Fatal(err)
	}
	err = d.ForEachValueExtraView(func(v, e Slice) (bool, error) {
		saved = append(saved, [2]Slice{v, e})
		v.MustLoadUInt(16)
		e.MustLoadUInt(16)
		return true, nil
	})
	if err != nil || len(saved) != 160 || len(ptrs) != 160 {
		t.Fatal(len(saved), len(ptrs), err)
	}
	for i, p := range ptrs {
		if *p[0] != saved[i][0] || *p[1] != saved[i][1] {
			t.Fatal(i)
		}
		if p[0].MustLoadUInt(16) != uint64(i) || p[1].MustLoadUInt(16) != 273 || saved[i][0].MustLoadUInt(16) != uint64(i) || saved[i][1].MustLoadUInt(16) != 273 {
			t.Fatal(i)
		}
	}
	stop := errors.New("early exit")
	for _, want := range []error{stop, nil} {
		n := 0
		err = d.ForEachValueExtraView(func(v, e Slice) (bool, error) {
			n++
			if n == 5 {
				return false, want
			}
			return true, nil
		})
		if err != want || n != 5 {
			t.Fatal(n, err)
		}
	}
	root := d.root.copy()
	root.refs[1], _ = dictReuseLazyRoot(t, root.refs[1])
	d.root = root
	seen := 0
	if err = d.ForEachValueExtraView(func(v, e Slice) (bool, error) { seen++; return true, nil }); err != nil || seen != 160 {
		t.Fatal(seen, err)
	}
	d.root = BeginCell().MustStoreUInt(6, 3).MustStoreUInt(16, 5).EndCell()
	if err = d.ForEachValueExtraView(cb); err == nil {
		t.Fatal("truncated extra")
	}
}
