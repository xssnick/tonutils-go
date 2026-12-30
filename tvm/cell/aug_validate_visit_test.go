package cell

import (
	"errors"
	"slices"
	"testing"
)

type checkAugOrder struct {
	testMetricAugmentation
	steps []int
	fail  int
	cause error
}

func (a *checkAugOrder) record(n int) error {
	a.steps = append(a.steps, n)
	if len(a.steps) == a.fail {
		return a.cause
	}
	return nil
}
func (a *checkAugOrder) SkipExtra(v *Slice) error {
	if err := a.record(1000 + int(v.BitsLeft())); err != nil {
		return err
	}
	return a.testMetricAugmentation.SkipExtra(v)
}
func (a *checkAugOrder) LeafExtra(v *Slice, dst *Builder) error {
	if err := a.record(2000 + int(v.BitsLeft())); err != nil {
		return err
	}
	return a.testMetricAugmentation.LeafExtra(v, dst)
}
func (a *checkAugOrder) CombineExtra(l, r *Slice, dst *Builder) error {
	if err := a.record(3000 + int(l.MustPreloadUInt(16))); err != nil {
		return err
	}
	return a.testMetricAugmentation.CombineExtra(l, r, dst)
}

func TestAugValidateOrderAndReferences(t *testing.T) {
	d, err := NewAugDict(16, testMetricAugmentation{})
	if err != nil {
		t.Fatal(err)
	}
	keys := []uint64{0, 1, 2, 7, 9, 10, 14, 15, 16, 128, 255, 256, 257, 513, 4097, 16392, 32768, 65535}
	var sum uint64
	for i, k := range keys {
		n := uint(i + 1)
		if _, err = d.SetBuilderByUintKeyWithMode(k, BeginCell().MustStoreUInt(uint64(i), n), DictSetModeAdd); err != nil {
			t.Fatal(err)
		}
		sum += uint64(n)
	}
	root := d.RootCell()
	check := func(root *Cell, a *checkAugOrder) error {
		var out Slice
		w := augValidateWalk{aug: a}
		if err := w.node(root, 16, &out); err != nil {
			return err
		}
		if out.Trace() != nil || out.MustLoadUInt(16) != sum || out.BitsLeft() != 0 || out.RefsNum() != 0 {
			t.Fatal("wrong root extra")
		}
		return nil
	}
	tr, cnt := newAugmentedTraceCounters()
	expected := new(checkAugOrder)
	if err = check(root.WithTrace(tr), expected); err != nil {
		t.Fatal(err)
	}
	if len(expected.steps) != 2*(2*len(keys)-1) || cnt.loads != 2*len(keys)-1 || cnt.creates != 0 {
		t.Fatalf("trace counters %+v", cnt)
	}
	for _, c := range []*Cell{root, newPreparedLoader(root).lazyRoot(root)} {
		a := new(checkAugOrder)
		if err = check(c, a); err != nil || !slices.Equal(a.steps, expected.steps) {
			t.Fatalf("walk order %v vs %v, %v", a.steps, expected.steps, err)
		}
	}
	stop := errors.New("stop validation")
	for i := 1; i <= len(expected.steps); i++ {
		a := &checkAugOrder{cause: stop, fail: i}
		if err = check(root, a); !errors.Is(err, stop) || !slices.Equal(a.steps, expected.steps[:i]) {
			t.Fatalf("callback %d returned %v, order %v", i, err, a.steps)
		}
	}
	loader := newPreparedLoader(root)
	loader.missing[root.refs[1].HashKey()] = true
	if err = check(loader.lazyRoot(root), new(checkAugOrder)); !errors.Is(err, ErrLazyRefNotFound) {
		t.Fatalf("missing child: %v", err)
	}
}

func TestAugExtraCompareReferenceOffset(t *testing.T) {
	b := BeginCell().MustStoreUInt(17, 5)
	for i := 0; i < 4; i++ {
		b.MustStoreRef(BeginCell().MustStoreUInt(uint64(i), 2).EndCell())
	}
	cell := b.EndCell()
	for off := 0; off < 4; off++ {
		for n := 0; n <= 4-off; n++ {
			v := cell.MustBeginParse()
			if !v.SkipFirst(0, off) || !v.OnlyFirst(5, n) {
				t.Fatal("window")
			}
			want := v.ToBuilder()
			if !want.equalsSlice(v) {
				t.Fatal("direct reference")
			}
			for j := 0; j < n; j++ {
				old := want.refs[j]
				want.refs[j] = old.copy()
				if !want.equalsSlice(v) {
					t.Fatal("equal reference")
				}
				want.refs[j] = cell
				if want.equalsSlice(v) {
					t.Fatal("different reference")
				}
				want.refs[j] = old
			}
		}
	}
}

func TestAugExtraCompareVisibleLevels(t *testing.T) {
	root, body, pruned := buildVirtualizedProofBody(t)
	tr, _ := newAugmentedTraceCounters()
	branch := root.MustPeekRef(0)
	if branch.HashKey() != pruned.HashKey() || branch.HashKey() == pruned.rawCell().HashKey() {
		t.Fatal("expected a visible level-0 match")
	}
	for _, p := range []*Cell{body, body.WithTrace(tr), body.rawCell(), root, root.WithTrace(tr)} {
		view := p.MustBeginParse()
		if !view.SkipFirst(view.BitsLeft(), 0) {
			t.Fatal("drop header")
		}
		visible, err := view.PreloadRefCell()
		if err != nil {
			t.Fatal(err)
		}
		before := *view
		for _, ref := range []*Cell{branch, pruned, pruned.rawCell(), branch.WithTrace(tr), root} {
			want := ref.HashKey() == visible.HashKey()
			if BeginCell().MustStoreRef(ref).equalsSlice(view) != want || before != *view {
				t.Fatalf("level %d, want %v", ref.EffectiveLevel(), want)
			}
		}
	}
}
