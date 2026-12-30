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

func TestPreloadUIntPaddedBounds(t *testing.T) {
	var p [128]byte
	for i := range p {
		p[i] = byte(79*i + 53)
	}
	// A view can end before the end of the last data byte or be followed by
	// more data in the same cell. The two padding methods must ignore it.
	for _, n := range []uint{1, 7, 8, 15, 16, 31, 32, 55, 56, 63, 64, 65, 66, 72, 97, 1023} {
		root := BeginCell().MustStoreSlice(p[:], n).EndCell()
		for pos := uint(0); pos <= n; pos++ {
			base := root.MustBeginParse()
			base.SkipFirst(pos, 0)
			var want uint64
			for width := uint(0); width <= min(n-pos, 129); width++ {
				if width > 0 && width <= 64 {
					bit := pos + width - 1
					want |= uint64(p[bit>>3]>>(7-bit%8)&1) << (64 - width)
				}
				view := *base
				view.OnlyFirst(width, 0)
				before := view
				a, b := view.PreloadUInt16Padded(), view.PreloadUInt64Padded()
				if a != uint16(want>>48) || b != want || view != before {
					t.Fatalf("size=%d pos=%d width=%d got %04x/%016x want %016x", n, pos, width, a, b, want)
				}
			}
		}
	}
}
