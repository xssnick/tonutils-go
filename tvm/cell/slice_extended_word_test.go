package cell

import (
	"fmt"
	"math/rand"
	"testing"
)

func checkExtendedWord(t *testing.T, src Slice, n uint) {
	t.Helper()
	var want uint64
	big, err := src.PreloadBigUInt(n)
	if err == nil {
		if !big.IsUint64() {
			err = ErrTooBigValue
		} else {
			want = big.Uint64()
		}
	}
	for _, preload := range []bool{false, true} {
		s := src
		var got uint64
		var e error
		if preload {
			got, e = s.PreloadUInt(n)
		} else {
			got, e = s.LoadUInt(n)
		}
		after := src
		if !preload && err == nil {
			after.bitStart += uint16(n)
		}
		if got != want || fmt.Sprint(e) != fmt.Sprint(err) || s != after {
			t.Fatalf("unsigned pos=%d width=%d preload=%v got %d,%v at %d want %d,%v at %d", src.bitStart, n, preload, got, e, s.bitStart, want, err, after.bitStart)
		}
	}
	var signed int64
	big, err = src.PreloadBigInt(n)
	if err == nil {
		if !big.IsInt64() {
			err = ErrTooBigValue
		} else {
			signed = big.Int64()
		}
	}
	s := src
	got, e := s.LoadInt(n)
	after := src
	if err == nil {
		after.bitStart += uint16(n)
	}
	if got != signed || fmt.Sprint(e) != fmt.Sprint(err) || s != after {
		t.Fatalf("signed pos=%d width=%d got %d,%v at %d want %d,%v at %d", src.bitStart, n, got, e, s.bitStart, signed, err, after.bitStart)
	}
}

func TestExtendedWordMatchesBigInt(t *testing.T) {
	r := rand.New(rand.NewSource(3619))
	for n := uint(0); n <= 258; n++ {
		for shift := uint(0); shift < 8; shift++ {
			pos := shift + uint(r.Intn(32))*8
			end := pos + n
			data := make([]byte, (end+7)/8)
			r.Read(data)
			s := Slice{cell: &Cell{data: data, bitsSz: uint16(end)}, bitStart: uint16(pos), bitEnd: uint16(end)}
			checkExtendedWord(t, s, n)
			if n > 0 {
				short := s
				short.bitEnd--
				checkExtendedWord(t, short, n)
			}
			if n <= 64 {
				continue
			}
			for _, hi := range []bool{false, true} {
				for j := pos; j <= end-64; j++ {
					mask := byte(0x80 >> (j % 8))
					if hi {
						data[j/8] |= mask
					} else {
						data[j/8] &^= mask
					}
				}
				checkExtendedWord(t, s, n)
				for _, j := range []uint{pos, pos + (n-64)/2, end - 65, end - 64} {
					mask := byte(0x80 >> (j % 8))
					data[j/8] ^= mask
					checkExtendedWord(t, s, n)
					data[j/8] ^= mask
				}
			}
		}
	}
	for _, width := range []uint{259, 1023, ^uint(0)} {
		checkExtendedWord(t, Slice{}, width)
	}
}

func TestCoinsMatchesVarUInt(t *testing.T) {
	r := rand.New(rand.NewSource(9453))
	for pos := uint(0); pos < 16; pos++ {
		for n := uint(0); n <= 15; n++ {
			for _, pad := range []bool{false, true} {
				data := make([]byte, n)
				r.Read(data)
				if pad && n > 8 {
					clear(data[:n-8])
				}
				raw := BeginCell().MustStoreUInt(^uint64(0)>>(64-pos), pos).MustStoreUInt(uint64(n), 4).MustStoreSlice(data, n*8).EndCell()
				for left := uint(0); left <= 4+n*8; left++ {
					s := Slice{cell: raw, bitStart: uint16(pos), bitEnd: uint16(pos + left)}
					orig := s
					reference := s
					big, e := reference.LoadVarUInt(16)
					var want uint64
					if e == nil {
						if big.IsUint64() {
							want = big.Uint64()
						} else {
							e = ErrTooBigValue
						}
					}
					if e != nil {
						reference = orig
					}
					got, err := s.LoadCoins()
					if want != got || fmt.Sprint(err) != fmt.Sprint(e) || s != reference {
						t.Fatalf("n=%d pos=%d left=%d got %d,%v at %d want %d,%v at %d", n, pos, left, got, err, s.bitStart, want, e, reference.bitStart)
					}
				}
			}
		}
	}
}
