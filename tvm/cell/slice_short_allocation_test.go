package cell_test

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestShortSliceReadBeforeAllocation(t *testing.T) {
	s := cell.BeginCell().MustStoreUInt(0xad, 8).ToSlice()
	if err := s.SkipBits(3); err != nil {
		t.Fatal(err)
	}
	before := *s
	const size = 1023
	for _, preload := range []bool{false, true} {
		read, into := s.LoadSlice, s.LoadSliceInto
		if preload {
			read, into = s.PreloadSlice, s.PreloadSliceInto
		}
		var got []byte
		var err error
		// Compare with reporting exactly the same error to the Into
		// caller, without assuming how the error itself is allocated.
		baseline := testing.AllocsPerRun(25, func() {
			err = into(nil, size)
		})
		want := cell.NotEnoughDataError{Has: 5, Need: size}
		if err != want || *s != before {
			t.Fatalf("Into preload=%t: err=%v left=%d", preload, err, s.BitsLeft())
		}
		allocs := testing.AllocsPerRun(25, func() {
			got, err = read(size)
		})
		if got != nil || err != want || *s != before {
			t.Fatalf("preload=%t: got=%x err=%v left=%d", preload, got, err, s.BitsLeft())
		}
		if allocs > baseline {
			t.Errorf("preload=%t: allocations=%g, same error via Into=%g", preload, allocs, baseline)
		}
	}
}

func TestSliceReadOwnsBytes(t *testing.T) {
	s := cell.BeginCell().MustStoreUInt(0xaadeff, 24).ToSlice()
	if err := s.SkipBits(8); err != nil {
		t.Fatal(err)
	}
	for _, read := range []func(uint) ([]byte, error){s.PreloadSlice, s.LoadSlice} {
		z, err := read(0)
		if err != nil || z == nil || len(z) != 0 || s.BitsLeft() != 16 {
			t.Fatalf("zero width: got %x err=%v left=%d", z, err, s.BitsLeft())
		}
	}
	aligned, err := s.PreloadSlice(8)
	if err != nil || len(aligned) != 1 || aligned[0] != 0xde {
		t.Fatalf("aligned: got %x err=%v", aligned, err)
	}
	clear(aligned)
	copyOfCursor := *s
	owned := copyOfCursor.MustLoadSlice(16)
	if len(owned) != 2 || owned[0] != 0xde || owned[1] != 0xff || copyOfCursor.BitsLeft() != 0 {
		t.Fatalf("aligned load: got %x left=%d", owned, copyOfCursor.BitsLeft())
	}
	clear(owned)
	src := *s
	a, err := s.PreloadSlice(9)
	if err != nil || len(a) != 2 || a[0] != 0xde || a[1] != 0x80 || *s != src {
		t.Fatalf("preload: got %x err=%v left=%d", a, err, s.BitsLeft())
	}
	clear(a)
	b, err := s.LoadSlice(9)
	if err != nil || len(b) != 2 || b[0] != 0xde || b[1] != 0x80 || s.BitsLeft() != 7 {
		t.Fatalf("load: got %x err=%v left=%d", b, err, s.BitsLeft())
	}
	clear(b)
	if tail, err := s.LoadUInt(7); err != nil || tail != 127 {
		t.Fatalf("tail: got %d err=%v", tail, err)
	}
	if v := src.MustLoadUInt(16); v != 0xdeff {
		t.Fatalf("read modified original bytes: %x", v)
	}
}
