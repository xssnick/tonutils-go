package cell

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
)

// The fast reader must charge a load exactly once. Include both short
// headers and the full cursor fallback, a dirty destination and errors
// before any bits have been read.
func TestDiffTraceLoadOnce(t *testing.T) {
	rnd := rand.New(rand.NewSource(554))
	var raw [128]byte
	sentinel := errors.New("trace read")
	var loaded *Cell
	var calls int
	var stop bool
	trace := NewTrace(TraceHooks{OnLoad: func(c *Cell) { loaded = c; calls++ }, PendingError: func() error {
		if stop {
			return sentinel
		}
		return nil
	}})
	for i := range 16384 {
		_, _ = rnd.Read(raw[:])
		n := uint(rnd.Intn(1024))
		if i&3 == 0 {
			n = uint(i % 17)
		}
		branch := BeginCell().MustStoreSlice(raw[:], n).EndCell()
		if i&1 != 0 {
			branch = branch.WithTrace(trace)
		}
		width := []uint{0, 1, 7, 32, 64, 256, 352, 960, 1023}[i%9]
		stop = i%5 == 0
		calls = 0
		want, err := parseFixedDictNodeWithTrace(branch, width, trace)
		if calls != 1 || loaded != branch {
			t.Fatal("reference load count")
		}
		calls = 0
		got := fixedDictNode{cell: branch, labelLen: 11}
		got.label = Slice{cell: branch, bitStart: 2, refEnd: 2, trace: trace, forceCopyOnToCell: true}
		got.loader = got.label
		e := got.load(branch, width, trace)
		if got != want || fmt.Sprint(e) != fmt.Sprint(err) || errors.Is(e, sentinel) != stop || calls != 1 || loaded != branch {
			t.Fatalf("trial %d bits=%d width=%d calls=%d got=%v want=%v", i, n, width, calls, e, err)
		}
	}
}

// Both forks are inspected in order. Even the shared right-hand
// branch receives Child callbacks, but its equal cells are never loaded.
func TestDiffTraceOrderedLoads(t *testing.T) {
	old, err := NewAugDict(16, testRefValueAug{})
	if err != nil {
		t.Fatal(err)
	}
	put := func(d *AugmentedDictionary, top byte, v uint64) {
		if err := d.SetBuilderByBytesKey([]byte{top, 0}, BeginCell().MustStoreRef(BeginCell().MustStoreUInt(v, 8).EndCell())); err != nil {
			t.Fatal(err)
		}
	}
	put(old, 0, 1)
	put(old, 0x80, 2)
	next := old.Copy()
	put(next, 0, 3)
	want := []string{"old", "new", "new/0", "new/1", "new0", "new1", "old/0", "new/0", "old/1", "new/1", "old0", "new0", "emit"}
	stop := errors.New("stop")
	for fail := -1; fail < len(want); fail++ {
		if fail >= 0 && fail != 0 && fail != 1 && fail != 4 && fail != 5 && fail != 10 && fail != 11 {
			continue
		}
		var got []string
		var traced func(string) *Trace
		traced = func(path string) *Trace {
			return NewTrace(TraceHooks{
				OnLoad: func(*Cell) { got = append(got, path) },
				PendingError: func() error {
					if fail >= 0 && len(got) == fail+1 {
						return stop
					}
					return nil
				},
				OnChild: func(i int) *Trace {
					got = append(got, fmt.Sprintf("%s/%d", path, i))
					return traced(fmt.Sprintf("%s%d", path, i))
				},
			})
		}
		a, b := old.Copy(), next.Copy()
		a.SetTrace(traced("old"))
		b.SetTrace(traced("new"))
		err = a.ScanDiffRaw(b, true, func(v AugDictDiffRawView) error { got = append(got, "emit"); return nil }, DictDiffCheckNewCanonicalLabels)
		limit := len(want)
		if fail >= 0 {
			limit = fail + 1
		}
		if !reflect.DeepEqual(got, want[:limit]) || fail < 0 && err != nil || fail >= 0 && !errors.Is(err, stop) {
			t.Fatalf("fail=%d got %v, want %v: %v", fail, got, want[:limit], err)
		}
	}
}

// The second child may return a composite trace containing the same
// listeners. Flattening it must return the original pair by identity.
func TestDiffTracePairChild(t *testing.T) {
	for _, mode := range []string{"same", "parent", "first", "nil", "replace", "reverse", "many"} {
		var a, b, extra, pair *Trace
		var events string
		extra = NewTrace(TraceHooks{OnLoad: func(*Cell) { events += "x" }})
		a = NewTrace(TraceHooks{
			OnLoad:  func(*Cell) { events += "a" },
			OnChild: func(i int) *Trace { events += "A"; return a },
		})
		b = NewTrace(TraceHooks{
			OnLoad: func(*Cell) { events += "b" },
			OnChild: func(i int) *Trace {
				events += "B"
				switch mode {
				case "parent":
					return pair
				case "first":
					return a
				case "nil":
					return nil
				case "replace":
					return extra
				case "reverse":
					return CombineTraces(b, a)
				case "many":
					return CombineTraces(extra, a, b)
				}
				return b
			},
		})
		pair = CombineTraces(a, b)
		next := pair.Child(2)
		if mode == "same" || mode == "parent" || mode == "reverse" {
			if pair != next {
				t.Errorf("%s rebuilt existing pair", mode)
			}
		} else if mode == "first" || mode == "nil" {
			if next != a {
				t.Errorf("%s expected first child", mode)
			}
		}
		next.NotifyLoad(BeginCell().EndCell())
		want := map[string]string{"same": "ABab", "parent": "ABab", "first": "ABa", "nil": "ABa", "replace": "ABax", "reverse": "ABab", "many": "ABaxb"}
		if events != want[mode] {
			t.Fatal(mode, events, want[mode])
		}
	}
}
