package cell

import "testing"

func TestNearestBacktrackCharges(t *testing.T) {
	d := NewDict(8)
	for _, x := range []uint64{1, 4, 0x81, 0xa0} {
		v := BeginCell().MustStoreUInt(x, 8).EndCell()
		if err := d.Set(v, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		key   uint64
		equal bool
		want  uint64
		path  string
	}{
		{1, true, 1, "L0L0L"},
		{0, false, 1, "L0L0LL"},
		{4, false, 0x81, "L0L1L1L0L"},
		{0xa0, false, 0, "L1L1L"},
	} {
		var events []byte
		var trace *Trace
		trace = NewTrace(TraceHooks{
			OnLoad:  func(*Cell) { events = append(events, 'L') },
			OnChild: func(i int) *Trace { events = append(events, '0'+byte(i)); return trace },
		})
		for shift := uint(0); shift < 8; shift++ {
			events = events[:0]
			// A non-byte-aligned subslice with trailing data and a reference.
			q := BeginCell().MustStoreUInt(0, shift).MustStoreUInt(tc.key, 8).MustStoreUInt(7, 3).MustStoreRef(d.root).EndCell().MustBeginParse()
			if err := q.SkipBits(shift); err != nil {
				t.Fatal(err)
			}
			saved := *q
			key, v, err := d.Copy().SetTrace(trace).LookupNearestKeyBySlice(q, true, tc.equal, false)
			if saved != *q || string(events) != tc.path {
				t.Fatalf("query %x shift %d path %s want %s", tc.key, shift, events, tc.path)
			}
			if tc.want == 0 {
				if err != ErrNoSuchKeyInDict || key != nil || v != nil {
					t.Fatalf("upper boundary: %v", err)
				}
				continue
			}
			if err != nil || key.BitsSize() != 8 || key.RefsNum() != 0 || key.MustBeginParse().MustLoadUInt(8) != tc.want || v.MustLoadUInt(8) != tc.want {
				t.Fatalf("query %x shift %d want %x error %v", tc.key, shift, tc.want, err)
			}
		}
	}
}

func TestNearestEmptyKey(t *testing.T) {
	d := NewDict(0)
	if err := d.Set(BeginCell().EndCell(), BeginCell().MustStoreUInt(7, 3).EndCell()); err != nil {
		t.Fatal(err)
	}
	k, v, err := d.LookupNearestKeyBySlice(&Slice{}, true, true, false)
	if err != nil || k.BitsSize() != 0 || v.MustLoadUInt(3) != 7 {
		t.Fatalf("empty key: %v", err)
	}
}
