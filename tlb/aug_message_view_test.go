package tlb

import (
	"fmt"
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestRawGramsWireAndBounds(t *testing.T) {
	var padding [128]byte
	for i := range padding {
		padding[i] = byte(0xc3 + 19*i)
	}
	for n := uint(0); n <= 15; n++ {
		for shift := uint(0); shift < 8; shift++ {
			payload := padding
			if shift&1 != 0 {
				payload[0] = 0
			}
			full := cell.BeginCell().MustStoreUInt(0, shift).MustStoreUInt(uint64(n), 4).MustStoreSlice(payload[:], n*8).MustStoreUInt(7, 3).EndCell()
			s := full.MustBeginParse()
			s.SkipFirst(shift, 0)
			start := *s
			g, err := loadRawGrams(s)
			if err != nil || s.BitsLeft() != 3 || s.MustLoadUInt(3) != 7 || g.ln != uint64(n) {
				t.Fatalf("length %d shift %d: %v", n, shift, err)
			}
			a, e1 := g.integer()
			b, e2 := g.value128()
			want := new(big.Int).SetBytes(payload[:n])
			valid := n == 0 || payload[0] != 0
			if (e1 == nil) != valid || (e2 == nil) != valid || valid && (a.Cmp(want) != 0 || b.String() != want.String()) {
				t.Fatalf("length %d shift %d: %v %v", n, shift, e1, e2)
			}

			for keep := uint(0); keep < 4+8*n; keep++ {
				trunc := start
				trunc.OnlyFirst(keep, 0)
				_, err = loadRawGrams(&trunc)
				left := keep
				if keep >= 4 {
					left -= 4
				}
				if err == nil || trunc.BitsLeft() != left {
					t.Fatalf("length %d shift %d truncated at %d: %v, %d bits left", n, shift, keep, err, trunc.BitsLeft())
				}
			}

			for _, prefix := range []uint{shift, 1019 - 8*n, 1020 - 8*n, 1019, 1020, 1023} {
				got := cell.BeginCell().MustStoreSlice(padding[:], prefix)
				ref := cell.BeginCell().MustStoreSlice(padding[:], prefix)
				expected := ref.StoreUInt(uint64(n), 4)
				if expected == nil && n > 0 {
					expected = ref.StoreSlice(payload[:n], 8*n)
				}
				err = g.appendTo(got)
				if fmt.Sprint(err) != fmt.Sprint(expected) || got.EndCell().HashKey() != ref.EndCell().HashKey() {
					t.Fatalf("length %d shift %d prefix %d: %v, want %v", n, shift, prefix, err, expected)
				}
			}
		}
	}
}

func TestMessageViewTimeAndAmounts(t *testing.T) {
	var data [33]byte
	for i := range data {
		data[i] = byte(0xa6 + 3*i)
	}
	const lt = 0x8c1180f33cc98dea
	for n := uint(0); n <= 15; n++ {
		for fee := uint(0); fee <= 15; fee++ {
			for _, varAddr := range []bool{false, true} {
				b := cell.BeginCell().MustStoreUInt(4, 4)
				for j := 0; j < 2; j++ {
					if varAddr && j == 0 {
						b.MustStoreUInt(6, 3).MustStoreUInt(111, 9).MustStoreUInt(21, 32).MustStoreSlice(data[:], 111)
					} else {
						b.MustStoreUInt(4, 3).MustStoreSlice(data[:], 8+256)
					}
				}
				b.MustStoreUInt(uint64(n), 4).MustStoreSlice(data[:], n*8).MustStoreBoolBit(false)
				b.MustStoreUInt(0, 4).MustStoreUInt(uint64(fee), 4).MustStoreSlice(data[:], fee*8)
				b.MustStoreUInt(lt, 64).MustStoreUInt(0xede1d250, 32)
				c := b.EndCell()
				v, err := parseIntMsgInfoView(c)
				if err != nil {
					t.Fatal(err)
				}
				amount, err := v.valueGrams.integer()
				when, e := messageCreatedLT(c)
				if err != nil || e != nil || amount.Cmp(new(big.Int).SetBytes(data[:n])) != 0 || when != lt || v.valueExtra.present || v.ihrFee.ln != 0 {
					t.Fatalf("value %d fee %d var %t: %v %v, lt=%x", n, fee, varAddr, err, e, when)
				}
				// The creation time is available, but one bit of created_at is missing.
				bits := c.BitsSize() - 1
				bad := cell.BeginCell().MustStoreSlice(c.MustBeginParse().MustLoadSlice(bits), bits).EndCell()
				_, err = parseIntMsgInfoView(bad)
				_, e = messageCreatedLT(bad)
				if err == nil || e == nil {
					t.Fatalf("truncated message: value %d fee %d var %t", n, fee, varAddr)
				}
			}
		}
	}
}

func TestMessageViewMetadataTail(t *testing.T) {
	msg := synthMsgFull(t, synthMsgParams{value: 17})
	for _, emitted := range []bool{false, true} {
		for _, tag := range []uint64{0, 1, 7, 15} {
			for _, addr := range []uint64{0, 2, 4, 5, 6} {
				for _, bits := range []uint{63, 64} {
					b := cell.BeginCell().MustStoreUInt(5, 4).MustStoreUInt(96, 8).MustStoreUInt(0, 8).
						MustStoreUInt(0, 4).MustStoreRef(msg).MustStoreBoolBit(emitted)
					if emitted {
						b.MustStoreUInt(123456, 64)
					}
					// Depth zero for anycast and an oversized variable address
					// distinguish the nonstandard encodings from addr_std.
					b.MustStoreBoolBit(true).MustStoreUInt(tag, 4).MustStoreUInt(0xe4c3b9, 32).
						MustStoreUInt(addr, 3)
					var body [33]byte
					if addr == 6 {
						body[0] = 255
						body[1] = 128
					}
					b.MustStoreSlice(body[:], 8+256).MustStoreUInt(117, bits)
					env := b.EndCell()
					view, err := parseMsgEnvelopeView(env)
					valid := tag == 0 && addr == 4 && bits == 64
					if (err == nil) != valid || valid && view.hasEmittedLT != emitted {
						t.Fatalf("emitted %t tag %d initiator %d length %d: %v", emitted, tag, addr, bits, err)
					}
					// The queue's emission-only reader stops before the metadata.
					view, err = parseMsgEnvelopeEmissionView(env)
					if err != nil || view.hasEmittedLT != emitted || emitted && view.emittedLT != 123456 {
						t.Fatalf("emission: emitted %t tag %d initiator %d length %d: %v", emitted, tag, addr, bits, err)
					}
				}
			}
		}
	}
}
