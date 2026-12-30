package cell

import (
	"errors"
	"testing"
)

// Empty extras keep the fixture focused on trace propagation through a fork.
type traceOnlyAugmentation struct{}

func (traceOnlyAugmentation) SkipExtra(*Slice) error                      { return nil }
func (traceOnlyAugmentation) EmptyExtra(*Builder) error                   { return nil }
func (traceOnlyAugmentation) LeafExtra(*Slice, *Builder) error            { return nil }
func (traceOnlyAugmentation) CombineExtra(*Slice, *Slice, *Builder) error { return nil }

func TestAugEditSuppressedChildTrace(t *testing.T) {
	// Keys 00000 and 10000. Both leaves use hml_same$11 for four zero
	// bits, followed by a one-bit value. Only the left leaf has a trace.
	blocked := errors.New("left leaf trace called")
	child := NewTrace(TraceHooks{PendingError: func() error { return blocked }})
	leaf := BeginCell().MustStoreUInt(0b110100, 6).MustStoreBoolBit(false).EndCell()
	root := BeginCell().MustStoreUInt(0, 2).MustStoreRef(leaf.WithTrace(child)).MustStoreRef(leaf).EndCell()
	key := BeginCell().MustStoreUInt(0, 5).EndCell()
	one := BeginCell().MustStoreBoolBit(true).EndCell()

	for _, op := range []string{"Set", "Delete"} {
		t.Run(op, func(t *testing.T) {
			edit := func(d *AugmentedDictionary) error {
				if op == "Set" {
					return d.Set(key, one)
				}
				return d.Delete(key)
			}
			// With no parent trace the child must still report its own error.
			if err := edit(root.AsAugDict(5, traceOnlyAugmentation{})); !errors.Is(err, blocked) {
				t.Fatalf("untraced parent: got %v, want %v", err, blocked)
			}

			// An explicit nil from OnChild overrides the child's own trace.
			visited := false
			parent := NewTrace(TraceHooks{OnChild: func(i int) *Trace {
				if i == 0 {
					visited = true
				}
				return nil
			}})
			d := root.WithTrace(parent).AsAugDict(5, traceOnlyAugmentation{})
			if err := edit(d); err != nil || !visited {
				t.Fatalf("parent suppressed child: visited=%t, err=%v", visited, err)
			}
			var value Slice
			err := d.LoadValueByUintKeyInto(0, &value)
			if op == "Delete" {
				if !errors.Is(err, ErrNoSuchKeyInDict) {
					t.Fatalf("deleted key: got %v, want ErrNoSuchKeyInDict", err)
				}
			} else if err != nil || value.BitsLeft() != 1 || !value.MustLoadBoolBit() {
				t.Fatalf("expected replacement value 1, err=%v", err)
			}
		})
	}
}
