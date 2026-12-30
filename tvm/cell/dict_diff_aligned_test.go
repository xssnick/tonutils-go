package cell

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"testing"
)

// Check every possible two-byte leading sequence against a bit cursor.
// An unsupported header may fall back to the full parser. A success must
// have the exact label bounds, encoding, shape and canonicality.
func TestDiffAlignedHeaders(t *testing.T) {
	rnd := rand.New(rand.NewSource(542))
	var x, y [maxCellDataBytes]byte
	widths := []uint{0, 1, 7, 8, 16, 31, 64, 255, 256, 257, 352, 768, 960, 1023}
	var accepted int
	for i := range 1 << 16 {
		_, _ = rnd.Read(x[:])
		x[0], x[1] = byte(i>>8), byte(i)
		y = x
		l, r := uint16(1023), uint16(1023)
		switch i % 5 {
		case 0:
			l = uint16(rnd.Intn(32))
		case 1:
			r = uint16(rnd.Intn(32))
		case 2:
			y[rnd.Intn(128)] ^= byte(1 << rnd.Intn(8))
		case 3:
			y[rnd.Intn(2)] ^= byte(1 << rnd.Intn(8))
		}
		a, b := Cell{bitsSz: l, data: x[:(l+7)/8]}, Cell{bitsSz: r, data: y[:(r+7)/8]}
		// Distinct cached values force label inspection, including words
		// other than the first eight bytes.
		b.hash0[(i/8)%32] = 1
		a.setRefsCount(2)
		b.setRefsCount(2)
		if i%7 == 0 {
			b.setRefsCount(rnd.Intn(5))
		}
		w := widths[rnd.Intn(len(widths))]
		aug, canonical := i&1 != 0, i&2 != 0
		n, end, ok := alignedDiffEdge(&a, &b, w, aug, canonical)
		if !ok {
			continue
		}
		accepted++
		if end == 0 || end > uint(r) || end > uint(l) {
			t.Fatalf("invalid bounds for %04x", i)
		}
		s := a.MustBeginParse()
		length, _, err := readLabelViewSlow(w, s)
		if err != nil || n != length || end != uint(s.bitStart) {
			t.Fatalf("header %04x: %d %d %v", i, n, end, err)
		}
		for j := uint(0); j < end; j++ {
			if keyBitAt(x[:], j) != keyBitAt(y[:], j) {
				t.Fatalf("header %04x: differing bit %d", i, j)
			}
		}
		var node fixedDictNode
		if err = parseDictDiffNode(&node, &b, nil, w, canonical, aug); err != nil {
			t.Fatalf("accepted %04x with remaining=%d canonical=%v: %v", i, w, canonical, err)
		}
	}
	if accepted == 0 {
		t.Fatal("no aligned labels accepted")
	}
}

func TestDiffRealignedReferences(t *testing.T) {
	rnd := rand.New(rand.NewSource(543))
	for _, width := range []uint{7, 16, 64, 65, 112, 256, 257, 352, 768, 960} {
		keys := uniqueRawAugKeys(rnd, width, 64)
		for _, k := range keys {
			k[len(k)-1] &= 0xff << ((-width) & 7)
		}
		x, err := NewAugDict(width, testRefValueAug{})
		if err != nil {
			t.Fatal(err)
		}
		a := NewDict(width)
		add := func(p *Dictionary, d *AugmentedDictionary, k []byte, v int) {
			b := BeginCell().MustStoreRef(BeginCell().MustStoreUInt(uint64(v), 16).EndCell())
			if err := p.SetBuilderByBytesKey(k, b); err != nil {
				t.Fatal(err)
			}
			if err := d.SetBuilderByBytesKey(k, b); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 48; i++ {
			add(a, x, keys[i], i)
		}
		b, y := a.Copy(), x.Copy()
		for i := 0; i < 16; i++ {
			if err := b.DeleteByBytesKey(keys[i]); err != nil {
				t.Fatal(err)
			}
			if err := y.DeleteByBytesKey(keys[i]); err != nil {
				t.Fatal(err)
			}
			add(b, y, keys[16+i], 80+i)
			add(b, y, keys[48+i], 112+i)
		}
		for _, reload := range []bool{false, true} {
			if reload {
				for _, c := range []**Cell{&b.root, &y.root} {
					*c, err = FromBOC((*c).ToBOC())
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, reverse := range []bool{false, true} {
				p, q, l, r := a, b, x, y
				if reverse {
					p, q, l, r = q, p, r, l
				}
				var last []byte
				var count int
				check := func(raw []byte, old, next Slice, hasOld, hasNew bool) error {
					if last != nil && bytes.Compare(last, raw) >= 0 {
						return fmt.Errorf("key order %x after %x", raw, last)
					}
					last = append(last[:0], raw...)
					count++
					i := 0
					for i < len(keys) && !bytes.Equal(raw, keys[i]) {
						i++
					}
					if i >= 64 || i >= 32 && i < 48 {
						return fmt.Errorf("unexpected key %d", i)
					}
					if reverse {
						old, next = next, old
						hasOld, hasNew = hasNew, hasOld
					}
					if hasOld != (i < 32) || hasNew != (i >= 16) {
						return errors.New("presence")
					}
					if hasOld && old.MustLoadRef().MustLoadUInt(16) != uint64(i) {
						return errors.New("old value")
					}
					if hasNew && next.MustLoadRef().MustLoadUInt(16) != uint64(i+64) {
						return errors.New("new value")
					}
					return nil
				}
				err = p.ScanDiffRaw(q, func(v DictDiffRawView) error {
					return check(v.Key, v.OldValue, v.NewValue, v.HasOld, v.HasNew)
				}, DictDiffCheckNewCanonicalLabels)
				if err != nil || count != 48 {
					t.Fatal(width, count, err)
				}
				count, last = 0, nil
				err = l.ScanDiffRaw(r, true, func(v AugDictDiffRawView) error {
					return check(v.Key, v.OldValueExtra, v.NewValueExtra, v.HasOld, v.HasNew)
				}, DictDiffCheckNewCanonicalLabels)
				if err != nil || count != 48 {
					t.Fatal(width, count, err)
				}
			}
		}
	}
}
