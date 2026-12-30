package cell

import (
	"fmt"
	"slices"
	"testing"
)

// Compare the packed prefix and the ordinary walker even when execution
// stops part way through a subtree. Long leaves contain a nonzero suffix,
// except for the first key whose tail uses a repeated-bit label.
func TestDictPrefixBudget(t *testing.T) {
	type row struct {
		key   Hash
		value uint64
	}
	for _, width := range []uint{256, 352} {
		d := NewDict(width)
		for i := -1; i <= 70; i++ {
			k := make([]byte, width/8)
			if i >= 0 {
				k[i/8] = 0x80 >> (i % 8)
				k[len(k)-1] = 0x55
			}
			if err := d.SetBuilderByBytesKey(k, BeginCell().MustStoreUInt(uint64(i+1), 8)); err != nil {
				t.Fatal(err)
			}
		}
		for _, bad := range []bool{false, true} {
			root := d.root.copy()
			if bad {
				root.refs[1] = BeginCell().EndCell()
			}
			hits := 0
			root.refs[1] = root.refs[1].WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { hits++ }}))
			for order := 0; order < 4; order++ {
				rev, signed := order&1 != 0, order&2 != 0
				for n := 0; n <= 144; n++ {
					var want, got []row
					before, after := DictWalkBudget(n), DictWalkBudget(n)
					hits = 0
					err1 := emitFixedDictEntries(func(c *Cell, v Slice) {
						want = append(want, row{c.HashKey(), v.MustLoadUInt(8)})
					}, root, width, BeginCell(), rev, signed, true, dictWalk{}, &before)
					calls := hits
					hits = 0
					err2 := collectFixedDictRange(root, width, rev, signed, dictWalk{}, &after, 72, func(c *Cell, v Slice) {
						got = append(got, row{c.HashKey(), v.MustLoadUInt(8)})
					})
					if !slices.Equal(got, want) || before != after || calls != hits || fmt.Sprint(err1) != fmt.Sprint(err2) {
						t.Fatalf("width=%d order=%d bad=%v budget=%d entries=%d/%d remaining=%d/%d loads=%d/%d err=%v/%v", width, order, bad, n, len(got), len(want), after, before, hits, calls, err2, err1)
					}
				}
			}
		}
	}
}
