package cell

import "testing"

func TestLoadStringSnakeCursor(t *testing.T) {
	root := BeginCell().MustStoreUInt(0x11ff0022, 32).EndCell()
	for _, start := range []uint{0, 1, 8, 16} {
		for _, bits := range []uint{0, 7, 8, 15, 16} {
			s := root.MustBeginParse()
			if err := s.SkipBits(start); err != nil || !s.OnlyFirst(bits, 0) {
				t.Fatal(start, bits, err)
			}
			want := s.Copy().MustLoadBinarySnake()
			got, err := s.LoadStringSnake()
			if err != nil || got != string(want) || s.BitsLeft() != 0 {
				t.Fatalf("start %d bits %d: %q, %v", start, bits, got, err)
			}
		}
	}

	var empty Slice
	if got, err := empty.LoadStringSnake(); err != nil || got != "" {
		t.Fatal(got, err)
	}
}
