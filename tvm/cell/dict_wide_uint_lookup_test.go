package cell

import (
	"fmt"
	"math/rand"
	"testing"
)

func TestWideUintLookupMatchesPackedKeys(t *testing.T) {
	r := rand.New(rand.NewSource(271))
	for _, width := range []uint{65, 66, 79, 80, 127, 128, 255, 256, 257, 352, 768, 1022, 1023} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			d := NewDict(width)
			a, e := NewAugDict(width, testMetricAugmentation{})
			if e != nil {
				t.Fatal(e)
			}
			keys := []uint64{0, 1, 2, 7, 9, 16, 63, 512, 1 << 31, 1 << 63, ^uint64(0)}
			for i := 0; i < 32; i++ {
				keys = append(keys, r.Uint64())
			}
			check := func(k uint64) {
				t.Helper()
				b := make([]byte, (width+7)/8)
				for i := uint(0); i < 64; i++ {
					if k&(1<<i) != 0 {
						p := width - 1 - i
						b[p/8] |= 0x80 >> (p & 7)
					}
				}
				var got, want, x, y Slice
				if e1, e2 := d.LoadValueByUintKeyInto(k, &got), d.LoadValueByBytesKeyInto(b, &want); got != want || fmt.Sprint(e1) != fmt.Sprint(e2) {
					t.Fatalf("key %d: plain %v / %v", k, e1, e2)
				}
				got, want = Slice{}, Slice{}
				if e1, e2 := a.LoadValueExtraByUintKeyInto(k, &got, &x), a.LoadValueExtraByBytesKeyInto(b, &want, &y); got != want || x != y || fmt.Sprint(e1) != fmt.Sprint(e2) {
					t.Fatalf("key %d: augmented %v / %v", k, e1, e2)
				}
			}
			for i, k := range keys {
				check(k)
				val := BeginCell().MustStoreUInt(uint64(i+1), 16)
				if err := d.SetBuilderByUintKey(k, val); err != nil {
					t.Fatal(err)
				}
				if _, err := a.SetBuilderByUintKeyWithMode(k, val, DictSetModeSet); err != nil {
					t.Fatal(err)
				}
				check(k)
				check(k ^ 1)
				check(0)
				check(^k)
			}
			// A nonzero high part can end the compressed prefix before the low
			// 64 bits. In this case the ordinary byte-key walk remains necessary.
			special := make([]byte, (width+7)/8)
			special[0] = 0x80
			val := BeginCell().MustStoreUInt(123, 16)
			if e := d.SetBuilderByBytesKey(special, val); e != nil {
				t.Fatal(e)
			}
			if e := a.SetBuilderByBytesKey(special, val); e != nil {
				t.Fatal(e)
			}
			for _, k := range keys {
				check(k)
				check(k ^ 64)
			}
		})
	}
}

func TestWideUintLookupTraceAndLazy(t *testing.T) {
	const width = 256
	d := NewDict(width)
	for _, k := range []uint64{0, 1, 3, 7, 8, 11} {
		if err := d.SetBuilderByUintKey(k, BeginCell().MustStoreUInt(k, 16)); err != nil {
			t.Fatal(err)
		}
	}
	lazy, _ := dictReuseLazyRoot(t, d.root)
	var n int
	trace := NewTrace(TraceHooks{OnLoad: func(*Cell) { n++ }})
	for _, c := range []*Cell{lazy, d.root.WithTrace(trace)} {
		view := Dictionary{root: c, keySz: width}
		for _, k := range []uint64{0, 1, 2, 8, 20, 1 << 63} {
			var raw Builder
			raw.MustStoreUInt(k, width)
			var got, want Slice
			n = 0
			e1 := view.LoadValueByUintKeyInto(k, &got)
			count := n
			n = 0
			e2 := view.LoadValueByBytesKeyInto(raw.dataSlice(), &want)
			if count != n || fmt.Sprint(e1) != fmt.Sprint(e2) || e1 == nil && (got.MustToCell().HashKey() != want.MustToCell().HashKey() || got.Trace() != want.Trace()) {
				t.Fatalf("k=%d: %v / %v events %d / %d", k, e1, e2, count, n)
			}
		}
	}
}
