package cell

import (
	"math/rand"
	"testing"
)

func TestAugExtraCompareWindow(t *testing.T) {
	r := rand.New(rand.NewSource(84))
	ref := BeginCell().MustStoreUInt(1, 1).EndCell()
	for n := uint(0); n <= 1016; n++ {
		bits := make([]byte, (n+7)/8)
		r.Read(bits)
		b := BeginCell().MustStoreSlice(bits, n).MustStoreRef(ref)
		if n%8 != 0 {
			b.data[n/8] |= 0xff >> (n % 8)
		}
		for shift := uint(0); shift < 8; shift++ {
			s := BeginCell().MustStoreUInt(0, shift).MustStoreSlice(bits, n).MustStoreRef(ref.copy()).EndCell().MustBeginParse()
			s.MustLoadUInt(shift)
			old := *s
			if !b.equalsSlice(s) || old != *s {
				t.Fatalf("equal n %d shift %d", n, shift)
			}
			if n > 0 {
				pos := uint(r.Intn(int(n)))
				b.data[pos/8] ^= 0x80 >> (pos % 8)
				if b.equalsSlice(s) || old != *s {
					t.Fatalf("changed bit %d in %d shift %d", pos, n, shift)
				}
				b.data[pos/8] ^= 0x80 >> (pos % 8)
			}
		}
	}
}

func TestAugValidateSiblingScratchWithRefs(t *testing.T) {
	d, err := NewAugDict(16, refExtraAugmentation{})
	if err != nil {
		t.Fatal(err)
	}
	for i := uint64(0); i < 64; i++ {
		key := (i * 521) & 0xffff
		if _, err = d.SetBuilderByUintKeyWithMode(key, BeginCell().MustStoreUInt(0, uint(1+i%48)), DictSetModeAdd); err != nil {
			t.Fatal(err)
		}
	}
	if !d.ValidateAll() {
		t.Fatal("mismatch after sibling recursion")
	}
	old := d.RootCell().HashKey()
	for i := uint64(0); i < 15; i++ {
		copy := d.Copy()
		if err = copy.DeleteByUintKey(i * 521); err != nil {
			t.Fatal(err)
		}
		if !copy.ValidateAll() || d.RootCell().HashKey() != old {
			t.Fatalf("delete %d affected another result", i)
		}
	}
}
