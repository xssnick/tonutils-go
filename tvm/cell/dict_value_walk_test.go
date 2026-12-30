package cell

import (
	"errors"
	"math/bits"
	"testing"
)

// Use a left spine to force pending right subtrees at several depths.
// Each branch has a distinct value so traversal order is observable.
func TestValueWalkDeferredChildren(t *testing.T) {
	for _, depth := range []int{1, 15, 32, 33, 65, 257} {
		leaf := func(n, id int) *Cell {
			w := uint(bits.Len(uint(n)))
			ref := BeginCell().MustStoreUInt(uint64(id), 16).EndCell()
			return BeginCell().MustStoreUInt(6, 3).MustStoreUInt(uint64(n), w).MustStoreRef(ref).EndCell()
		}
		root := leaf(0, 0)
		for i := 0; i < depth; i++ {
			root = BeginCell().MustStoreUInt(0, 2).MustStoreRef(root).MustStoreRef(leaf(i, i+1)).EndCell()
		}
		d := root.AsDict(uint(depth))
		for _, stop := range []int{1, depth, depth + 1, depth + 2} {
			at := 0
			stopped := errors.New("stop")
			n, err := d.ForEachRefValue(func(ref *Cell) error {
				if int(ref.MustBeginParse().MustLoadUInt(16)) != at {
					t.Fatalf("depth=%d position=%d", depth, at)
				}
				at++
				if at == stop {
					return stopped
				}
				return nil
			})
			if stop <= depth+1 {
				if err != stopped || n != 0 || at != stop {
					t.Fatalf("stop %d returned n=%d at=%d err=%v", stop, n, at, err)
				}
			} else if err != nil || n != depth+1 || at != n {
				t.Fatal(n, at, err)
			}
			at = 0
			more, err := forEachDictLeafValue(root, uint(depth), func(v Slice) (bool, error) {
				ref, err := v.LoadRefCell()
				if err != nil {
					return false, err
				}
				if int(ref.MustBeginParse().MustLoadUInt(16)) != at {
					t.Fatal(depth, at)
				}
				at++
				return at != stop, nil
			})
			if err != nil || at != min(stop, depth+1) || more != (stop > depth+1) {
				t.Fatal(stop, at, err)
			}
		}
		if n, err := d.ForEachRefValue(nil); err != nil || n != depth+1 {
			t.Fatal(n, err)
		}
	}
}

func TestValueWalkDelayedLoads(t *testing.T) {
	d := NewDict(8)
	for i := 0; i < 8; i++ {
		if err := d.SetBuilderByUintKey(uint64(i), BeginCell().MustStoreRef(BeginCell().MustStoreUInt(uint64(i), 3).EndCell())); err != nil {
			t.Fatal(err)
		}
	}
	r := d.root.copy()
	lazy, requests := dictReuseLazyRoot(t, r.refs[1])
	r.refs[1] = lazy
	loads := 0
	r.refs[0] = r.refs[0].WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }}))
	stop := errors.New("stop")
	if n, err := r.AsDict(8).ForEachRefValue(func(*Cell) error { return stop }); n != 0 || err != stop || len(requests.snapshot()) != 0 || loads == 0 {
		t.Fatal(n, err, loads)
	}
	if more, err := forEachDictLeafValue(r, 8, func(Slice) (bool, error) { return false, nil }); more || err != nil || len(requests.snapshot()) != 0 {
		t.Fatal(more, err)
	}
	if n, err := r.AsDict(8).ForEachRefValue(nil); err != nil || n != 8 || len(requests.snapshot()) == 0 {
		t.Fatal(n, err)
	}
}
