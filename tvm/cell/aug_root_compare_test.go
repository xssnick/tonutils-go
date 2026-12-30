package cell

import (
	"errors"
	"testing"
)

func TestAugRootExtraWindows(t *testing.T) {
	child := BeginCell().EndCell()
	for _, width := range []uint{0, 8, 256} {
		for _, n := range []uint{0, 1, 7, 9, 47, 63, 64, 65, 215, 256, 711, 1019} {
			extra := BeginCell()
			if err := extra.StoreSameBit(true, n); err != nil {
				t.Fatal(err)
			}
			root := BeginCell().MustStoreUInt(0, 2).MustStoreBuilder(extra).MustStoreUInt(1, 1)
			if width != 0 {
				root.MustStoreRef(child).MustStoreRef(child)
			}
			node := root.EndCell()
			calls := 0
			skip := ReadOnlyAugmentation{SkipExtraFn: func(s *Slice) error { calls++; return s.SkipBitsAndRefs(n, 0) }}
			wrapper := BeginCell().MustStoreUInt(1, 1).MustStoreRef(node).MustStoreBuilder(extra).MustStoreUInt(0, 1).EndCell().MustBeginParse()
			d, err := wrapper.LoadAugDict(width, skip, false)
			if err != nil || calls != 2 || wrapper.BitsLeft() != 1 || !extra.EqualsCell(d.GetRootExtra()) {
				t.Fatalf("width=%d n=%d calls=%d err=%v", width, n, calls, err)
			}
			if n > 0 {
				calls = 0
				bad := BeginCell().MustStoreUInt(1, 1).MustStoreRef(node).MustStoreBuilder(extra)
				bad.data[n/8] ^= 0x80 >> (n % 8)
				badView := bad.EndCell().MustBeginParse()
				if _, err = badView.LoadAugDict(width, skip, false); err == nil || err.Error() != "augmented dict root extra mismatch" || calls != 2 {
					t.Fatalf("mismatch n=%d calls=%d err=%v", n, calls, err)
				}
			}
		}
	}
}

func TestAugRootExtraSkipError(t *testing.T) {
	signal := errors.New("stop at node")
	calls := 0
	skip := ReadOnlyAugmentation{SkipExtraFn: func(s *Slice) error {
		calls++
		if calls == 2 {
			return signal
		}
		return s.SkipBitsAndRefs(1, 0)
	}}
	root := BeginCell().MustStoreUInt(0, 3).EndCell()
	wrapper := BeginCell().MustStoreUInt(2, 2).MustStoreRef(root).EndCell().MustBeginParse()
	if _, err := wrapper.LoadAugDict(0, skip, false); !errors.Is(err, signal) || calls != 2 || wrapper.BitsLeft() != 0 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}
