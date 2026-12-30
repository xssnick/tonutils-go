package tlb

import (
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestStandardAddressTagPair(t *testing.T) {
	var body [33]byte
	for i := range body {
		body[i] = 0xff
	}
	// All seven checked bits vary independently. Keep the unrelated flag bits set.
	for head := uint64(0); head < 16; head++ {
		for dest := uint64(0); dest < 8; dest++ {
			msg := cell.BeginCell().MustStoreUInt(head&8|7, 4).
				MustStoreUInt(head&7, 3).MustStoreSlice(body[:], 264).
				MustStoreUInt(dest, 3).MustStoreSlice(body[:], 264).EndCell()
			for _, bits := range []uint{537, 538} {
				s := msg.MustBeginParse()
				if !s.OnlyFirst(bits, 0) {
					t.Fatal("address fixture")
				}
				want := head == 4 && dest == 4 && bits == 538
				cursor := *s
				if want {
					cursor.SkipFirst(538, 0)
				}
				if skipStandardMsgAddresses(s) != want || *s != cursor {
					t.Fatalf("head=%04b dest=%03b bits=%d", head, dest, bits)
				}
			}
		}
	}
}

func TestInternalLTBoundary(t *testing.T) {
	const lt = 0x81020304050607ff
	var body [33]byte
	body[0] = 0x81
	dict := cell.NewDict(32)
	if err := dict.SetIntKey(big.NewInt(3), cell.BeginCell().MustStoreUInt(1, 5).MustStoreUInt(7, 8).EndCell()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		ihr  uint
	}{
		{"ordinary", 0}, {"anycast", 0}, {"depth0", 0}, {"depth31", 0},
		{"leadingZero", 0}, {"wide", 0}, {"extra", 0}, {"missingRef", 0},
		{"ihr1", 1}, {"ihr2", 2}, {"ihr4", 4}, {"ihr8", 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode, ihr := tc.name, tc.ihr
			b := cell.BeginCell().MustStoreUInt(4, 4).MustStoreUInt(4, 3).MustStoreSlice(body[:], 264)
			switch mode {
			case "anycast":
				b.MustStoreUInt(5, 3).MustStoreUInt(1, 5).MustStoreBoolBit(true)
			case "depth0":
				b.MustStoreUInt(5, 3).MustStoreUInt(0, 5)
			case "depth31":
				b.MustStoreUInt(5, 3).MustStoreUInt(31, 5)
			default:
				b.MustStoreUInt(4, 3)
			}
			b.MustStoreSlice(body[:], 264)
			offset := b.BitsUsed()
			n, value := uint(6), uint64(0x800000000003)
			if mode == "wide" {
				n, value = 7, 0x80000000000003
			} else if mode == "leadingZero" {
				value = 3
			}
			b.MustStoreUInt(uint64(n), 4).MustStoreUInt(value, n*8)
			if mode == "extra" {
				b.MustStoreDict(dict)
			} else {
				b.MustStoreBoolBit(mode == "missingRef")
			}
			b.MustStoreUInt(uint64(ihr), 4).MustStoreSlice(body[:], ihr*8)
			b.MustStoreUInt(15, 4).MustStoreSlice(body[:], 120)
			msg := b.MustStoreUInt(lt, 64).MustStoreUInt(0xfedcba98, 32).EndCell()
			view, err := parseIntMsgInfoView(msg)
			when, ltErr := messageCreatedLT(msg)
			if mode == "depth0" || mode == "depth31" || mode == "missingRef" {
				if err == nil || ltErr == nil || when != 0 || view != (intMsgInfoView{}) {
					t.Fatalf("invalid input returned %+v, %x, %v, %v", view, when, err, ltErr)
				}
				return
			}
			want := rawGrams{ln: uint64(n), value: gramsU128{lo: value}}
			if err != nil || ltErr != nil || when != lt || view.valueGrams != want || view.ihrFee.ln != uint64(ihr) ||
				view.valueExtra.present != (mode == "extra") || mode == "extra" && view.valueExtra.root != msg.MustPeekRef(0) {
				t.Fatalf("view=%+v lt=%x errors=%v, %v", view, when, err, ltErr)
			}
			s := msg.MustBeginParse()
			if !s.SkipFirst(offset, 0) {
				t.Fatal("amount offset")
			}
			before := *s
			got, skip, ok := shortInternalAmounts(s)
			fast := n == 6 && ihr == 0 && mode != "extra"
			if *s != before || ok != fast || ok && (got != want || skip != 13+8*(n+15)) {
				t.Fatalf("amount=%+v skip=%d fast=%t", got, skip, ok)
			}
			// Only the fast path leaves created_at unread on success.
			left := uint(0)
			if fast {
				left = 32
			}
			cursor := before
			if got, err := internalCreatedLT(&cursor); err != nil || got != lt || cursor.BitsLeft() != left || cursor.RefsNum() != 0 {
				t.Fatalf("created_lt returned %x, %v, %d bits left", got, err, cursor.BitsLeft())
			}
			if !s.SkipLast(1, 0) {
				t.Fatal("truncation")
			}
			before = *s
			if _, _, ok := shortInternalAmounts(s); ok || *s != before {
				t.Fatal("short created_at accepted or cursor changed")
			}
			if got, err := internalCreatedLT(s); err == nil || got != 0 || s.BitsLeft() != 31 {
				t.Fatalf("truncated created_at returned %x, %v, %d bits left", got, err, s.BitsLeft())
			}
		})
	}
}
