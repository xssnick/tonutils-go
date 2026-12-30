package cell

import (
	"errors"
	"testing"
)

// A sub-slice can end before the last reference in its backing cell.
// Positions are relative to the sub-slice. Child events use absolute indexes.
func TestRefCursorBoundaries(t *testing.T) {
	var children []int
	var loads int
	listener := NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }})
	parentTrace := NewTrace(TraceHooks{OnChild: func(i int) *Trace { children = append(children, i); return listener }})
	var refs [4]*Cell
	root := BeginCell().MustStoreUInt(32, 8)
	for i := range refs {
		refs[i] = BeginCell().MustStoreUInt(uint64(i), 7).EndCell()
		if i == 1 {
			refs[i] = refs[i].WithTrace(listener)
		}
		root.MustStoreRef(refs[i])
	}
	plain := root.EndCell()
	for _, r := range []*Cell{plain, plain.WithTrace(parentTrace)} {
		for i := -1; i <= 4; i++ {
			children = nil
			v, err := r.PeekRef(i)
			switch {
			case i < 0:
				if err != ErrNegative || v != nil || len(children) != 0 {
					t.Fatal("negative ref")
				}
			case i >= 4:
				if err != ErrNoMoreRefs || v != nil || len(children) != 0 {
					t.Fatal("missing ref")
				}
			case err != nil || v.HashKey() != refs[i].HashKey():
				t.Fatal("wrong direct ref", err)
			case r == plain:
				if v != refs[i] || len(children) != 0 {
					t.Fatal("unexpected wrapping")
				}
			default:
				if len(children) != 1 || children[0] != i || v.Trace() != listener {
					t.Fatal("listener missing")
				}
			}
		}
		for lo := 0; lo <= 4; lo++ {
			for hi := lo; hi <= 4; hi++ {
				s := *r.MustBeginParse()
				s.refStart, s.refEnd = uint8(lo), uint8(hi)
				for _, j := range []int{-int(^uint(0)>>1) - 1, -1, 0, 1, 2, 3, 4, int(^uint(0) >> 1)} {
					children = nil
					var expected error
					switch {
					case j < 0:
						expected = ErrNegative
					case j >= hi-lo:
						expected = ErrNoMoreRefs
					}
					start := s
					x, err := s.PeekRefCellAt(j)
					if s != start || !errors.Is(err, expected) {
						t.Fatalf("range %d..%d index %d err=%v", lo, hi, j, err)
					}
					if expected != nil {
						if x != nil || len(children) != 0 {
							t.Fatal("resolved an invalid child")
						}
						continue
					}
					if x.HashKey() != refs[lo+j].HashKey() {
						t.Fatal("wrong child")
					}
					if r == plain {
						if x != refs[lo+j] || len(children) != 0 {
							t.Fatal("unobserved reference was wrapped")
						}
					} else if x.Trace() != listener || len(children) != 1 || children[0] != lo+j {
						t.Fatal("child hook", children)
					}
				}
				for _, advance := range []bool{false, true} {
					c := s
					next := uint8(lo)
					if advance {
						next++
					}
					var v *Cell
					var err error
					children = nil
					if advance {
						v, err = c.LoadRefCell()
					} else {
						v, err = c.PreloadRefCell()
					}
					if lo == hi {
						if v != nil || !errors.Is(err, ErrNoMoreRefs) || c != s || len(children) != 0 {
							t.Fatal("empty reference")
						}
					} else if err != nil || v.HashKey() != refs[lo].HashKey() || c.refStart != next {
						t.Fatal("wrong advance", err)
					}
					dst := s
					dst.forceCopyOnToCell = true
					old := dst
					children = nil
					loads = 0
					c = s
					if advance {
						err = c.LoadRefInto(&dst)
					} else {
						err = c.PreloadRefInto(&dst)
					}
					if lo == hi {
						if !errors.Is(err, ErrNoMoreRefs) || c != s || dst != old || len(children) != 0 || loads != 0 {
							t.Fatal("empty parse changed a cursor")
						}
						continue
					}
					if err != nil || dst.forceCopyOnToCell || dst.cell != refs[lo] || dst.bitStart != 0 || dst.BitsLeft() != 7 || dst.RefsNum() != 0 || c.refStart != next {
						t.Fatal("incorrect child view", err)
					}
					want := 0
					if r != plain || lo == 1 {
						want = 1
					}
					if loads != want {
						t.Fatal("wrong load count", loads, want)
					}
					if r != plain && (len(children) != 1 || children[0] != lo) {
						t.Fatal("wrong child order", children)
					}
				}
			}
		}
	}
}

func TestRefCursorLoadFailure(t *testing.T) {
	sentinel := errors.New("stop")
	ref := BeginCell().EndCell()
	root := BeginCell().MustStoreRef(ref).EndCell()
	tr := NewTrace(TraceHooks{PendingError: func() error { return sentinel }})
	parent := NewTrace(TraceHooks{OnChild: func(int) *Trace { return tr }})
	for _, c := range []*Cell{root.WithTrace(parent), BeginCell().MustStoreRef(ref.WithTrace(tr)).EndCell()} {
		for _, advance := range []bool{false, true} {
			src := *c.MustBeginParse()
			dst := src
			old := dst
			var err error
			if advance {
				err = src.LoadRefInto(&dst)
			} else {
				err = src.PreloadRefInto(&dst)
			}
			if !errors.Is(err, sentinel) || (src.refStart == 1) != advance || dst != old {
				t.Fatalf("advance %t offset %d err=%v", advance, src.refStart, err)
			}
		}
	}
}

func TestRefCursorVisibleChild(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(5, 3).EndCell()
	parent := BeginCell().MustStoreRef(leaf).EndCell()
	pruned, err := CreatePrunedBranch(parent, 1, 3)
	if err != nil {
		t.Fatal(err)
	}
	child := BeginCell().MustStoreRef(pruned).EndCell()
	root := BeginCell().MustStoreRef(leaf).MustStoreRef(child).EndCell().Virtualize(0)
	if pruned.Level() != 1 || !root.IsVirtualized() {
		t.Fatal("expected a level-one branch viewed at zero")
	}
	view := root.MustBeginParse()
	if !view.SkipFirst(0, 1) {
		t.Fatal("missing child")
	}
	for _, mode := range []string{"parent", "subslice", "load", "parse"} {
		var x *Cell
		src := *view
		switch mode {
		case "parent":
			x, err = root.PeekRef(1)
		case "subslice":
			x, err = src.PeekRefCellAt(0)
		case "load":
			x, err = src.LoadRefCell()
		case "parse":
			var dst Slice
			err = src.LoadRefInto(&dst)
			x = dst.cell
		}
		if err != nil || !x.IsVirtualized() || x.HashKey() != child.HashKeyAt(0) || x.HashKey() == child.HashKey() {
			t.Fatal(mode, err)
		}
	}
}
