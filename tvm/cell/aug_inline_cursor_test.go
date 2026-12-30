package cell

import "testing"

func TestInlineCursorRestoreOnPanic(t *testing.T) {
	// Empty label, 16-bit extra, payload.
	input := BeginCell().MustStoreUInt(0, 2).MustStoreUInt(1, 16).MustStoreUInt(7, 3).EndCell().MustBeginParse()
	dst := Slice{cell: input.cell, bitStart: 2, bitEnd: 4}
	saved, original := *input, dst
	aug := ReadOnlyAugmentation{SkipExtraFn: func(s *Slice) error { return s.SkipBits(16) }}
	defer func() {
		if p := recover(); p != "skipper" || saved != *input || original != dst {
			t.Fatalf("panic %v or changed cursor", p)
		}
	}()
	_ = input.LoadAugDictInlineRootExtraInto(0, aug, func(s *Slice) error { s.MustLoadUInt(3); panic("skipper") }, &dst)
}
