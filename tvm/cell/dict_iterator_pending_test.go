package cell

import "testing"

func TestIteratorPendingBranches(t *testing.T) {
	// Both tall left spines and tall right spines grow the pending stack
	// in one order but consume it quickly in the other.
	const bits = 352
	d := NewDict(bits)
	for i := uint(0); i <= 96; i++ {
		if err := d.Set(wideTransitionKey(i, bits), BeginCell().MustStoreUInt(uint64(i), 8).EndCell()); err != nil {
			t.Fatal(err)
		}
	}
	for _, reverse := range []bool{false, true} {
		for _, signed := range []bool{false, true} {
			all, err := d.Range(reverse, signed)
			if err != nil {
				t.Fatal(err)
			}
			for _, pos := range []int{0, 1, 31, 64, 96} {
				it, err := d.IteratorAt(all[pos].Key, reverse, signed, false)
				if err != nil {
					t.Fatal(err)
				}
				for pass := 0; pass < 2; pass++ {
					start := pos + 1
					if pass == 1 {
						it.Reset()
						start = 0
					}
					for i := start; i < len(all); i++ {
						if !it.Next() {
							t.Fatalf("early stop at %d: %v", i, it.Err())
						}
						item := it.View()
						if item.Key.MustToCell().HashKey() != all[i].Key.HashKey() || item.Value.MustLoadUInt(8) != all[i].Value.MustPreloadUInt(8) {
							t.Fatalf("position %d item %d", pos, i)
						}
					}
					if it.Next() || it.Next() || it.Err() != nil {
						t.Fatalf("end %v", it.Err())
					}
					if start < len(all) && it.Key().HashKey() != all[len(all)-1].Key.HashKey() {
						t.Fatal("last key changed after Next returned false")
					}
				}
			}
		}
	}
}
