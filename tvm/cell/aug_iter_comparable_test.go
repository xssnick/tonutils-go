package cell_test

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestAugDictIteratorComparable(t *testing.T) {
	// Pass the augmentation by value. Its function field is not comparable.
	aug := cell.ReadOnlyAugmentation{SkipExtraFn: func(s *cell.Slice) error { return s.SkipBits(8) }}
	key := cell.BeginCell().MustStoreUInt(0, 1).EndCell()
	// Short labels 0100 and 00 encode the one-bit key 0 and the empty suffix.
	leaf := func(label uint64, bits uint, value uint64) *cell.Cell {
		return cell.BeginCell().MustStoreUInt(label, bits).MustStoreUInt(1, 8).MustStoreUInt(value, 8).EndCell()
	}
	fork := cell.BeginCell().MustStoreUInt(0, 2).MustStoreUInt(2, 8).
		MustStoreRef(leaf(0, 2, 7)).MustStoreRef(leaf(0, 2, 9)).EndCell()

	for _, tree := range []struct {
		name string
		root *cell.Cell
	}{{"leaf", leaf(4, 4, 7)}, {"fork", fork}} {
		d := tree.root.AsAugDict(1, aug)
		for _, tc := range []struct {
			name string
			open func() (*cell.AugDictIterator, error)
		}{
			{"IteratorExtra", func() (*cell.AugDictIterator, error) { return d.IteratorExtra(false, false) }},
			{"IteratorExtraAt", func() (*cell.AugDictIterator, error) { return d.IteratorExtraAt(key, false, false, true) }},
			{"AugDictInlineIterator", func() (*cell.AugDictIterator, error) {
				return tree.root.MustBeginParse().AugDictInlineIterator(1, aug, nil, false, false)
			}},
			{"AugDictInlineIteratorAt", func() (*cell.AugDictIterator, error) {
				return tree.root.MustBeginParse().AugDictInlineIteratorAt(1, aug, nil, key, false, false, true)
			}},
		} {
			t.Run(tree.name+"/"+tc.name, func(t *testing.T) {
				it, err := tc.open()
				if err != nil {
					t.Fatal(err)
				}
				// Report comparison and map failures independently at every stage.
				probe := func(name string, ok func() bool) {
					defer func() {
						if p := recover(); p != nil {
							t.Errorf("%s panicked: %v", name, p)
						}
					}()
					if !ok() {
						t.Errorf("%s failed", name)
					}
				}
				check := func(stage string) {
					snapshot := *it
					probe(stage+"/self", func() bool { return *it == *it })
					probe(stage+"/copy", func() bool { return *it == snapshot })
					probe(stage+"/map", func() bool { return map[cell.AugDictIterator]bool{*it: true}[snapshot] })
				}
				check("initial")
				if !it.Next() {
					t.Fatal("first leaf", it.Err())
				}
				check("next")
				moved := *it
				*it = cell.AugDictIterator{}
				it = &moved
				check("moved")
				if tree.root == fork && !it.Next() {
					t.Fatal("second leaf", it.Err())
				}
				if it.Next() || it.Err() != nil {
					t.Fatal("end", it.Err())
				}
				check("exhausted")
				it.Reset()
				check("reset")
			})
		}
	}
}
