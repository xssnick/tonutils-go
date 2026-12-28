package cell

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"testing"
)

func TestDictValueOffsetHeaders(t *testing.T) {
	// All possible first two bytes, including non-canonical encodings.
	// Accepted shortcuts must consume exactly the same bits as readLabelView.
	var data [128]byte
	c := &Cell{data: data[:], bitsSz: 1023}
	for _, remaining := range []uint{0, 1, 7, 16, 63, 64, 256, 1023} {
		for prefix := range 1 << 16 {
			binary.BigEndian.PutUint16(data[:], uint16(prefix))
			length, end, ok := dictValueOffset(c, remaining)
			if !ok {
				continue
			}
			s := Slice{cell: c, bitEnd: c.bitsSz}
			want, _, err := readLabelView(remaining, &s)
			if err != nil || want != length || uint(s.bitStart) != end {
				t.Fatalf("remaining %d header %04x: got %d,%d want %d,%d (%v)",
					remaining, prefix, length, end, want, s.bitStart, err)
			}
			c.bitsSz = uint16(end - 1)
			if _, _, ok = dictValueOffset(c, remaining); ok {
				t.Fatalf("accepted truncated %04x, remaining %d, end %d", prefix, remaining, end)
			}
			c.bitsSz = 1023
		}
	}
}

func TestFixedDictNodeFastPathMatchesGeneric(t *testing.T) {
	// Every first header byte with random tails, sizes and ref counts,
	// including truncated and special nodes.
	rnd := rand.New(rand.NewSource(1))
	child := BeginCell().EndCell()
	fast := 0
	for i := range 200_000 {
		var data [128]byte
		rnd.Read(data[:])
		data[0] = byte(i)
		c := &Cell{data: data[:], bitsSz: uint16(rnd.Intn(1024))}
		if i%3 != 0 {
			c.bitsSz = uint16(rnd.Intn(40))
		}
		c.data = c.data[:(c.bitsSz+7)/8]

		refs := rnd.Intn(5)
		c.setRefsCount(refs)
		for r := range refs {
			c.refs[r] = child
		}
		c.setSpecial(i%50 == 0)

		remaining := uint(rnd.Intn(1024))
		if i%2 == 0 {
			remaining = uint(rnd.Intn(20))
		}
		if _, _, ok := dictValueOffset(c, remaining); ok {
			fast++
		}

		got, err := parseFixedDictNodeWithTrace(c, remaining, nil)
		want, wantErr := parseFixedDictNodeGeneric(c, remaining, nil)
		if fmt.Sprint(err) != fmt.Sprint(wantErr) || got != want {
			t.Fatalf("%d bits, %d refs, remaining %d, data %x: got %+v (%v), want %+v (%v)",
				c.bitsSz, refs, remaining, c.data, got, err, want, wantErr)
		}
	}
	if fast < 50_000 {
		t.Fatalf("only %d nodes took the fast path", fast)
	}
}

func TestCountFixedDictLeavesFallback(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(0, 2).EndCell()
	traceLoads := 0
	trace := NewTrace(TraceHooks{OnLoad: func(*Cell) { traceLoads++ }})
	first := leaf.WithTrace(trace)
	// The first child is visited even when the second ref is missing.
	malformed := BeginCell().MustStoreUInt(0, 2).MustStoreRef(first).EndCell()
	if _, err := countFixedDictLeaves(malformed, 1); !errors.Is(err, ErrNoMoreRefs) || traceLoads != 1 {
		t.Fatalf("malformed fork: %v, trace loads %d", err, traceLoads)
	}
	fork := BeginCell().MustStoreUInt(0, 2).MustStoreRef(first).MustStoreRef(first).EndCell()
	n, err := countFixedDictLeaves(fork, 1)
	if err != nil || n != 2 || traceLoads != 3 {
		t.Fatalf("shared traced child: %d, %v, trace loads %d", n, err, traceLoads)
	}
	// A unary label whose terminator is beyond the first two bytes.
	long := BeginCell().MustStoreUInt(0x7fff, 16).MustStoreUInt(0, 16).EndCell()
	if n, err = countFixedDictLeaves(long, 15); err != nil || n != 1 {
		t.Fatalf("long unary label: count=%d, %v", n, err)
	}
}

