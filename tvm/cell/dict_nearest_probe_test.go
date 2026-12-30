package cell

import (
	"bytes"
	"fmt"
	"math/big"
	"math/rand"
	"testing"
)

// Use the full path on the same tree and require identical errors,
// cursor boundaries and owned keys. No special cells occur in this data.
type nearestFullWalk struct{}

func (nearestFullWalk) ResolveDictNodeCell(*Cell) (*Cell, error) { panic("unexpected special cell") }
func TestNearestResidentAndFull(t *testing.T) {
	r := rand.New(rand.NewSource(406))
	for _, width := range []uint{1, 2, 7, 9, 16, 31, 32, 63, 64, 65, 72, 127, 255, 256, 257, 352, 881} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			d := NewDict(width)
			a, e := NewAugDict(width, testMetricAugmentation{})
			if e != nil {
				t.Fatal(e)
			}
			keys := uniqueRawAugKeys(r, width, 1<<min(width, 6))
			for i, key := range keys {
				v := BeginCell().MustStoreUInt(uint64(i), 16)
				if e := d.SetBuilderByBytesKey(key, v); e != nil {
					t.Fatal(e)
				}
				if e := a.SetBuilderByBytesKey(key, v); e != nil {
					t.Fatal(e)
				}
			}
			for _, aug := range []bool{false, true} {
				root := d.root
				if aug {
					root = a.root
				}
				for _, key := range keys {
					for _, change := range []bool{false, true} {
						query := bytes.Clone(key)
						if change {
							j := uint(r.Intn(int(width)))
							query[j/8] ^= 0x80 >> (j & 7)
						}
						off := uint(r.Intn(8))
						target := BeginCell().MustStoreUInt((1<<off)-1, off).MustStoreSlice(query, width).EndCell().MustBeginParse()
						target.MustLoadUInt(off)
						before := *target
						for flags := 0; flags < 8; flags++ {
							next, eq, invert := flags&1 != 0, flags&2 != 0, flags&4 != 0
							k, v, err := fixedDictLookupNearestSlice(root, width, target, nil, next, eq, invert, dictWalk{lenient: aug})
							want, ref, e := fixedDictLookupNearestSlice(root, width, target, nil, next, eq, invert, dictWalk{lenient: aug, resolver: nearestFullWalk{}})
							if fmt.Sprint(e) != fmt.Sprint(err) || (want == nil) != (k == nil) || (ref == nil) != (v == nil) || before != *target {
								t.Fatalf("query %x aug=%t flags=%d: %v / %v", query, aug, flags, err, e)
							}
							if e == nil && (k.HashKey() != want.HashKey() || !bytes.Equal(k.data, want.data) || k.BitsSize() != width || *v != *ref) {
								t.Fatalf("query %x aug=%t flags=%d: %x / %x", query, aug, flags, k.data, want.data)
							}
						}
					}
				}
			}
		})
	}
}
func TestNearestKeyOwnership(t *testing.T) {
	d := NewDict(16)
	for i := int64(0); i < 16; i++ {
		if err := d.SetBuilderByUintKey(uint64(i), BeginCell().MustStoreUInt(uint64(i*2), 8)); err != nil {
			t.Fatal(err)
		}
	}
	plain := BeginCell().MustStoreUInt(7, 16).EndCell()
	extra := BeginCell().MustStoreUInt(7, 16).MustStoreRef(plain).EndCell()
	raw := &Cell{bitsSz: 16, data: []byte{0, 7}}
	loads := 0
	traced := plain.WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }}))
	for _, input := range []*Cell{plain, extra, raw, traced} {
		key, value, e := d.LookupNearestKey(input, true, true, false)
		if e != nil || key.HashKey() != plain.HashKey() || key.BitsSize() != 16 || key.Trace() != nil || key.RefsNum() != 0 || value.MustLoadUInt(8) != 14 {
			t.Fatalf("cell %p: %v", input, e)
		}
		if key == input {
			t.Fatal("returned the caller's search cell")
		}
	}
	if loads != 1 {
		t.Fatalf("key loads = %d", loads)
	}
	var results [16]*Cell
	query := new(big.Int)
	for i := range results {
		key, value, e := d.LookupNearestKeyByInt(query.SetInt64(int64(i)), false, true, true)
		if e != nil || value.MustLoadUInt(8) != uint64(i*2) {
			t.Fatalf("integer %d: %v", i, e)
		}
		results[i] = key
	}
	for i, k := range results {
		want := BeginCell().MustStoreUInt(uint64(i), 16).EndCell()
		if k.HashKey() != want.HashKey() || !bytes.Equal(k.data, want.data) {
			t.Fatalf("aliased %d", i)
		}
	}
	source := extra.MustBeginParse()
	before := *source
	k, v, e := d.LookupNearestKeyBySlice(source, false, true, false)
	if e != nil || k.HashKey() != plain.HashKey() || *source != before || v.MustLoadUInt(8) != 14 || k.RefsNum() != 0 {
		t.Fatal("slice", e)
	}
}

