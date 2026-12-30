package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/bits"
	"math/rand"
	"testing"
)

func TestBorrowedWalkWideOrderAndOwnedKeys(t *testing.T) {
	r := rand.New(rand.NewSource(27))
	for _, width := range []uint{1, 7, 9, 16, 63, 64, 65, 255, 256, 352, 881, 351, 353, 360} {
		count := min(56, 1<<min(width, 7))
		keys := uniqueRawAugKeys(r, width, count)
		plain := NewDict(width)
		aug, err := NewAugDict(width, testMetricAugmentation{})
		if err != nil {
			t.Fatal(err)
		}
		for i, key := range keys {
			value := BeginCell().MustStoreUInt(uint64(i+1), 16)
			if err = plain.SetBuilderByBytesKey(key, value); err != nil {
				t.Fatal(err)
			}
			if err = aug.SetBuilderByBytesKey(key, value); err != nil {
				t.Fatal(err)
			}
		}
		for _, rev := range []bool{false, true} {
			for _, signed := range []bool{false, true} {
				var want []DictItem
				budget := DefaultDictWalkBudget
				err := appendFixedDictEntries(&want, plain.root, width, BeginCell(), rev, signed, true, dictWalk{}, &budget)
				if err != nil {
					t.Fatal(err)
				}
				var cells []*Cell
				err = plain.ForEachBorrowed(rev, signed, func(v DictItemView) error {
					cells = append(cells, v.Key.BaseCell())
					return nil
				})
				if err != nil || len(cells) != len(want) {
					t.Fatalf("plain width %d n %d err %v", width, len(cells), err)
				}
				i := 0
				err = aug.ForEachBorrowed(rev, signed, func(v AugDictItemView) error {
					if v.Key.MustToCell().HashKey() != want[i].Key.HashKey() || cells[i].HashKey() != want[i].Key.HashKey() || v.Value.MustLoadUInt(16) != want[i].Value.MustLoadUInt(16) {
						t.Fatalf("width %d index %d rev=%t signed=%t", width, i, rev, signed)
					}
					i++
					return nil
				})
				if err != nil || i != len(want) {
					t.Fatalf("aug width %d n %d err %v", width, i, err)
				}
			}
		}
	}
}

func TestBorrowedWalkMixedChildren(t *testing.T) {
	base := dictReusePlain(t, []uint64{10, 11, 12, 13, 16, 24, 28, 30}, nil)
	for _, reverse := range []bool{false, true} {
		root := base.root.copy()
		loads := 0
		root.refs[0] = root.refs[0].WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }}))
		lazy, requests := dictReuseLazyRoot(t, root.refs[1])
		root.refs[1] = lazy
		all, err := base.Range(reverse, false)
		if err != nil {
			t.Fatal(err)
		}
		d := root.AsDict(16)
		stop := errors.New("stop")
		if err = d.ForEachBorrowed(reverse, false, func(DictItemView) error { return stop }); err != stop {
			t.Fatalf("early stop %v", err)
		}
		if reverse && loads != 0 || !reverse && len(requests.snapshot()) != 0 {
			t.Fatal("visited sibling after early stop")
		}
		i := 0
		if err = d.ForEachBorrowed(reverse, false, func(v DictItemView) error {
			if v.Key.MustToCell().HashKey() != all[i].Key.HashKey() {
				t.Fatalf("reverse=%t index %d", reverse, i)
			}
			i++
			return nil
		}); err != nil || i != len(all) || loads == 0 || len(requests.snapshot()) == 0 {
			t.Fatalf("mixed path: %d entries, %d traced, %v", i, loads, err)
		}
	}
}

