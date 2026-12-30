package cell

import (
	"errors"
	"testing"
)

// Put a right sibling at each level down the path to the zero key.
// The walk crosses several stack boundaries before its first callback.
func TestDictDeepLeafWalk(t *testing.T) {
	const width = 96
	d := NewDict(width)
	aug, err := NewAugDict(width, testMetricAugmentation{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= width; i++ {
		var key [width / 8]byte
		if i != 0 {
			key[len(key)-1-(i-1)/8] = 1 << ((i - 1) & 7)
		}
		next := BeginCell().MustStoreUInt(uint64(i), 16)
		if err := d.SetBuilderByBytesKey(key[:], BeginCell().MustStoreRef(next.EndCell())); err != nil {
			t.Fatal(i, err)
		}
		if err := aug.SetBuilderByBytesKey(key[:], next); err != nil {
			t.Fatal(i, err)
		}
	}
	if n, err := aug.Count(); err != nil || n != width+1 {
		t.Fatal("count", n, err)
	}
	if n, err := d.ForEachRefValue(nil); err != nil || n != width+1 {
		t.Fatal("refs", n, err)
	}
	stop := errors.New("stop")
	for _, limit := range []int{1, 15, 16, 17, 31, 32, 33, 63, 64, 65, width + 1} {
		seen := 0
		_, err := d.ForEachRefValue(func(v *Cell) error {
			if got := v.MustBeginParse().MustLoadUInt(16); got != uint64(seen) {
				t.Fatalf("ref %d: %d", seen, got)
			}
			seen++
			if seen == limit {
				return stop
			}
			return nil
		})
		if err != stop || seen != limit {
			t.Fatalf("refs: limit=%d seen=%d err=%v", limit, seen, err)
		}
		for _, fail := range []error{stop, nil} {
			seen = 0
			err = aug.ForEachValueExtraView(func(value, extra Slice) (bool, error) {
				if got := value.MustLoadUInt(16); got != uint64(seen) || extra.MustLoadUInt(16) != 16 {
					t.Fatalf("value %d: %d", seen, got)
				}
				seen++
				if seen == limit {
					return false, fail
				}
				return true, nil
			})
			if err != fail || seen != limit {
				t.Fatalf("extra: limit=%d seen=%d err=%v", limit, seen, err)
			}
		}
	}
}
