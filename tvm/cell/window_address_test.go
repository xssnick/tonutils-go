package cell

import (
	"bytes"
	"math/rand"
	"testing"

	"github.com/xssnick/tonutils-go/address"
)

func TestWindowStandardAddress(t *testing.T) {
	r := rand.New(rand.NewSource(276))
	leaf := BeginCell().EndCell()
	var account [34]byte
	for start := uint(0); start <= 757; start++ {
		r.Read(account[:])
		wc := byte(start * 13)
		b := wordTestPrefix(t, leaf, start)
		prefix := [2]byte{0x80 | wc>>3, wc << 5}
		for _, size := range []int{0, 7, 31, 32, 34} {
			original := account
			addr := address.NewAddress(0, wc, account[:size:size])
			x, want := b, b
			var problem error
			if start > 756 {
				problem = ErrNotFit1023
			} else {
				copyWindowReference(want.data[:], start, prefix[:], 0, 11)
				want.bitsSz += 11
				if size < 32 {
					problem = ErrSmallSlice
				} else {
					copyWindowReference(want.data[:], start+11, account[:], 0, 256)
					want.bitsSz += 256
				}
			}
			if err := x.StoreAddr(addr); err != problem || want != x || original != account {
				t.Fatal("write", start, size, err)
			}
			if problem != nil {
				continue
			}
			raw := &Cell{data: want.data[:(want.bitsSz+7)/8], bitsSz: uint16(want.bitsSz)}
			s := Slice{cell: raw, bitStart: uint16(start), bitEnd: raw.bitsSz}
			got, err := s.LoadAddr()
			if err != nil || s.BitsLeft() != 0 || got.Workchain() != int32(int8(wc)) || !bytes.Equal(got.Data(), account[:32]) || got.Anycast() != nil {
				t.Fatal("read", start, size, err)
			}
			got.Data()[0] ^= 255
			if want != x {
				t.Fatal("address retained original bytes", start)
			}
			if start < 8 && size == 32 {
				for n := uint16(0); n < 267; n++ {
					s.bitStart = uint16(start)
					s.bitEnd = s.bitStart + n
					var consumed uint16
					switch {
					case n >= 11:
						consumed = 11
					case n >= 3:
						consumed = 3
					case n >= 2:
						consumed = 2
					}
					if _, err := s.LoadAddr(); err == nil || s.bitStart != uint16(start)+consumed {
						t.Fatal("short standard address", start, n, err, s.bitStart)
					}
				}
			}
		}
	}
}

func TestWindowStoreSelf(t *testing.T) {
	leaf := BeginCell().EndCell()
	for n := uint(0); n <= 511; n++ {
		x := wordTestPrefix(t, leaf, n)
		orig := x
		want := x
		copyWindowReference(want.data[:], n, orig.data[:], 0, n)
		want.bitsSz += n
		want.refs[1] = leaf
		want.refsNum = 2
		if err := x.StoreBuilder(&x); err != nil || want != x {
			t.Fatal(n, err)
		}
	}
}
