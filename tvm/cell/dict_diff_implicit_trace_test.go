package cell

import (
	"errors"
	"slices"
	"testing"
)

// For two dictionaries with one shared hook, an omitted OnChild is
// equivalent to a hook that always returns its own trace.
func TestDiffTraceImplicitChild(t *testing.T) {
	old, err := NewAugDict(16, testRefValueAug{})
	if err != nil {
		t.Fatal(err)
	}
	put := func(d *AugmentedDictionary, k, v byte) {
		b := BeginCell().MustStoreRef(BeginCell().MustStoreUInt(uint64(v), 8).EndCell())
		if err := d.SetBuilderByBytesKey([]byte{k, 0}, b); err != nil {
			t.Fatal(err)
		}
	}
	for k := range 16 {
		put(old, byte(k<<4), byte(k))
	}
	next := old.Copy()
	put(next, 0x10, 0x88)
	put(next, 0xe0, 0x99)
	stop := errors.New("stop at recorded load")
	run := func(explicit, check bool, fail int) ([]Hash, int, error) {
		var loads []Hash
		children, changes := 0, 0
		var trace *Trace
		hooks := TraceHooks{
			OnLoad: func(c *Cell) { loads = append(loads, c.HashKey()) },
			PendingError: func() error {
				if fail > 0 && len(loads) >= fail {
					return stop
				}
				return nil
			},
		}
		if explicit {
			hooks.OnChild = func(int) *Trace { children++; return trace }
		}
		trace = NewTrace(hooks)
		a, b := old.Copy().SetTrace(trace), next.Copy().SetTrace(trace)
		err := a.ScanDiffRaw(b, check, func(AugDictDiffRawView) error { changes++; return nil })
		if explicit && fail == 0 && children < 4 {
			t.Fatalf("expected several child callbacks, got %d", children)
		}
		return loads, changes, err
	}
	for _, check := range []bool{false, true} {
		for _, fail := range []int{0, 6} {
			want, n, err := run(true, check, fail)
			if fail == 0 && (err != nil || n != 2) || fail != 0 && !errors.Is(err, stop) {
				t.Fatalf("reference: check=%t fail=%d changes=%d err=%v", check, fail, n, err)
			}
			got, m, e := run(false, check, fail)
			if !slices.Equal(got, want) || m != n || (e != nil) != (err != nil) || errors.Is(e, stop) != errors.Is(err, stop) {
				t.Fatalf("check=%t fail=%d: loads %d/%d, changes %d/%d, errors %v/%v", check, fail, len(got), len(want), m, n, e, err)
			}
		}
	}
}
