package cell

import (
	"bytes"
	"errors"
	"testing"
)

// The two leaves have equal hashes but distinct identities. Every other
// edge to the left leaf must preserve sharing on both sides of promotion.
func TestDetachedPointerIdentityAtPromotion(t *testing.T) {
	for _, n := range []int{3, 31, 32, 33, 64, 128} {
		left := BeginCell().MustStoreUInt(17, 7).EndCell()
		right := BeginCell().MustStoreUInt(17, 7).EndCell()
		root := BeginCell().MustStoreRef(left).MustStoreRef(right).MustStoreRef(left).EndCell()
		for i := 3; i < n; i++ {
			root = BeginCell().MustStoreUInt(uint64(i), 8).MustStoreRef(root).MustStoreRef(left).EndCell()
		}
		for _, hint := range []int{-1, 0, 1, 32, 33, n, 1024} {
			got, err := root.CloneDetachedSized(hint)
			if err != nil {
				t.Fatal(n, hint, err)
			}
			if len(collectDetachedTestGraph(got)) != n || !bytes.Equal(got.ToBOC(), root.ToBOC()) {
				t.Fatalf("graph changed at n=%d hint=%d", n, hint)
			}
			shared := got.refs[1]
			for i := n; i > 3; i-- {
				if got.refs[1] != shared {
					t.Fatalf("lost shared leaf at n=%d hint=%d", n, hint)
				}
				got = got.refs[0]
			}
			a, b, c := got.refs[0], got.refs[1], got.refs[2]
			if a != c || (n > 3 && a != shared) || a == b || a == left || b == right || &a.data[0] == &left.data[0] || &b.data[0] == &right.data[0] {
				t.Fatalf("aliasing at n=%d hint=%d", n, hint)
			}
		}
	}
}

func TestDetachedRejectedCellBeyondSmallPrefix(t *testing.T) {
	root := BeginCell().EndCell().WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) {}}))
	// Install the traced child directly to avoid changing the view while
	// building the fixture. The clone must reject it when reached.
	for i := 0; i < 48; i++ {
		p := BeginCell().MustStoreRef(BeginCell().EndCell()).EndCell()
		p.refs[0] = root
		root = p
	}
	if c, err := root.CloneDetached(); c != nil || !errors.Is(err, ErrCannotCloneDetachedCell) {
		t.Fatalf("expected refusal after promotion, got %p, %v", c, err)
	}
}
