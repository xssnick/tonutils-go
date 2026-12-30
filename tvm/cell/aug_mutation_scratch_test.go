package cell

import (
	"fmt"
	"math/rand"
	"runtime"
	"testing"
)

func TestAugMutationResultsOutliveScratch(t *testing.T) {
	before, err := NewAugDict(16, refExtraAugmentation{})
	if err != nil {
		t.Fatal(err)
	}
	for i := uint64(0); i < 32; i++ {
		v := BeginCell().MustStoreUInt(i, 8)
		if ok, err := before.SetBuilderByUintKeyWithMode(i, v, DictSetModeAdd); err != nil || !ok {
			t.Fatalf("set %d: %v", i, err)
		}
	}
	snapshot := before.MustToCell().HashKey()
	for n := uint64(0); n < 4; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			d := before.Copy()
			var value, extra Slice
			if err := d.LoadValueExtraAndDeleteByUintKeyInto(n, &value, &extra); err != nil {
				t.Fatal(err)
			}
			after := d.Copy()
			hash := after.MustToCell().HashKey()
			for i := uint64(0); i < 128; i++ {
				if _, err := d.SetBuilderByUintKeyWithMode(i, BeginCell().MustStoreUInt(i, 16), DictSetModeSet); err != nil {
					t.Fatal(err)
				}
				if err := d.DeleteByUintKey(i); err != nil {
					t.Fatal(err)
				}
			}
			runtime.GC()
			got, err := loadRefUInt16(&extra)
			if err != nil || got != 8 || value.MustLoadUInt(8) != n || !after.ValidateAll() || hash != after.MustToCell().HashKey() || snapshot != before.MustToCell().HashKey() {
				t.Fatalf("borrowed state changed a published result, extra=%d err=%v", got, err)
			}
		})
	}
}

func TestAugMutationUnlabeledFork(t *testing.T) {
	r := rand.New(rand.NewSource(1227))
	left := BeginCell().MustStoreUInt(1, 1).EndCell()
	right := BeginCell().MustStoreRef(left).EndCell()
	arena := newDictBuildArena(1022, 1022*128)
	for n := uint(0); n <= 1021; n++ {
		raw := make([]byte, (n+7)/8)
		r.Read(raw)
		extra := BeginCell().MustStoreSlice(raw, n)
		want := BeginCell().MustStoreUInt(0, 2).MustStoreRef(left).MustStoreRef(right).MustStoreBuilder(extra).EndCell()
		for _, a := range []*dictBuildArena{nil, arena} {
			st := augmentedMutationState{extra: *extra, arena: a}
			fork, e, err := st.storeAugForkBits(0, 2, left, right)
			if err != nil || fork.HashKey() != want.HashKey() || fork.Depth() != want.Depth() || !extra.equalsSlice(&e) || e.cell != fork || e.refStart != 2 || e.bitStart != 2 {
				t.Fatalf("size=%d arena=%t err=%v", n, a != nil, err)
			}
		}
	}
	var st augmentedMutationState
	if _, _, err := st.storeAugForkBits(0, 2, nil, right); err != ErrRefCannotBeNil {
		t.Fatal(err)
	}
	deep := BeginCell().EndCell()
	for i := 0; i < maxDepth; i++ {
		deep = BeginCell().MustStoreRef(deep).EndCell()
	}
	if _, _, err := st.storeAugForkBits(0, 2, left, deep); err != ErrCellDepthLimit {
		t.Fatal(err)
	}
}
