package cell

import (
	"errors"
	"strings"
	"testing"
)

type failEditAt struct {
	testRefValueAug
	stop      error
	at, calls int
}

func (a *failEditAt) CombineExtra(l, r *Slice, dst *Builder) error {
	a.calls++
	if a.calls == a.at {
		return a.stop
	}
	return a.testRefValueAug.CombineExtra(l, r, dst)
}

func TestAugEditPath(t *testing.T) {
	// More than 64 consecutive forks force both a new key window and a
	// growing path. All-zero and all-one suffixes exercise hml_same.
	const width = 113
	a := new(failEditAt)
	d, err := NewAugDict(width, a)
	if err != nil {
		t.Fatal(err)
	}
	payload := func(i int) *Cell {
		p := BeginCell().MustStoreUInt(uint64(i), 16).EndCell()
		return BeginCell().MustStoreRef(p).EndCell()
	}
	for i := 0; i <= width; i++ {
		if err = d.Set(wideTransitionKey(uint(i), width), payload(i)); err != nil {
			t.Fatal(i, err)
		}
	}
	wrapper := func(x *AugmentedDictionary) Hash {
		w, err := x.ToCell()
		if err != nil {
			t.Fatal(err)
		}
		return w.HashKey()
	}
	before := wrapper(d)
	key := wideTransitionKey(width, width)
	for _, mode := range []string{"eager", "trace", "lazy"} {
		t.Run(mode, func(t *testing.T) {
			x := d.Copy()
			var stats *augmentedTraceCounters
			switch mode {
			case "trace":
				tr, c := newAugmentedTraceCounters()
				stats = c
				x = d.CopyWithTrace(tr)
			case "lazy":
				x.root = newPreparedLoader(d.root).lazyRoot(d.root)
			}
			if ok, err := x.SetWithMode(key, payload(500), DictSetModeAdd); err != nil || ok || wrapper(x) != before {
				t.Fatal("duplicate", ok, err)
			}
			for shift := uint(0); shift < 8; shift++ {
				k := BeginCell().MustStoreUInt(0, shift).MustStoreSlice(key.data, width).MustStoreUInt(7, 3).EndCell().MustBeginParse()
				if err := k.SkipBits(shift); err != nil {
					t.Fatal(err)
				}
				initial := *k
				if ok, err := x.SetBuilderBySliceKeyWithMode(k, payload(500).ToBuilder(), DictSetModeReplace); err != nil || !ok || wrapper(x) == before || !x.ValidateAll() {
					t.Fatal("replace", shift, err)
				}
				var v, extra Slice
				if err := x.LoadValueExtraAndDeleteBySliceKeyInto(k, &v, &extra); err != nil || extra.MustLoadUInt(8) != 1 || !x.ValidateAll() {
					t.Fatal("remove", shift, err)
				}
				ref, err := v.LoadRefCell()
				if err != nil || ref.MustBeginParse().MustLoadUInt(16) != 500 || *k != initial {
					t.Fatal("value or input changed", err)
				}
				if err = x.LoadValueExtraAndDeleteBySliceKeyInto(k, &v, &extra); !errors.Is(err, ErrNoSuchKeyInDict) {
					t.Fatal("expected miss", err)
				}
				if ok, err := x.SetWithMode(key, payload(width), DictSetModeAdd); err != nil || !ok || wrapper(x) != before || !x.ValidateAll() {
					t.Fatal("restore", shift, err)
				}
				if wrapper(d) != before {
					t.Fatal("old dictionary changed")
				}
			}
			if stats != nil && (stats.loads == 0 || stats.creates == 0) {
				t.Fatal("missing trace", stats)
			}
		})
	}
	a.stop = errors.New("combine failure")
	for _, at := range []int{1, 15, 16, 17, 32, 63, 64, 65, width} {
		a.calls, a.at = 0, at
		err := d.Set(key, payload(999))
		if !errors.Is(err, a.stop) || a.calls != at || strings.Count(err.Error(), "failed to dive into 0 ref of branch") != width-at || wrapper(d) != before {
			t.Fatalf("failure at %d, root or error path changed: %v", at, err)
		}
	}
	a.at = 0
	loader := newPreparedLoader(d.root)
	loader.missing[d.root.refs[1].HashKey()] = true
	x := d.Copy()
	x.root = loader.lazyRoot(d.root)
	// A duplicate must not look at the sibling. An actual update must.
	if ok, err := x.SetWithMode(key, payload(7), DictSetModeAdd); err != nil || ok {
		t.Fatal("duplicate touched a sibling", err)
	}
	if err := x.Set(key, payload(7)); !errors.Is(err, ErrLazyRefNotFound) || wrapper(x) != before {
		t.Fatal("missing sibling", err)
	}
	if !d.ValidateAll() || wrapper(d) != before {
		t.Fatal("source changed on failure")
	}
}
