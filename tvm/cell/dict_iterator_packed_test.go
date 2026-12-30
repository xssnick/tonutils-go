package cell

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"
)

// A fresh owned item must keep both its key and value as the cursor
// backtracks. Compare all emitted boundaries with a full budgeted tree walk.
func TestIteratorPendingKeys(t *testing.T) {
	r := rand.New(rand.NewSource(4101))
	for _, width := range []uint{1, 2, 7, 8, 9, 16, 31, 32, 63, 64, 65, 71, 72, 73, 79, 80, 81, 127, 255, 256, 257, 352, 881, 984} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			d := NewDict(width)
			keys := uniqueRawAugKeys(r, width, 1<<min(width, 7))
			for i, raw := range keys {
				value := BeginCell().MustStoreUInt(uint64(i), 10)
				if i%2 == 1 {
					value.MustStoreRef(BeginCell().MustStoreUInt(uint64(i), 10).EndCell())
				}
				if e := d.SetBuilderByBytesKey(raw, value); e != nil {
					t.Fatal(e)
				}
			}
			for _, rev := range []bool{false, true} {
				for _, sign := range []bool{false, true} {
					ordered, err := d.Range(rev, sign)
					if err != nil || len(ordered) != len(keys) {
						t.Fatal(err)
					}
					for _, budgeted := range []bool{false, true} {
						var b *DictWalkBudget
						limit := DictWalkBudget(2 * (2*len(keys) - 1))
						if budgeted {
							b = &limit
						}
						it, e := d.IteratorWithBudget(b, rev, sign)
						if e != nil {
							t.Fatal(e)
						}
						owned := make([]DictItem, 0, len(keys))
						for pass := 0; pass < 2; pass++ {
							if pass == 1 {
								it.Reset()
							}
							if it.Key() != nil || it.Value() != nil || it.Item() != (DictItem{}) || it.View() != (DictItemView{}) {
								t.Fatal("visible before Next")
							}
							for i, want := range ordered {
								if !it.Next() {
									t.Fatalf("early stop at %d: %v", i, it.Err())
								}
								v := it.View()
								if !bytes.Equal(v.Key.cell.data, want.Key.data) || v.Key.BitsLeft() != width || v.Value != *want.Value {
									t.Fatalf("item %d pass %d", i, pass)
								}
								if pass == 0 {
									pair := it.Item()
									if pair.Key != it.Key() || pair.Value != it.Value() {
										t.Fatal("unstable item")
									}
									owned = append(owned, pair)
								}
							}
							if it.Next() || it.Err() != nil || it.Next() || it.Key().HashKey() != ordered[len(ordered)-1].Key.HashKey() {
								t.Fatal("exhausted", it.Err())
							}
						}
						if b != nil && *b != 0 {
							t.Fatal("budget", *b)
						}
						for i, pair := range owned {
							if pair.Key.HashKey() != ordered[i].Key.HashKey() || *pair.Value != *ordered[i].Value || !bytes.Equal(pair.Key.data, ordered[i].Key.data) {
								t.Fatalf("retained item %d", i)
							}
						}
					}
				}
			}
		})
	}
}

// The first branch below the right fork has another deferred fork. When
// its child needs the ordinary loader, an optimistic descent must restore
// the earlier stack entry and must not replay trace notifications.
func TestIteratorResumeFallback(t *testing.T) {
	vals := []uint64{0, 1, 128, 129, 130, 131, 254, 255}
	for _, kind := range []string{"trace", "lazy", "bad"} {
		t.Run(kind, func(t *testing.T) {
			d := NewDict(8)
			for _, k := range vals {
				if e := d.SetBuilderByUintKey(k, BeginCell().MustStoreUInt(k, 8)); e != nil {
					t.Fatal(e)
				}
			}
			top := d.root.copy()
			right := top.refs[1].copy()
			top.refs[1] = right
			d.root = top
			loads := 0
			var loader *preparedLoader
			switch kind {
			case "lazy":
				right.refs[0], loader = dictReuseLazyRoot(t, right.refs[0])
			case "trace":
				right.refs[0] = right.refs[0].WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }, OnChild: func(i int) *Trace { return nil }}))
			case "bad":
				right.refs[0] = BeginCell().EndCell()
			}
			it, e := d.Iterator(false, false)
			if e != nil {
				t.Fatal(e)
			}
			for i, k := range vals {
				if i == 2 {
					if loads != 0 || loader != nil && len(loader.snapshot()) != 0 {
						t.Fatal("future branch loaded early")
					}
					if kind == "bad" {
						if it.Next() || it.Err() == nil || it.Key() != nil || it.Next() {
							t.Fatal("bad branch", it.Err())
						}
						return
					}
				}
				if !it.Next() || it.Key().MustBeginParse().MustLoadUInt(8) != k || it.Value().MustLoadUInt(8) != k {
					t.Fatalf("step %d: %v", i, it.Err())
				}
			}
			if it.Next() || it.Err() != nil {
				t.Fatal("end", it.Err())
			}
			if kind == "trace" && loads != 1 {
				t.Fatalf("trace loads = %d", loads)
			}
			if loader != nil {
				requireDictSingleLazyLoads(t, loader, 7)
			}
		})
	}
}