func TestDictValueWalkStrictShapeAndTrace(t *testing.T) {
	value := BeginCell().MustStoreUInt(17, 8).EndCell()
	leaf := BeginCell().MustStoreUInt(0, 2).MustStoreRef(value).EndCell()
	root := BeginCell().MustStoreUInt(0, 2).MustStoreRef(leaf).MustStoreRef(leaf).EndCell()
	if !root.AsDict(1).ValidateAll() {
		t.Fatal("rejected shared leaves")
	}
	withExtra := BeginCell().MustStoreUInt(0, 3).MustStoreRef(leaf).MustStoreRef(leaf).EndCell()
	if withExtra.AsDict(1).ValidateAll() {
		t.Fatal("accepted augmented fork as plain")
	}
	if _, err := withExtra.AsDict(1).ForEachRefValue(nil); !errors.Is(err, ErrInvalidDictForkNode) {
		t.Fatalf("plain ref fork: %v", err)
	}

	stop := errors.New("stop")
	visited := 0
	_, err := root.AsDict(1).ForEachRefValue(func(ref *Cell) error {
		visited++
		if ref != value {
			t.Fatal("different ref")
		}
		return stop
	})
	if !errors.Is(err, stop) || visited != 1 {
		t.Fatalf("early stop: visits=%d err=%v", visited, err)
	}
	loads := 0
	traced := leaf.WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) { loads++ }}))
	fork := BeginCell().MustStoreUInt(0, 2).MustStoreRef(traced).MustStoreRef(leaf).EndCell()
	if !fork.AsDict(1).ValidateAll() || loads != 1 {
		t.Fatalf("validation loads %d", loads)
	}
	if n, err := fork.AsDict(1).ForEachRefValue(nil); err != nil || n != 2 || loads != 2 {
		t.Fatalf("walk count=%d loads=%d err=%v", n, loads, err)
	}
}

func TestDictValueWalkRawMatchesTraced(t *testing.T) {
	for _, width := range []uint{0, 7, 16, 63, 64, 65, 256, 511, 1023} {
		d := NewDict(width)
		for i := range min(65, 1<<min(width, 7)) {
			key := BeginCell().MustStoreUInt(uint64(i), min(width, 7))
			if width > 7 {
				if i%2 == 0 || width == 1023 {
					if err := key.StoreSameBit(i%2 != 0, width-7); err != nil {
						t.Fatal(err)
					}
				} else {
					var buf [128]byte
					for j := range buf {
						buf[j] = byte(i*53 + j*73)
					}
					key.MustStoreSlice(buf[:], width-7)
				}
			}
			if err := d.SetBuilder(key.EndCell(), BeginCell().MustStoreUInt(uint64(i), 8)); err != nil {
				t.Fatalf("width %d key %d: %v", width, i, err)
			}
		}
		var trace *Trace
		trace = NewTrace(TraceHooks{OnLoad: func(*Cell) {}, OnChild: func(int) *Trace { return trace }})
		get := func(dict *Dictionary) ([]string, DictWalkBudget) {
			budget := DefaultDictWalkBudget
			var out []string
			if err := dict.ForEachRawWithBudget(&budget, false, func(key []byte, v Slice) error {
				out = append(out, string(key)+string(byte(v.MustLoadUInt(8))))
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			return out, budget
		}
		got, remaining := get(d)
		want, tracedRemaining := get(d.Copy().SetTrace(trace))
		if len(got) != len(want) || remaining != tracedRemaining {
			t.Fatalf("width %d: different callbacks or budget", width)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("width %d key %d got %x want %x", width, i, got[i], want[i])
			}
		}
	}
}