func TestDictCollectWideTail(t *testing.T) {
	r := rand.New(rand.NewSource(184))
	for size := uint(72); size <= 1016; size++ {
		pos := 8 - size%8
		if pos+size > 1016 {
			continue
		}
		for start := uint(0); start < 24 && start+size <= 1023; start++ {
			src := make([]byte, (start+size+7)/8)
			r.Read(src)
			dst := make([]byte, (pos+size)/8)
			dst[0] = 0xff << (8 - pos)
			want := bytes.Clone(dst)
			for i := uint(0); i < size; i++ {
				if src[(start+i)/8]&(0x80>>((start+i)%8)) != 0 {
					want[(pos+i)/8] |= 0x80 >> ((pos + i) % 8)
				}
			}
			fillDictKeyTail(dst, pos, src, start)
			if !bytes.Equal(dst, want) {
				t.Fatalf("size=%d pos=%d start=%d", size, pos, start)
			}
		}
	}
}

func TestDictCollectBudgetAndFallback(t *testing.T) {
	r := rand.New(rand.NewSource(151))
	for _, width := range []uint{1, 7, 16, 63, 64, 65, 127, 256, 352, 812} {
		count := min(19, 1<<min(width, 7))
		d := NewDict(width)
		for i, key := range uniqueRawAugKeys(r, width, count) {
			if err := d.SetBuilderByBytesKey(key, BeginCell().MustStoreUInt(uint64(i), 16)); err != nil {
				t.Fatal(err)
			}
		}
		// An otherwise resident walk must hand this subtree to the regular
		// parser exactly once, with its initial prefix and remaining budget.
		root := d.root.copy()
		hits := 0
		root.refs[0] = root.refs[0].WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { hits++ }}))
		base := root.AsDict(width)
		var want []DictItem
		budget := DefaultDictWalkBudget
		if err := appendFixedDictEntries(&want, root, width, BeginCell(), false, false, true, dictWalk{}, &budget); err != nil {
			t.Fatal(err)
		}
		expected := hits
		if expected == 0 {
			t.Fatal("missing trace")
		}
		for units := 0; units <= 2*count; units++ {
			budget = DictWalkBudget(units)
			hits = 0
			items, err := base.LoadAllWithBudget(&budget)
			if units < 2*count-1 {
				if !errors.Is(err, ErrDictWalkLimit) || items != nil || budget != 0 {
					t.Fatalf("width=%d units=%d err=%v remaining=%d", width, units, err, budget)
				}
				continue
			}
			if err != nil || len(items) != count || int(budget) != units-(2*count-1) || hits != expected {
				t.Fatalf("width=%d count=%d hits=%d err=%v", width, len(items), hits, err)
			}
			for i, item := range items {
				if item.Key.MustToCell().HashKey() != want[i].Key.HashKey() || !item.Value.BitsEqual(want[i].Value) {
					t.Fatalf("key %d width=%d", i, width)
				}
			}
		}
		for _, rev := range []bool{false, true} {
			for _, signed := range []bool{false, true} {
				want = nil
				budget = DefaultDictWalkBudget
				if err := appendFixedDictEntries(&want, root, width, BeginCell(), rev, signed, true, dictWalk{}, &budget); err != nil {
					t.Fatal(err)
				}
				hits = 0
				got, err := base.Range(rev, signed)
				if err != nil || len(got) != count || hits != expected {
					t.Fatalf("width=%d hits=%d err=%v", width, hits, err)
				}
				for i, it := range got {
					if it.Key.HashKey() != want[i].Key.HashKey() || !it.Value.BitsEqual(want[i].Value) {
						t.Fatalf("width=%d index=%d", width, i)
					}
				}
			}
		}
	}
}

func appendFixedDictEntries(items *[]DictItem, root *Cell, remaining uint, prefix *Builder, rev bool, invertFirst bool, rootLevel bool, walk dictWalk, budget *DictWalkBudget) error {
	return emitFixedDictEntries(func(k *Cell, v Slice) { *items = append(*items, DictItem{Key: k, Value: &v}) }, root, remaining, prefix, rev, invertFirst, rootLevel, walk, budget)
}

