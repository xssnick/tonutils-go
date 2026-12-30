package cell

import (
	"fmt"
	"math/bits"
	"testing"
)

// All left children precede the pending right children, including when
// the temporary stack fills up and a subtree needs the general parser.
func TestCountDeferredRightChildren(t *testing.T) {
	for _, height := range []int{1, 15, 16, 17, 31, 32, 33, 65, 257} {
		t.Run(fmt.Sprint(height), func(t *testing.T) {
			var order []int
			leaf := func(n int) *Cell {
				w := uint(bits.Len(uint(n)))
				value := BeginCell().MustStoreUInt(6, 3).MustStoreUInt(uint64(n), w).EndCell()
				return value.WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { order = append(order, n) }}))
			}
			root := leaf(0)
			for i := 0; i < height; i++ {
				root = BeginCell().MustStoreUInt(0, 2).MustStoreRef(root).MustStoreRef(leaf(i)).EndCell()
			}
			order = nil
			n, err := countFixedDictLeaves(root, uint(height))
			if err != nil || n != height+1 || len(order) != n {
				t.Fatalf("count=%d order=%v err=%v", n, order, err)
			}
			for i, x := range order {
				if x != max(i-1, 0) {
					t.Fatalf("order at %d: %v", i, order)
				}
			}
			broken := BeginCell().MustStoreUInt(0, 2).MustStoreRef(root).EndCell()
			order = nil
			if _, err := countFixedDictLeaves(broken, uint(height+1)); err == nil {
				t.Fatal("missing right child")
			}
			if len(order) != height+1 {
				t.Fatalf("left subtree visited %d times", len(order))
			}
		})
	}
}
