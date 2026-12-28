package tlb

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestValidatorFixedLayouts(t *testing.T) {
	// New named types use the field tags without selecting the direct decoders.
	type tagValidatorAddr ValidatorAddr
	type tagValidator Validator
	key := SigPubKeyED25519{Key: bytes.Repeat([]byte{0x55}, 32)}
	short := Validator{PublicKey: key, Weight: 0x8132456745232145}
	full := ValidatorAddr{PublicKey: key, Weight: short.Weight, ADNLAddr: bytes.Repeat([]byte{0x79}, 32)}
	for _, src := range []any{short, full} {
		root, err := ToCell(src)
		if err != nil {
			t.Fatal(err)
		}
		size := root.BitsSize()
		encoded := root.MustBeginParse().MustLoadSlice(size)
		check := func(data []byte, n, offset uint, skip bool) {
			t.Helper()
			b := cell.BeginCell().MustStoreUInt(0, offset).MustStoreSlice(data, n).MustStoreRef(root)
			s := b.EndCell().MustBeginParse()
			if err := s.SkipBits(offset); err != nil {
				t.Fatal(err)
			}
			ref := s.Copy()
			var got, want any
			var gotErr, wantErr error
			switch src.(type) {
			case ValidatorAddr:
				var g ValidatorAddr
				var w tagValidatorAddr
				weightView := s.Copy()
				gotErr = LoadFromCell(&g, s, skip)
				wantErr = LoadFromCell(&w, ref, skip)
				got, want = g, ValidatorAddr(w)
				if !skip {
					weight, err := LoadValidatorAddrWeight(weightView)
					if fmt.Sprint(err) != fmt.Sprint(gotErr) || weightView.BitsLeft() != s.BitsLeft() ||
						weightView.RefsNum() != s.RefsNum() || (err == nil && weight != g.Weight) {
						t.Fatalf("weight %d, err %v, %d bits left, want %d, %v, %d", weight, err, weightView.BitsLeft(), g.Weight, gotErr, s.BitsLeft())
					}
				}
				if gotErr == nil {
					g.PublicKey.Key[0] ^= 1
					if g.ADNLAddr[0] != full.ADNLAddr[0] || cap(g.PublicKey.Key) != 32 || cap(g.ADNLAddr) != 32 {
						t.Fatal("keys share writable capacity")
					}
					g.PublicKey.Key[0] ^= 1
				}
			case Validator:
				var g Validator
				var w tagValidator
				gotErr = LoadFromCell(&g, s, skip)
				wantErr = LoadFromCell(&w, ref, skip)
				got, want = g, Validator(w)
			}
			wantMessage := strings.ReplaceAll(fmt.Sprint(wantErr), "tlb.tagValidator", "tlb.Validator")
			if fmt.Sprint(gotErr) != wantMessage || !reflect.DeepEqual(got, want) || s.BitsLeft() != ref.BitsLeft() || s.RefsNum() != ref.RefsNum() {
				t.Fatalf("%T offset=%d bits=%d skip=%v: got %+v err=%v left=%d, want %+v err=%v left=%d", src, offset, n, skip, got, gotErr, s.BitsLeft(), want, wantErr, ref.BitsLeft())
			}
		}
		for offset := range uint(8) {
			check(encoded, size, offset, false)
			check(append(bytes.Clone(encoded), 0xb2), size+7, offset, false)
			check(encoded[1:], size-8, offset, true)
		}
		for n := range size {
			check(encoded, n, n%8, false)
		}
		for i := range 5 {
			data := bytes.Clone(encoded)
			data[i] ^= 1
			check(data, size, uint(i), false)
		}
	}
}
