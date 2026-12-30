package cell

import (
	"fmt"
	"math/rand"
	"testing"
)

func TestWideLookupWindowBoundaries(t *testing.T) {
	r := rand.New(rand.NewSource(318))
	for _, width := range []uint{65, 79, 128, 255, 256, 257, 352, 769, 951} {
		keys := uniqueRawAugKeys(r, width, 120)
		p := NewDict(width)
		d, err := NewAugDict(width, testMetricAugmentation{})
		if err != nil {
			t.Fatal(err)
		}
		for i, key := range keys[:60] {
			v := BeginCell().MustStoreUInt(uint64(i), 16)
			if err = p.SetBuilderByBytesKey(key, v); err != nil {
				t.Fatal(err)
			}
			if err = d.SetBuilderByBytesKey(key, v); err != nil {
				t.Fatal(err)
			}
		}
		for _, key := range keys {
			for shift := uint(0); shift < 8; shift++ {
				src := BeginCell().MustStoreUInt(0, shift).MustStoreSlice(key, width).EndCell().MustBeginParse()
				src.MustLoadUInt(shift)
				for _, lenient := range []bool{false, true} {
					root := p.root
					if lenient {
						root = d.root
					}
					compareWideWalk(t, root, *src, dictWalk{lenient: lenient})
				}
			}
		}
	}
	d := NewDict(1023)
	for i := uint(0); i <= 132; i++ {
		if err := d.Set(wideTransitionKey(i, 1023), BeginCell().MustStoreUInt(uint64(i), 8).EndCell()); err != nil {
			t.Fatal(err)
		}
	}
	for i := uint(0); i < 140; i++ {
		compareWideWalk(t, d.root, *wideTransitionKey(i, 1023).MustBeginParse(), dictWalk{})
	}
}

func compareWideWalk(t *testing.T, c *Cell, k Slice, walk dictWalk) {
	t.Helper()
	var got, want Slice
	a, b := k, k
	actual := findWideDictKey(c, &a, &got, walk)
	reference := findKeyGenericInto(c, c.Trace(), &b, &want, walk)
	if got != want || fmt.Sprint(actual) != fmt.Sprint(reference) {
		t.Fatalf("key %d bits: got %+v %v want %+v %v", k.BitsLeft(), got, actual, want, reference)
	}
}

func TestWideLookupShortForkShape(t *testing.T) {
	var keyData [32]byte
	leaf := BeginCell().MustStoreUInt(6, 3).MustStoreUInt(255, 8).EndCell()
	for n := uint(2); n <= 10; n++ {
		for h := uint64(0); h < 256; h++ {
			b := BeginCell().MustStoreUInt(h>>(8-min(n, 8)), n).MustStoreRef(leaf).MustStoreRef(leaf)
			root := b.EndCell()
			for _, head := range []byte{0, 0x55, 0xaa, 0xff} {
				keyData[0] = head
				k := Cell{data: keyData[:], bitsSz: 256}
				for _, lenient := range []bool{false, true} {
					compareWideWalk(t, root, Slice{cell: &k, bitEnd: 256}, dictWalk{lenient: lenient})
				}
			}
		}
	}
}

func TestWidePrefixWindow(t *testing.T) {
	r := rand.New(rand.NewSource(125))
	data := make([]byte, 128)
	r.Read(data)
	for n := uint(64); n <= 1023; n++ {
		for x := uint(0); x < 8 && x+n <= 1023; x++ {
			a := BeginCell().MustStoreUInt(0, x).MustStoreSlice(data, n).EndCell().MustBeginParse()
			a.MustLoadUInt(x)
			for y := uint(0); y < 8 && y+n <= 1023; y++ {
				b := BeginCell().MustStoreUInt(0, y).MustStoreSlice(data, n)
				raw := Cell{data: b.dataSlice(), bitsSz: uint16(n + y)}
				right := Slice{cell: &raw, bitStart: uint16(y), bitEnd: raw.bitsSz}
				for _, at := range []uint{n, n - 1, 0, 55, 56, 63, uint(r.Intn(int(n)))} {
					if at < n {
						raw.data[(at+y)/8] ^= 0x80 >> ((at + y) % 8)
					}
					got, err := commonSlicePrefix(a, &right, n)
					if err != nil || got != at || a.BitsEqual(&right) != (at == n) {
						t.Fatalf("size=%d x=%d y=%d at=%d got=%d err=%v", n, x, y, at, got, err)
					}
					sign := 0
					if at < n {
						sign = 2*int(a.bitAt(at)) - 1
					}
					if a.LexCompare(&right) != sign {
						t.Fatalf("comparison size=%d x=%d y=%d at=%d", n, x, y, at)
					}
					if at < n {
						raw.data[(at+y)/8] ^= 0x80 >> ((at + y) % 8)
					}
				}
			}
		}
	}
}

func TestWideLookupLastLabel(t *testing.T) {
	var data [50]byte
	r := rand.New(rand.NewSource(2026))
	for _, width := range []uint{224, 225, 226, 255, 256, 257, 279, 280, 281, 282, 335, 336, 337, 338, 351, 352, 353, 391, 392, 393} {
		r.Read(data[:])
		data[(width-1)/8] &= 0xff << ((-width) & 7)
		d := NewDict(width)
		if err := d.SetBuilderByBytesKey(data[:(width+7)/8], BeginCell().MustStoreUInt(7, 3)); err != nil {
			t.Fatal(err)
		}
		if d.root.data[0]>>6 != 2 {
			t.Fatal("expected long label")
		}
		for shift := uint(0); shift < 8; shift++ {
			k := BeginCell().MustStoreUInt(0, shift).MustStoreSlice(data[:], width).EndCell()
			key := Cell{data: append([]byte(nil), k.data...), bitsSz: k.bitsSz}
			view := Slice{cell: &key, bitStart: uint16(shift), bitEnd: k.bitsSz}
			compareWideWalk(t, d.root, view, dictWalk{})
			for bit := shift; bit < shift+width; bit++ {
				key.data[bit/8] ^= 0x80 >> (bit & 7)
				compareWideWalk(t, d.root, view, dictWalk{})
				key.data[bit/8] ^= 0x80 >> (bit & 7)
			}
		}
	}
}
