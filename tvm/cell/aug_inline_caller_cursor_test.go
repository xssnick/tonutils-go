package cell

import (
	"errors"
	"testing"
)

func TestAugInlineSkippersSeeOriginalCursor(t *testing.T) {
	ref := BeginCell().EndCell()
	// Skip a prefix, then read hml_short with a zero-bit key. Both the
	// extra and the value consume a reference. Leave a suffix after them.
	b := BeginCell().MustStoreUInt(1, 1).MustStoreRef(ref)
	b.MustStoreUInt(0, 2).MustStoreUInt(1, 1).MustStoreRef(ref)
	b.MustStoreUInt(2, 2).MustStoreRef(ref).MustStoreUInt(5, 3).MustStoreRef(ref)
	root := b.EndCell()
	stop := errors.New("stop in skipper")

	for _, tc := range []struct {
		name string
		fail int
	}{
		{"success", 0},
		{"extra-error", 1},
		{"value-error", 2},
		{"replay-error", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := root.MustBeginParse()
			src.SkipFirst(1, 1)
			dst := ref.MustBeginParse()
			before, saved := *src, *dst
			calls := 0
			skip := func(s *Slice, n uint) error {
				calls++
				if src.BitsLeft() != before.BitsLeft() || src.RefsNum() != before.RefsNum() || *dst != saved {
					t.Errorf("call %d: caller sees %d bits, %d refs, want %d bits, %d refs",
						calls, src.BitsLeft(), src.RefsNum(), before.BitsLeft(), before.RefsNum())
				}
				if !s.SkipFirst(n, 1) {
					t.Fatal("short skipper input")
				}
				if calls == tc.fail {
					return stop
				}
				return nil
			}
			aug := ReadOnlyAugmentation{SkipExtraFn: func(s *Slice) error { return skip(s, 1) }}
			value := func(s *Slice) error { return skip(s, 2) }
			err := src.LoadAugDictInlineRootExtraInto(0, aug, value, dst)
			if tc.fail != 0 {
				if !errors.Is(err, stop) || calls != tc.fail || *src != before || *dst != saved {
					t.Fatalf("error=%v, calls=%d, changed source=%t, destination=%t", err, calls, *src != before, *dst != saved)
				}
				return
			}
			if err != nil || calls != 3 {
				t.Fatalf("error=%v, calls=%d", err, calls)
			}
			if dst.BitsLeft() != 1 || dst.RefsNum() != 1 || dst.MustPreloadUInt(1) != 1 {
				t.Fatal("incorrect extra bounds")
			}
			if src.BitsLeft() != 3 || src.RefsNum() != 1 || src.MustPreloadUInt(3) != 5 {
				t.Fatal("incorrect trailing data")
			}
		})
	}
}