func TestWordWalkLabels(t *testing.T) {
	ref := BeginCell().MustStoreUInt(7, 3).EndCell()
	for size := uint(1); size <= 64; size++ {
		for kind := range 4 {
			key := uint64(0xf38bc64ad6f8e715) >> (64 - size)
			for _, payload := range []uint{0, 1, 7, 23, 63} {
				b := BeginCell()
				switch kind {
				case 0:
					b.MustStoreBoolBit(false)
					for range size {
						b.MustStoreBoolBit(true)
					}
					b.MustStoreBoolBit(false).MustStoreUInt(key, size)
				case 1:
					b.MustStoreUInt(2, 2).MustStoreUInt(uint64(size), uint(bits.Len(size))).MustStoreUInt(key, size)
				case 2, 3:
					key = 0
					if kind == 3 {
						key = ^uint64(0) >> (64 - size)
					}
					b.MustStoreUInt(3, 2).MustStoreBoolBit(kind == 3).MustStoreUInt(uint64(size), uint(bits.Len(size)))
				}
				b.MustStoreUInt(^uint64(0)>>(64-payload), payload).MustStoreRef(ref)
				d := b.EndCell().AsDict(size)
				calls := 0
				budget := DictWalkBudget(1)
				err := d.ForEachRawWithBudget(&budget, false, func(k []byte, v Slice) error {
					calls++
					actual := [8]byte{}
					copy(actual[:], k)
					if len(k) != int((size+7)/8) || binary.BigEndian.Uint64(actual[:]) != key<<(64-size) || v.BitsLeft() != payload || v.RefsNum() != 1 || v.MustLoadRef().MustLoadUInt(3) != 7 {
						t.Fatalf("size=%d kind=%d payload=%d got %x", size, kind, payload, k)
					}
					return nil
				})
				if err != nil || budget != 0 || calls != 1 {
					t.Fatalf("size=%d kind=%d budget=%d calls=%d err=%v", size, kind, budget, calls, err)
				}
			}
		}
	}
}

func TestWordWalkDeferredBranches(t *testing.T) {
	d := NewDict(64)
	// A single spine with a deferred branch at every bit.
	for i := 0; i <= 64; i++ {
		if err := d.SetBuilderByUintKey(uint64(1)<<i, BeginCell().MustStoreUInt(uint64(i), 8)); err != nil {
			t.Fatal(err)
		}
	}
	for _, reverse := range []bool{false, true} {
		for _, signed := range []bool{false, true} {
			var want []DictItem
			budget := DefaultDictWalkBudget
			if err := appendFixedDictEntries(&want, d.root, 64, BeginCell(), reverse, signed, true, dictWalk{}, &budget); err != nil {
				t.Fatal(err)
			}
			i := 0
			err := d.ForEachBorrowed(reverse, signed, func(v DictItemView) error {
				if v.Key.MustLoadUInt(64) != want[i].Key.MustBeginParse().MustLoadUInt(64) || v.Value.MustLoadUInt(8) != want[i].Value.MustLoadUInt(8) {
					t.Fatalf("i=%d reverse=%v signed=%v", i, reverse, signed)
				}
				i++
				return nil
			})
			if err != nil || i != 65 {
				t.Fatalf("leaves=%d err=%v", i, err)
			}
		}
	}
	for visits := 0; visits <= 129; visits++ {
		budget := DictWalkBudget(visits)
		var prev uint64
		calls := 0
		err := d.ForEachRawWithBudget(&budget, false, func(k []byte, v Slice) error {
			next := binary.BigEndian.Uint64(k)
			if calls > 0 && prev >= next || next != uint64(1)<<v.MustLoadUInt(8) {
				t.Fatal("key order")
			}
			calls++
			prev = next
			return nil
		})
		if budget != 0 || calls != max(0, visits-64) || visits < 129 && err != ErrDictWalkLimit || visits == 129 && err != nil {
			t.Fatalf("visits=%d calls=%d remaining=%d err=%v", visits, calls, budget, err)
		}
	}
}
