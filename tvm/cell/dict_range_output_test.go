package cell

import (
	"errors"
	"math/rand"
	"testing"
)

type rangeCaptureAug struct {
	testMetricAugmentation
	calls, fail int
	err         error
	budget      *DictWalkBudget
	left        DictWalkBudget
	t           *testing.T
}

func (a *rangeCaptureAug) SkipExtra(v *Slice) error {
	a.calls++
	if a.budget != nil && *a.budget != a.left {
		a.t.Fatalf("skipper at remaining budget %d, want %d", *a.budget, a.left)
	}
	if a.calls == a.fail {
		return a.err
	}
	return a.testMetricAugmentation.SkipExtra(v)
}

func TestRangeExtraPhases(t *testing.T) {
	for _, width := range []uint{9, 64, 255, 256, 352, 881} {
		d, err := NewAugDict(width, testMetricAugmentation{})
		if err != nil {
			t.Fatal(err)
		}
		for i, key := range uniqueRawAugKeys(rand.New(rand.NewSource(441)), width, 65) {
			if err = d.SetBuilderByBytesKey(key, BeginCell().MustStoreUInt(uint64(i), 16).MustStoreRef(BeginCell().EndCell())); err != nil {
				t.Fatal(err)
			}
		}
		for _, rev := range []bool{false, true} {
			for _, signed := range []bool{false, true} {
				raw, err := d.Range(rev, signed)
				if err != nil {
					t.Fatal(err)
				}
				for _, trace := range []bool{false, true} {
					a := &rangeCaptureAug{t: t, err: errors.New("skipper failed")}
					c := d.Copy()
					c.aug = a
					hits := 0
					if trace {
						c.root = c.root.copy()
						c.root.refs[1] = c.root.refs[1].WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { hits++ }}))
					}
					for _, units := range []DictWalkBudget{0, 1, 7, 128, 129, 130, DefaultDictWalkBudget} {
						a.calls = 0
						budget := units
						a.budget = &budget
						a.left = units - 129
						got, err := c.RangeExtraWithBudget(&budget, rev, signed)
						if units < 129 {
							if !errors.Is(err, ErrDictWalkLimit) || len(got) != 0 || a.calls != 0 || budget != 0 {
								t.Fatal(units, err, len(got), a.calls, budget)
							}
							continue
						}
						if err != nil || len(got) != len(raw) || budget != a.left || a.calls != len(raw) || trace && hits == 0 {
							t.Fatal(units, err, len(got), a.calls, budget)
						}
						for i, item := range got {
							want := *raw[i].Value
							if item.Key.HashKey() != raw[i].Key.HashKey() || item.Extra.BitsLeft() != 16 || item.Extra.MustLoadUInt(16) != want.MustLoadUInt(16) || item.Value.MustLoadUInt(16) != want.MustLoadUInt(16) || item.Value.RefsNum() != 1 {
								t.Fatal(width, i)
							}
						}
					}
					a.calls = 0
					a.fail = 17
					a.budget = nil
					got, err := c.RangeExtra(rev, signed)
					if err != a.err || a.calls != 17 || got != nil {
						t.Fatal(err, a.calls, len(got))
					}
				}
			}
		}
	}
}

func TestDictLoadedKeysAreIndependent(t *testing.T) {
	for _, n := range []uint{1, 7, 16, 63, 64, 65, 127, 128, 129, 193, 248, 255, 256, 257, 320, 352, 384, 385, 881} {
		d := NewDict(n)
		keys := uniqueRawAugKeys(rand.New(rand.NewSource(442)), n, 1<<min(n, 5))
		for i, k := range keys {
			if err := d.SetBuilderByBytesKey(k, BeginCell().MustStoreUInt(uint64(i), 8)); err != nil {
				t.Fatal(err)
			}
		}
		got, err := d.LoadAll()
		if err != nil || len(got) != len(keys) {
			t.Fatal(n, err)
		}
		for _, v := range got {
			k := keys[v.Value.MustLoadUInt(8)]
			expected := BeginCell().MustStoreSlice(k, n).EndCell()
			c := v.Key.BaseCell()
			if c.HashKey() != expected.HashKey() || c.bitsSz != uint16(n) || len(c.data) != cap(c.data) {
				t.Fatal(n)
			}
			_ = v.Key.MustLoadUInt(1)
			if c.HashKey() != expected.HashKey() {
				t.Fatal("cursor changed an owned key", n)
			}
		}
	}
}

func TestRangeCapacityBound(t *testing.T) {
	d := NewDict(16)
	for i := range 64 {
		if err := d.SetBuilderByUintKey(uint64(i), BeginCell()); err != nil {
			t.Fatal(err)
		}
	}
	b := DictWalkBudget(127)
	if n := dictRangeCapacity(d.root, 16, &b); n != 64 || b != 127 {
		t.Fatal(n, b)
	}
	b = 126
	if n := dictRangeCapacity(d.root, 16, &b); n != 0 || b != 126 {
		t.Fatal(n, b)
	}
	b = DefaultDictWalkBudget
	root := d.root.copy()
	loads := 0
	root.refs[0] = root.refs[0].WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }}))
	if n := dictRangeCapacity(root, 16, &b); n != 0 || loads != 0 {
		t.Fatal(n, loads)
	}
	lazy, requests := dictReuseLazyRoot(t, d.root.refs[1])
	root = d.root.copy()
	root.refs[1] = lazy
	if n := dictRangeCapacity(root, 16, &b); n != 0 || len(requests.snapshot()) != 0 {
		t.Fatal(n, requests.snapshot())
	}
	if x, err := root.AsDict(16).Range(false, false); err != nil || len(x) != 64 || len(requests.snapshot()) == 0 {
		t.Fatal(len(x), err)
	}
	// This short DAG has many more logical entries than a capacity hint needs.
	root = BeginCell().MustStoreUInt(0, 2).EndCell()
	for range 24 {
		root = BeginCell().MustStoreUInt(0, 2).MustStoreRef(root).MustStoreRef(root).EndCell()
	}
	if n := dictRangeCapacity(root, 24, &b); n != 0 || b != DefaultDictWalkBudget {
		t.Fatal(n, b)
	}
}
