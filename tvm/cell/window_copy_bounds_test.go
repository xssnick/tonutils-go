package cell

import (
	"bytes"
	"io"
	"math/rand"
	"testing"
)

func copyWindowReference(dst []byte, pos uint, data []byte, start, n uint) {
	for i := uint(0); i < n; i++ {
		d := pos + i
		x := start + i
		bit := (data[x/8] >> (7 - x%8)) & 1
		dst[d/8] |= bit << (7 - d%8)
	}
}

func checkWindowRead(t *testing.T, data []byte, start, n uint, preload bool, short bool) {
	t.Helper()
	var out, ref [132]byte
	for j := range out {
		out[j] = 0xd5
	}
	ref = out
	count := (n + 7) / 8
	if short && count != 0 {
		count--
	}
	src := Slice{cell: &Cell{data: data, bitsSz: uint16(start + n)}, bitStart: uint16(start), bitEnd: uint16(start + n)}
	old := src
	dst := out[1 : 1+count : 1+count]
	var err error
	if preload {
		err = src.PreloadSliceInto(dst, n)
	} else {
		err = src.LoadSliceInto(dst, n)
	}
	if short && n != 0 {
		if err != io.ErrShortBuffer || old != src || out != ref {
			t.Fatal("short buffer", start, n, err)
		}
		return
	}
	if err != nil {
		t.Fatal(start, n, err)
	}
	if !preload {
		old.bitStart += uint16(n)
	}
	clear(ref[1 : 1+count])
	copyWindowReference(ref[1:], 0, data, start, n)
	if old != src || out != ref {
		t.Fatal("window", start, n, preload)
	}
	// A source failure takes precedence over a short result.
	saved := old
	saved.bitStart = uint16(start)
	src = saved
	if err = src.LoadSliceInto(dst, n+1); err == nil || err == io.ErrShortBuffer || src != saved || out != ref {
		t.Fatal("invalid source", start, n, err)
	}
}

func TestWindowCopyBounds(t *testing.T) {
	var data [128]byte
	rand.New(rand.NewSource(16433)).Read(data[:])
	for start := uint(0); start < 8; start++ {
		for n := uint(0); n+start <= 1023; n++ {
			end := (start + n + 7) / 8
			for _, v := range [][]byte{data[:end:end], data[:]} {
				checkWindowRead(t, v, start, n, true, false)
				checkWindowRead(t, v, start, n, false, false)
			}
			checkWindowRead(t, data[:end:end], start, n, false, true)
			if n == 0 {
				continue
			}
			expected := make([]byte, (n+7)/8)
			copyWindowReference(expected, 0, data[:], start, n)
			// In-place shifting is possible when a BOC buffer is borrowed.
			tmp := data
			src := Slice{cell: &Cell{data: tmp[:end:end], bitsSz: uint16(start + n)}, bitStart: uint16(start), bitEnd: uint16(start + n)}
			if err := src.PreloadSliceInto(tmp[:len(expected)], n); err != nil || !bytes.Equal(expected, tmp[:len(expected)]) || !bytes.Equal(tmp[len(expected):], data[len(expected):]) {
				t.Fatal("in-place", start, n, err)
			}
		}
	}
	for start := uint(8); start <= 1023; start++ {
		checkWindowRead(t, data[:], start, 1023-start, false, false)
	}
}

func TestWindowStoreBounds(t *testing.T) {
	var data [128]byte
	rand.New(rand.NewSource(53)).Read(data[:])
	leaf := BeginCell().EndCell()
	for start := uint(0); start < 8; start++ {
		for n := uint(0); n+start <= 1023; n++ {
			count := (n + 7) / 8
			b := wordTestPrefix(t, leaf, start)
			expect := b
			copyWindowReference(expect.data[:], start, data[:], 0, n)
			expect.bitsSz += n
			for _, view := range [][]byte{data[:count:count], data[:]} {
				v := b
				if err := v.StoreSlice(view, n); err != nil || v != expect {
					t.Fatal("store", start, n, err)
				}
				v.truncateBits(start)
				if v != b {
					t.Fatal("rollback", start, n)
				}
			}
			if count > 0 {
				v := b
				if err := v.StoreSlice(data[:count-1], n); err != ErrSmallSlice || v != b {
					t.Fatal("source", start, n, err)
				}
			}
			if err := b.StoreSlice(nil, 1024-start); err != ErrNotFit1023 {
				t.Fatal("full", start, n, err)
			}
		}
	}
}

func TestWindowAppendBounds(t *testing.T) {
	var data [128]byte
	rand.New(rand.NewSource(8163)).Read(data[:])
	leaf := BeginCell().EndCell()
	for src := uint(0); src < 8; src++ {
		for dest := uint(0); dest < 8; dest++ {
			base := wordTestPrefix(t, leaf, dest)
			for n := uint(0); n+max(src, dest) <= 1023; n++ {
				want := base
				copyWindowReference(want.data[:], dest, data[:], src, n)
				want.bitsSz += n
				end := (src + n + 7) / 8
				for _, view := range [][]byte{data[:end:end], data[:]} {
					v := base
					if err := v.storeBitRange(view, src, n); err != nil || v != want {
						t.Fatal("append", src, dest, n, err)
					}
				}
				if n > 0 {
					v := base
					if err := v.storeBitRange(data[:end-1], src, n); err != ErrSmallSlice || v != base {
						t.Fatal("short append", err, src, dest, n)
					}
				}
			}
		}
	}
}