func TestFinishDictKey(t *testing.T) {
	r := rand.New(rand.NewSource(441))
	var key [128]byte
	for width := uint(0); width <= 1023; width++ {
		r.Read(key[:])
		want := BeginCell().MustStoreSlice(key[:], width).EndCell()
		got := newCellWithData(len(want.data))
		got.bitsSz = uint16(width)
		copy(got.data, want.data)
		finishOrdinaryLeaf(got)
		if got.HashKey() != want.HashKey() || got.GetType() != want.GetType() || got.Depth() != want.Depth() || !bytes.Equal(got.ToBOC(), want.ToBOC()) {
			t.Fatalf("width %d", width)
		}
	}
}

// The first word can end inside a label. A short suffix across bit 64
// must be reread at its own position, even on an unaligned key slice.
func TestNearestAcrossQueryWord(t *testing.T) {
	for _, pos := range []uint{1, 8, 45, 59, 60, 61, 62, 63, 64, 65, 123, 128} {
		for _, suffix := range []uint{1, 3, 7, 17, 32, 55, 56, 57, 63, 64, 65} {
			width := pos + suffix
			d := NewDict(width)
			key := make([]byte, (width+7)/8)
			for bit := pos; bit < width; bit += 2 {
				key[bit/8] |= 0x80 >> (bit & 7)
			}
			for i := 0; i < 2; i++ {
				if err := d.SetBuilderByBytesKey(key, BeginCell().MustStoreUInt(uint64(i), 1)); err != nil {
					t.Fatal(err)
				}
				key[(pos-1)/8] ^= 0x80 >> ((pos - 1) & 7)
			}
			for off := uint(0); off < 8; off++ {
				for miss := 0; miss < 2; miss++ {
					target := BeginCell().MustStoreUInt((1<<off)-1, off).MustStoreSlice(key, width).EndCell().MustBeginParse()
					target.MustLoadUInt(off)
					before := *target
					for flags := 0; flags < 8; flags++ {
						next, eq, invert := flags&1 != 0, flags&2 != 0, flags&4 != 0
						k, v, err := fixedDictLookupNearestSlice(d.root, width, target, nil, next, eq, invert, dictWalk{})
						ref, val, e := fixedDictLookupNearestSlice(d.root, width, target, nil, next, eq, invert, dictWalk{resolver: nearestFullWalk{}})
						if err != e || before != *target || (k == nil) != (ref == nil) || (v == nil) != (val == nil) ||
							e == nil && (k.HashKey() != ref.HashKey() || *v != *val) {
							t.Fatalf("position %d, suffix %d, offset %d, miss %d, flags %d: %v vs %v", pos, suffix, off, miss, flags, err, e)
						}
					}
					key[(width-1)/8] ^= 0x80 >> ((width - 1) & 7)
				}
			}
		}
	}
}
