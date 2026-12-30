package cell

import (
	"bytes"
	"errors"
	"math/rand"
	"testing"
)

type testForkBits struct {
	testRefValueAug
	raw [128]byte
	n   uint
	ref *Cell
}

func (a *testForkBits) CombineExtra(l, r *Slice, out *Builder) error {
	if err := out.StoreSlice(a.raw[:], a.n); err != nil {
		return err
	}
	if a.ref != nil {
		return out.StoreRef(a.ref)
	}
	return nil
}

func TestAugForkEncoding(t *testing.T) {
	rnd := rand.New(rand.NewSource(5301))
	a := new(testForkBits)
	d, err := NewAugDict(256, a)
	if err != nil {
		t.Fatal(err)
	}
	left := BeginCell().MustStoreUInt(0x331, 11).EndCell()
	right := BeginCell().MustStoreRef(left).EndCell()
	arena := newDictBuildArena(600, 600*16)
	var st augmentedMutationState
	var empty Slice
	for i := 0; i < 8192; i++ {
		width := []uint{1, 2, 7, 9, 16, 63, 64, 127, 255, 256, 512, 1023}[i%12]
		n := uint(rnd.Intn(int(min(width, 16))))
		shift := uint(rnd.Intn(8))
		b := BeginCell().MustStoreUInt(0, shift)
		switch i % 3 {
		case 0:
			b.MustStoreUInt(0, n)
		case 1:
			b.MustStoreUInt((1<<n)-1, n)
		case 2:
			b.MustStoreUInt(rnd.Uint64()>>(64-n), n)
		}
		key := b.EndCell().MustBeginParse()
		if err = key.SkipBits(shift); err != nil {
			t.Fatal(err)
		}
		label := *key
		ref := BeginCell()
		if err = storeDictLabel(ref, &label, width); err != nil {
			t.Fatal(err)
		}
		start := ref.BitsUsed()
		a.n = []uint{0, 1, 5, 25, 61, 62, 63, 64, 65, 123, 246, 257, 991, 1023 - start, 1024 - start}[i%15]
		if _, err = rnd.Read(a.raw[:]); err != nil {
			t.Fatal(err)
		}
		a.ref = nil
		if i%7 == 0 {
			a.ref = right
		}
		var extra Builder
		if err = a.CombineExtra(nil, nil, &extra); err != nil {
			t.Fatal(err)
		}
		ref.MustStoreRef(left).MustStoreRef(right)
		refErr := ref.StoreBuilder(&extra)
		st.arena = nil
		if i%2 == 0 {
			st.arena = arena
		}
		c, view, err := d.storeForkWithExtraSlices(key, left, &empty, right, &empty, width, &st)
		if refErr != nil {
			if !errors.Is(err, refErr) {
				t.Fatal(i, err, refErr)
			}
			continue
		}
		if err != nil {
			t.Fatal(i, err)
		}
		want := ref.EndCell()
		if key.BitsLeft() != 0 || c.HashKey() != want.HashKey() || c.Depth() != want.Depth() || !bytes.Equal(c.data, want.data) || cap(c.data) != len(c.data) || view.cell != c || view.bitStart != uint16(start) || view.refStart != 2 || view.RefsNum() != extra.RefsUsed() || view.BitsLeft() != a.n {
			t.Fatalf("case %d: width=%d shift=%d label=%d extra=%d", i, width, shift, n, a.n)
		}
	}
}

func TestAugWrapperEncoding(t *testing.T) {
	var data [128]byte
	rnd := rand.New(rand.NewSource(5302))
	child := BeginCell().MustStoreUInt(1, 1).EndCell()
	_, body, pruned := buildVirtualizedProofBody(t)
	for _, root := range []*Cell{nil, child, child.WithTrace(NewTrace(TraceHooks{})), body, pruned, pruned.rawCell()} {
		for n := uint(0); n <= 1023; n++ {
			if _, err := rnd.Read(data[:]); err != nil {
				t.Fatal(err)
			}
			extra := BeginCell().MustStoreSlice(data[:], n)
			if n%17 == 0 && n != 0 {
				extra.MustStoreRef(child)
			}
			ref := BeginCell().MustStoreBoolBit(root != nil)
			if root != nil {
				ref.MustStoreRef(root)
			}
			refErr := ref.StoreBuilder(extra)
			d := AugmentedDictionary{wrapped: true, root: root, rootExtra: extra.EndCell()}
			c, err := d.ToCell()
			if refErr != nil {
				if !errors.Is(err, refErr) {
					t.Fatal(n, err, refErr)
				}
				continue
			}
			if err != nil {
				t.Fatal(n, err)
			}
			want := ref.EndCell()
			if c.HashKey() != want.HashKey() || !bytes.Equal(c.data, want.data) || c.Depth() != want.Depth() || c.bitsSz != want.bitsSz || cap(c.data) != len(c.data) || c.refs != want.refs {
				t.Fatal("bad wrapper", n)
			}
		}
	}
}
