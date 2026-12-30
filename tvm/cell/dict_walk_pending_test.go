package cell

import (
	"bytes"
	"errors"
	"testing"
)

// Power-of-two keys put a deferred fork at every bit of a long path.
// Include non-byte-aligned keys with gaps between the forks as well.
func TestBorrowedIteratorDeepBranches(t *testing.T) {
	for _, tc := range []struct{ width, step int }{
		{65, 1}, {81, 1}, {87, 2}, {121, 3}, {127, 1}, {128, 3},
		{176, 4}, {249, 5}, {255, 7}, {256, 1}, {256, 2}, {257, 1},
		{257, 3}, {288, 5}, {351, 2}, {351, 6}, {352, 1}, {352, 3},
		{353, 3}, {354, 5}, {355, 4}, {356, 3}, {357, 7}, {358, 5},
		{359, 4}, {360, 3}, {511, 4}, {512, 7}, {881, 7}, {992, 11},
	} {
		d := NewDict(uint(tc.width))
		keys := [][]byte{make([]byte, (tc.width+7)/8)}
		skip := 0
		// A nonuniform suffix forces a long label. Exercise both sides of
		// the short-prefix boundary at every possible bit alignment.
		if tc.width >= 81 && (tc.step > 2 || tc.width <= 256 || tc.width == 352) {
			skip = 64
			for i := len(keys[0]) - 8; i < len(keys[0]); i++ {
				keys[0][i] = 0x55
			}
			keys[0][len(keys[0])-1] &= 0xff << ((-tc.width) & 7)
		}
		for bit := (tc.width - 1 - skip) / tc.step * tc.step; bit >= 0; bit -= tc.step {
			key := bytes.Clone(keys[0])
			key[bit/8] = 0x80 >> (bit & 7)
			keys = append(keys, key)
		}
		for i, k := range keys {
			if err := d.SetBuilderByBytesKey(k, BeginCell().MustStoreUInt(uint64(i), 16)); err != nil {
				t.Fatal(err)
			}
		}
		for _, rev := range []bool{false, true} {
			for _, signed := range []bool{false, true} {
				it, err := d.Iterator(rev, signed)
				if err != nil {
					t.Fatal(err)
				}
				index := 0
				err = d.ForEachBorrowed(rev, signed, func(v DictItemView) error {
					j := index
					if rev {
						j = len(keys) - 1 - j
					}
					if signed {
						j = (j + len(keys) - 1) % len(keys)
					}
					if !it.Next() {
						t.Fatalf("width=%d index=%d iterator %v", tc.width, index, it.Err())
					}
					for _, item := range []DictItemView{v, it.View()} {
						raw := item.Key.MustLoadSlice(uint(tc.width))
						if !bytes.Equal(raw, keys[j]) || item.Value.MustLoadUInt(16) != uint64(j) {
							t.Fatalf("width=%d rev=%t signed=%t key=%x want=%x", tc.width, rev, signed, raw, keys[j])
						}
					}
					index++
					return nil
				})
				if err != nil || index != len(keys) || it.Next() || it.Err() != nil {
					t.Fatalf("width=%d n=%d walk %v iterator %v", tc.width, index, err, it.Err())
				}
			}
		}
		// Count callbacks for every possible exhaustion point, including
		// returns from subtrees that overflowed the inline pending stack.
		forks := len(keys) - 1
		visits := forks + len(keys)
		for n := 0; n <= visits; n++ {
			budget := DictWalkBudget(n)
			calls := 0
			err := d.ForEachRawWithBudget(&budget, false, func(k []byte, v Slice) error {
				if !bytes.Equal(k, keys[calls]) || v.MustLoadUInt(16) != uint64(calls) {
					t.Fatalf("width=%d visit=%d key=%d", tc.width, n, calls)
				}
				calls++
				return nil
			})
			if budget != 0 || calls != max(0, n-forks) || n < visits && err != ErrDictWalkLimit || n == visits && err != nil {
				t.Fatalf("width=%d n=%d remaining=%d calls=%d err=%v", tc.width, n, budget, calls, err)
			}
		}
		stop := errors.New("stop")
		for _, after := range []int{1, 15, 16, 17, 23, 24, 25, 32, 33, 62, 63, 64, 65, len(keys)} {
			if after > len(keys) {
				continue
			}
			calls := 0
			budget := DictWalkBudget(visits)
			err := d.ForEachRawWithBudget(&budget, false, func(k []byte, v Slice) error {
				calls++
				if calls == after {
					return stop
				}
				return nil
			})
			if err != stop || calls != after || int(budget) != len(keys)-calls {
				t.Fatalf("stop %d calls=%d budget=%d err=%v", after, calls, budget, err)
			}
		}
	}
}
