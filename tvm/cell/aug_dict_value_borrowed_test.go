package cell

import (
	"bytes"
	"errors"
	"slices"
	"testing"
)

func TestAugmentedDictionary_ForEachValueBorrowed(t *testing.T) {
	dict := mustBuildTestAugDict(t, 0xff, 0, 0x80, 1)
	lazy, _, recorder := bulkLoadedLazyDict(t, dict, nil)
	want := []uint64{1, 2, 129, 256}

	for _, d := range []*AugmentedDictionary{dict, lazy} {
		var got []uint64
		err := d.ForEachValueBorrowed(func(value Slice) error {
			if value.BitsLeft() != 16 || value.RefsNum() != 0 {
				t.Fatalf("unexpected value: %d bits, %d refs", value.BitsLeft(), value.RefsNum())
			}
			got = append(got, value.MustLoadUInt(16))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	}

	if len(recorder.path) == 0 {
		t.Fatal("lazy walk did not report cell loads")
	}
}

func TestAugmentedDictionary_ForEachValueBorrowedRefExtra(t *testing.T) {
	dict, err := NewAugDict(256, refExtraAugmentation{})
	if err != nil {
		t.Fatal(err)
	}

	for _, n := range []byte{0xff, 0x80, 0, 1} {
		key := BeginCell().MustStoreSlice(bytes.Repeat([]byte{n}, 32), 256).EndCell()
		ref := BeginCell().MustStoreUInt(uint64(n)+1, 16).EndCell()
		value := BeginCell().MustStoreUInt(uint64(n), 8).MustStoreRef(ref).EndCell()
		if err = dict.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}

	var got []byte
	err = dict.ForEachValueBorrowed(func(value Slice) error {
		if value.BitsLeft() != 8 || value.RefsNum() != 1 {
			t.Fatalf("unexpected value: %d bits, %d refs", value.BitsLeft(), value.RefsNum())
		}
		n := value.MustLoadUInt(8)
		ref, err := loadRefUInt16(&value)
		if err != nil {
			return err
		}
		if ref != n+1 {
			t.Fatalf("value %d: got ref %d, want %d", n, ref, n+1)
		}
		got = append(got, byte(n))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []byte{0, 1, 0x80, 0xff}; !bytes.Equal(got, want) {
		t.Fatalf("got %x, want %x", got, want)
	}
}

func TestAugmentedDictionary_ForEachValueBorrowedEmpty(t *testing.T) {
	for _, d := range []*AugmentedDictionary{nil, mustBuildTestAugDict(t)} {
		err := d.ForEachValueBorrowed(func(Slice) error {
			t.Fatal("visited a value in an empty dictionary")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	if err := mustBuildTestAugDict(t, 1).ForEachValueBorrowed(nil); err != nil {
		t.Fatal(err)
	}
}

func TestAugmentedDictionary_ForEachValueBorrowedErrors(t *testing.T) {
	dict := mustBuildTestAugDict(t, 1, 2, 3)
	stop := errors.New("stop")
	visits := 0
	err := dict.ForEachValueBorrowed(func(Slice) error {
		visits++
		if visits == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || visits != 2 {
		t.Fatalf("callback error: got %v after %d visits", err, visits)
	}

	unexpected := func(Slice) error {
		t.Fatal("visited a value after a walk error")
		return nil
	}
	trace, loads := pendingErrorAfterLoads(1, stop)
	err = dict.CopyWithTrace(trace).ForEachValueBorrowed(unexpected)
	if !errors.Is(err, stop) || loads() != 1 {
		t.Fatalf("trace error: got %v after %d loads", err, loads())
	}

	boundary := prunedTwinForTest(t, dict.RootCell()).AsAugDict(8, testMetricAugmentation{})
	if err = boundary.ForEachValueBorrowed(unexpected); !errors.Is(err, ErrDictHasSpecialCells) {
		t.Fatalf("pruned root: %v", err)
	}

	label := BeginCell().MustStoreUInt(0, 2).EndCell()
	if err = label.AsAugDict(0, testMetricAugmentation{}).ForEachValueBorrowed(unexpected); err == nil {
		t.Fatal("accepted a leaf without its augmentation")
	}
	if err = label.AsAugDict(1, testMetricAugmentation{}).ForEachValueBorrowed(unexpected); err == nil {
		t.Fatal("accepted a fork without its children")
	}
}

func BenchmarkAugmentedDictionaryForEachValueBorrowed(b *testing.B) {
	dict := borrowedIntoBenchmarkAugDict(b, 4096)

	b.Run("ForEachBorrowed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var sum uint64
			err := dict.ForEachBorrowed(false, false, func(item AugDictItemView) error {
				sum += item.Value.MustLoadUInt(16)
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
			borrowedIntoBenchmarkUintSink = sum
		}
	})

	b.Run("ForEachValueBorrowed", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var sum uint64
			err := dict.ForEachValueBorrowed(func(value Slice) error {
				sum += value.MustLoadUInt(16)
				return nil
			})
			if err != nil {
				b.Fatal(err)
			}
			borrowedIntoBenchmarkUintSink = sum
		}
	})
}
