package cell

import (
	"math/bits"
	"math/rand"
	"testing"
)

func TestWideProbeTailAllOffsets(t *testing.T) {
	r := rand.New(rand.NewSource(27))
	for _, width := range []uint{256, 352} {
		for pos := uint(0); pos <= 60; pos++ {
			data := make([]byte, width/8)
			r.Read(data)
			key := Cell{bitsSz: uint16(width), data: data}
			remaining := width - pos
			base := BeginCell().MustStoreUInt(2, 2).MustStoreUInt(uint64(remaining), uint(bits.Len(remaining)))
			if err := base.storeBitRange(data, pos, remaining); err != nil {
				t.Fatal(err)
			}
			// The reference and trailing payload exercise the exact leaf cursor.
			leaf := base.MustStoreUInt(31, 5).MustStoreRef(BeginCell().EndCell()).EndCell()
			for i := uint(0); i < pos; i++ {
				leaf = BeginCell().MustStoreUInt(0, 2).MustStoreRef(leaf).MustStoreRef(leaf).EndCell()
			}
			query := Slice{cell: &key, bitEnd: key.bitsSz}
			compareWideWalk(t, leaf, query, dictWalk{})
			for bit := pos; bit < width; bit++ {
				data[bit/8] ^= 0x80 >> (bit % 8)
				compareWideWalk(t, leaf, query, dictWalk{})
				data[bit/8] ^= 0x80 >> (bit % 8)
			}
		}
	}
}

func TestWideProbeMixedCells(t *testing.T) {
	data := make([]byte, 32)
	key := Cell{bitsSz: 256, data: data}
	query := Slice{cell: &key, bitEnd: key.bitsSz}
	leaf := BeginCell().MustStoreUInt(2, 2).MustStoreUInt(255, 8).MustStoreSlice(data, 255).EndCell()
	lazy, _ := dictReuseLazyRoot(t, leaf)
	var n int
	trace := NewTrace(TraceHooks{OnLoad: func(*Cell) { n++ }})
	for _, c := range []*Cell{lazy, leaf.WithTrace(trace)} {
		root := BeginCell().MustStoreUInt(0, 2).MustStoreRef(c).MustStoreRef(leaf).EndCell()
		a, b := query, query
		var got, want Slice
		if err := findWideDictKey(root, &a, &got, dictWalk{}); err != nil {
			t.Fatal(err)
		}
		if err := findKeyGenericInto(root, nil, &b, &want, dictWalk{}); err != nil {
			t.Fatal(err)
		}
		if got.MustToCell().HashKey() != want.MustToCell().HashKey() || got.Trace() != want.Trace() {
			t.Fatal("mixed cell")
		}
	}
	if n != 2 {
		t.Fatalf("traced loads %d", n)
	}
}
