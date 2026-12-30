package cell

import (
	"errors"
	"testing"
)

func TestAugDictIteratorKeepsSkipperErrorUntilReset(t *testing.T) {
	d := borrowedIntoBuildAugDict(t)
	original := d.aug
	stop := errors.New("stop reading augmentation")
	seen := 0
	d.aug = ReadOnlyAugmentation{SkipExtraFn: func(s *Slice) error {
		seen++
		if seen == 2 {
			return stop
		}
		return original.SkipExtra(s)
	}}
	it, err := d.IteratorExtra(false, false)
	if err != nil {
		t.Fatal(err)
	}
	if !it.Next() {
		t.Fatal(it.Err())
	}
	first := it.Item()
	for i := range 3 {
		if it.Next() || !errors.Is(it.Err(), stop) || seen != 2 || it.Key() != nil {
			t.Fatalf("Next after error #%d: err=%v, read %d extras", i, it.Err(), seen)
		}
	}
	it.Reset()
	if it.Err() != nil || !it.Next() || it.Key().HashKey() != first.Key.HashKey() {
		t.Fatalf("reset: %v", it.Err())
	}
}

func TestAugInlineIteratorKeepsSkipperError(t *testing.T) {
	// hml_long, the 8-bit key, a 1-bit augmentation and an 8-bit value.
	root := BeginCell().MustStoreUInt(2, 2).MustStoreUInt(8, 4).
		MustStoreUInt(7, 8).MustStoreUInt(1, 1).MustStoreUInt(42, 8).EndCell()
	key := BeginCell().MustStoreUInt(7, 8).EndCell()
	stop := errors.New("stop at leaf")
	for _, seek := range []bool{false, true} {
		calls := 0
		aug := ReadOnlyAugmentation{SkipExtraFn: func(s *Slice) error {
			calls++
			if calls == 2 {
				return stop
			}
			return s.SkipBits(1)
		}}
		s := root.MustBeginParse()
		var it *AugDictIterator
		var err error
		if seek {
			it, err = s.AugDictInlineIteratorAt(8, aug, nil, key, false, false, true)
		} else {
			it, err = s.AugDictInlineIterator(8, aug, nil, false, false)
		}
		if err != nil || calls != 1 {
			t.Fatalf("seek=%t: open: calls=%d err=%v", seek, calls, err)
		}
		for i := 1; i <= 2; i++ {
			if it.Next() || !errors.Is(it.Err(), stop) || calls != 2 || it.Key() != nil {
				t.Errorf("seek=%t: Next #%d: calls=%d err=%v", seek, i, calls, it.Err())
				break
			}
		}
	}
}
