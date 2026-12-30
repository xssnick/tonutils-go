package cell

import (
	"errors"
	"testing"
)

type wrapperProbeAug struct {
	ReadOnlyAugmentation
	payload         *Cell
	events          string
	failAt, panicAt int
	failure         error
}

func (a *wrapperProbeAug) mark(k string) error {
	a.events += k
	if len(a.events) == a.panicAt {
		panic(a.failure)
	}
	if len(a.events) == a.failAt {
		return a.failure
	}
	return nil
}
func (a *wrapperProbeAug) EmptyExtra(dst *Builder) error {
	if *dst != (Builder{}) {
		return errors.New("reused a dirty builder")
	}
	if err := dst.StoreBuilder(a.payload.ToBuilder()); err != nil {
		return err
	}
	return a.mark("E")
}
func (a *wrapperProbeAug) SkipExtra(v *Slice) error {
	if err := v.SkipBitsAndRefs(a.payload.BitsSize(), int(a.payload.RefsNum())); err != nil {
		return err
	}
	return a.mark("S")
}

func TestAugEnvelopeFields(t *testing.T) {
	marker := BeginCell().MustStoreUInt(6, 3).EndCell()
	for n := uint(0); n <= 256; n++ {
		for _, ones := range []bool{false, true} {
			b := BeginCell()
			if err := b.StoreSameBit(ones, n); err != nil {
				t.Fatal(err)
			}
			if n%13 == 12 {
				b.MustStoreRef(marker)
			}
			payload := b.EndCell()
			for off := uint(0); off < 8; off++ {
				top := BeginCell().MustStoreUInt(0, off+1).MustStoreBuilder(b).MustStoreUInt(5, 3).MustStoreRef(marker).EndCell()
				u := top.MustBeginParse()
				if err := u.SkipBits(off); err != nil {
					t.Fatal(err)
				}
				a := &wrapperProbeAug{payload: payload}
				d, err := u.LoadAugDict(16, a, false)
				if err != nil || a.events != "ESE" || u.BitsLeft() != 3 || u.RefsNum() != 1 || u.MustLoadUInt(3) != 5 {
					t.Fatalf("extra n=%d ones=%v offset=%d calls=%q err=%v", n, ones, off, a.events, err)
				}
				if got := d.GetRootExtra(); got == nil || got.HashKey() != payload.HashKey() || !equalCellContents(got, payload) {
					t.Fatalf("payload n=%d", n)
				}
				a.events = ""
				x, err := NewAugDict(16, a)
				if err != nil || x.GetRootExtra().HashKey() != payload.HashKey() || a.events != "E" {
					t.Fatal("constructor", n, err)
				}
				if err = d.Validate(); err != nil || a.events != "EE" {
					t.Fatal("validation", n, err)
				}
			}
		}
	}
}
func TestAugEnvelopeFailures(t *testing.T) {
	payload := BeginCell().MustStoreUInt(0x1f, 5).EndCell()
	leaf := BeginCell().MustStoreUInt(0, 2).MustStoreBuilder(payload.ToBuilder()).EndCell()
	fork := BeginCell().MustStoreUInt(0, 2).MustStoreRef(leaf).MustStoreRef(leaf).MustStoreBuilder(payload.ToBuilder()).EndCell()
	for _, full := range []bool{false, true} {
		b := BeginCell().MustStoreBoolBit(full)
		if full {
			b.MustStoreRef(fork)
		}
		src := b.MustStoreBuilder(payload.ToBuilder()).MustStoreUInt(3, 2).MustStoreRef(payload).EndCell()
		for _, panics := range []bool{false, true} {
			for k := 1; k <= 3; k++ {
				a := &wrapperProbeAug{payload: payload, failure: errors.New("stop")}
				u := src.MustBeginParse()
				if panics {
					a.panicAt = k
				} else {
					a.failAt = k
				}
				func() {
					defer func() {
						got := recover()
						if panics && got != a.failure || !panics && got != nil {
							t.Fatalf("panic %v", got)
						}
					}()
					_, err := u.LoadAugDict(1, a, false)
					if !panics && !errors.Is(err, a.failure) {
						t.Fatal("wrong error", err)
					}
				}()
				wantBits := []uint{8, 7, 2}[k-1]
				wantRefs := 1
				if full && k == 1 {
					wantRefs++
				}
				wantCalls := "ESE"
				if full {
					wantCalls = "ESS"
				}
				if u.BitsLeft() != wantBits || u.RefsNum() != wantRefs || a.events != wantCalls[:k] {
					t.Fatalf("full=%v step=%d got %d/%d calls=%s", full, k, u.BitsLeft(), u.RefsNum(), a.events)
				}
				a.events, a.failAt, a.panicAt = "", 0, 0
				if _, e := src.MustBeginParse().LoadAugDict(1, a, false); e != nil || a.events != wantCalls {
					t.Fatalf("after failure: %v %q", e, a.events)
				}
			}
		}
	}
}

func TestAugEnvelopeMismatch(t *testing.T) {
	child := BeginCell().MustStoreUInt(1, 1).EndCell()
	for n := uint(1); n <= 512; n++ {
		data := BeginCell()
		if err := data.StoreSameBit(true, n); err != nil {
			t.Fatal(err)
		}
		a := &wrapperProbeAug{payload: data.EndCell()}
		root := BeginCell().MustStoreUInt(0, 2).MustStoreRef(child).MustStoreRef(child).MustStoreBuilder(data).EndCell()
		bad := BeginCell()
		if err := bad.StoreSameBit(true, n-1); err != nil {
			t.Fatal(err)
		}
		bad.MustStoreUInt(0, 1)
		src := BeginCell().MustStoreBoolBit(true).MustStoreRef(root).MustStoreBuilder(bad).EndCell()
		s := src.MustBeginParse()
		if _, err := s.LoadAugDict(16, a, false); err == nil || s.BitsLeft() != 0 || s.RefsNum() != 0 || a.events != "ESS" {
			t.Fatalf("changed bit accepted n=%d err=%v calls=%s", n, err, a.events)
		}
		p, err := src.MustBeginParse().LoadAugDict(16, a, true)
		if err != nil {
			t.Fatal(err)
		}
		if p.Validate() == nil {
			t.Fatalf("mismatch not detected n=%d", n)
		}
	}
}
