package cell

import "testing"

// Include noncanonical labels and unary runs whose terminator crosses
// the first byte. Every key suffix must lead to the same two leaves.
func TestShortLabelsOnRefWalk(t *testing.T) {
	var children [2]*Cell
	for bit := range children {
		value := BeginCell().MustStoreUInt(uint64(bit), 1).EndCell()
		children[bit] = BeginCell().MustStoreUInt(0, 2).MustStoreRef(value).EndCell()
	}
	for n := uint(0); n <= 8; n++ {
		for v := uint64(0); v < 1<<n; v++ {
			root := rawShortDictLabel(v, n).MustStoreRef(children[0]).MustStoreRef(children[1]).EndCell()
			if got, err := countFixedDictLeaves(root, n+1); err != nil || got != 2 {
				t.Fatalf("length %d prefix %d: leaves=%d err=%v", n, v, got, err)
			}
			seen := 0
			got, err := root.AsDict(n + 1).ForEachRefValue(func(c *Cell) error {
				if bit := c.MustBeginParse().MustLoadUInt(1); bit != uint64(seen) {
					t.Fatalf("length %d prefix %d: value %d at %d", n, v, bit, seen)
				}
				seen++
				return nil
			})
			if err != nil || got != 2 || seen != 2 {
				t.Fatalf("length %d prefix %d: refs=%d seen=%d err=%v", n, v, got, seen, err)
			}
		}
	}
}
