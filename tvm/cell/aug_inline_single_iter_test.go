package cell

import (
	"errors"
	"testing"
)

func TestAugInlineSingleIterator(t *testing.T) {
	for _, width := range []uint{0, 1, 7, 8, 11, 63, 64, 65, 91, 256} {
		for _, pos := range []uint{0, width / 2, width} {
			d, err := NewAugDict(width, testRefValueAug{})
			if err != nil {
				t.Fatal(err)
			}
			value := BeginCell().MustStoreRef(BeginCell().MustStoreUInt(93, 8).EndCell()).EndCell()
			key := wideTransitionKey(pos, width)
			if err = d.Set(key, value); err != nil {
				t.Fatal(err)
			}
			root := buildInlineAugDictCell(t, d)
			run := func(stop bool) *AugDictIterator {
				s := root.MustBeginParse()
				s.MustLoadUInt(20)
				calls := 0
				sentinel := errors.New("stop at leaf")
				skip := ReadOnlyAugmentation{SkipExtraFn: func(c *Slice) error {
					calls++
					if stop && calls == 2 {
						return sentinel
					}
					return c.SkipBits(8)
				}}
				it, err := s.AugDictInlineIterator(width, skip, skipOneRefValue, true, true)
				if err != nil || calls != 1 || s.BitsLeft() != 0 || s.RefsNum() != 1 || it.Key() != nil || it.Value() != nil || it.Extra() != nil {
					t.Fatalf("width=%d count=%d err=%v", width, calls, err)
				}
				if stop {
					if it.Next() || it.Err() != sentinel || calls != 2 || it.Key() != nil {
						t.Fatalf("error: %v", it.Err())
					}
					return it
				}
				if !it.Next() || calls != 2 {
					t.Fatalf("first item: %v", it.Err())
				}
				view := it.View()
				if view.Key.BaseCell().HashKey() != key.HashKey() || view.Key.MustToCell().HashKey() != key.HashKey() || view.Key.BitsLeft() != width || view.Key.RefsNum() != 0 || view.Extra.MustLoadUInt(8) != 1 || view.Value.MustToCell().HashKey() != value.HashKey() {
					t.Fatalf("borrowed width=%d pos=%d", width, pos)
				}
				item := it.Item()
				if it.Next() || it.Err() != nil || it.Item() != item || it.Key().HashKey() != key.HashKey() || it.Extra().MustLoadUInt(8) != 1 || it.Value().MustToCell().HashKey() != value.HashKey() {
					t.Fatalf("owned width=%d pos=%d", width, pos)
				}
				it.Reset()
				if it.Next() || it.Err() != nil || it.Key() != nil || item.Key.HashKey() != key.HashKey() {
					t.Fatal("reset")
				}
				return it
			}
			run(false)
			run(true)
			c := root.MustBeginParse()
			c.MustLoadUInt(20)
			blank, err := c.AugDictInlineIterator(width, testRefValueAug{}, skipOneRefValue, false, false)
			if err != nil {
				t.Fatal(err)
			}
			blank.Reset()
			if blank.Next() || blank.Err() != nil {
				t.Fatal("reset before first item")
			}
		}
	}
}
