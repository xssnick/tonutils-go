package cell

import (
	"bytes"
	"testing"
)

// dictGasTraceListener mirrors the VM gas trace: one position-independent
// trace that every child inherits unchanged.
type dictGasTraceListener struct {
	trace   *Trace
	loads   int
	creates int
}

func (l *dictGasTraceListener) OnLoad(*Cell) {
	l.loads++
}

func (l *dictGasTraceListener) OnCreate() {
	l.creates++
}

func (l *dictGasTraceListener) ChildTrace(int) *Trace {
	return l.trace
}

func (l *dictGasTraceListener) PendingError() error {
	return nil
}

func newDictGasTraceListener() *dictGasTraceListener {
	l := new(dictGasTraceListener)
	l.trace = NewTraceForListener(l)
	return l
}

func TestDictionaryTracedMutationMatchesUntraced(t *testing.T) {
	base, key := mustBuildBenchDict(t)
	value := BeginCell().MustStoreUInt(0x1234, 16).EndCell()
	absent := benchKey(0xFFFF, 16)

	// The bench dictionary holds keys 0..511 of 16 bits: a seven-bit root label
	// and nine fork levels, so every path is ten nodes long.
	cases := []struct {
		name    string
		mutate  func(d *Dictionary) error
		loads   int
		creates int
	}{
		{
			name: "replace",
			mutate: func(d *Dictionary) error {
				_, err := d.SetWithMode(key, value, DictSetModeReplace)
				return err
			},
			loads:   10,
			creates: 10,
		},
		{
			name: "insert",
			mutate: func(d *Dictionary) error {
				_, err := d.SetWithMode(absent, value, DictSetModeAdd)
				return err
			},
			// the root label diverges at once: the old root moves down one
			// level beside the new leaf, under a new fork
			loads:   1,
			creates: 3,
		},
		{
			name: "delete",
			mutate: func(d *Dictionary) error {
				return d.Delete(key)
			},
			// the surviving sibling of the removed leaf is loaded for the merge
			// and replaces its parent, so one node fewer is rebuilt
			loads:   11,
			creates: 9,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			untraced := base.root.AsDict(16)
			if err := tc.mutate(untraced); err != nil {
				t.Fatal(err)
			}

			listener := newDictGasTraceListener()
			traced := base.root.AsDict(16).SetTrace(listener.trace)
			if err := tc.mutate(traced); err != nil {
				t.Fatal(err)
			}

			if !bytes.Equal(traced.AsCell().Hash(), untraced.AsCell().Hash()) {
				t.Fatal("traced mutation built a different dictionary")
			}
			if listener.loads != tc.loads || listener.creates != tc.creates {
				t.Fatalf("trace events = %d loads, %d creates, want %d and %d",
					listener.loads, listener.creates, tc.loads, tc.creates)
			}
		})
	}
}

// A traced mutation may pin the trace onto each untouched sibling it keeps, but
// it must not copy the cells of the path it walks: those are reached through
// their parent's Slice, which already carries the child trace.
func TestDictionaryTracedMutationDoesNotCopyPathCells(t *testing.T) {
	base, key := mustBuildBenchDict(t)
	value := BeginCell().MustStoreUInt(0x1234, 16).EndCell()
	listener := newDictGasTraceListener()

	cases := []struct {
		name   string
		mutate func(d *Dictionary) error
	}{
		{
			name: "replace",
			mutate: func(d *Dictionary) error {
				_, err := d.SetWithMode(key, value, DictSetModeReplace)
				return err
			},
		},
		{
			name: "delete",
			mutate: func(d *Dictionary) error {
				return d.Delete(key)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			untraced := testing.AllocsPerRun(200, func() {
				if err := tc.mutate(base.root.AsDict(16)); err != nil {
					t.Fatal(err)
				}
			})
			traced := testing.AllocsPerRun(200, func() {
				if err := tc.mutate(base.root.AsDict(16).SetTrace(listener.trace)); err != nil {
					t.Fatal(err)
				}
			})

			// One pinned sibling per rebuilt node, plus the traced root wrapper.
			if limit := 2*untraced + 2; traced > limit {
				t.Fatalf("traced allocations = %v, want at most %v (untraced = %v)", traced, limit, untraced)
			}
		})
	}
}

func BenchmarkDictionarySetReplaceTraced(b *testing.B) {
	base, key := mustBuildBenchDict(b)
	values := [2]*Cell{
		BeginCell().MustStoreUInt(0x1234, 16).EndCell(),
		BeginCell().MustStoreUInt(0x5678, 16).EndCell(),
	}
	listener := newDictGasTraceListener()

	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		dict := base.root.AsDict(16).SetTrace(listener.trace)
		changed, err := dict.SetWithMode(key, values[i&1], DictSetModeReplace)
		if err != nil || !changed {
			b.Fatalf("changed=%v err=%v", changed, err)
		}
	}
}

func BenchmarkDictionaryDeleteTraced(b *testing.B) {
	base, key := mustBuildBenchDict(b)
	listener := newDictGasTraceListener()

	b.ReportAllocs()
	for b.Loop() {
		dict := base.root.AsDict(16).SetTrace(listener.trace)
		if err := dict.Delete(key); err != nil {
			b.Fatal(err)
		}
	}
}
