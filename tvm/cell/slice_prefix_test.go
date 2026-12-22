package cell

import "testing"

func TestPreloadUInt16Padded(t *testing.T) {
	source := BeginCell().MustStoreUInt(0xebe4fb958faedfff, 64).EndCell()
	for offset := uint(0); offset <= 64; offset++ {
		cursor := source.MustBeginParse()
		if err := cursor.SkipBits(offset); err != nil {
			t.Fatal(err)
		}
		for left := uint(0); left <= 64-offset; left++ {
			view, err := cursor.PreloadSubslice(left, 0)
			if err != nil {
				t.Fatal(err)
			}
			n := min(left, uint(16))
			want := uint16(view.MustPreloadUInt(n)) << (16 - n)
			if got := view.PreloadUInt16Padded(); got != want || view.BitsLeft() != left {
				t.Fatalf("offset=%d length=%d got %04x want %04x", offset, left, got, want)
			}
		}
	}
}
