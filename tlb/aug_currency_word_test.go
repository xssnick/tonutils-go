package tlb

import (
	"fmt"
	"math/big"
	"math/rand"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestAugCurrencyBoundary(t *testing.T) {
	// Match the field-at-a-time cursor on truncated inputs, non-minimal
	// encodings and present dictionaries with and without a reference.
	rnd := rand.New(rand.NewSource(98563))
	for _, fees := range []bool{false, true} {
		for i := range 8192 {
			var data [19]byte
			rnd.Read(data[:])
			off := uint(i % 8)
			n := uint(i / 8 % 137)
			b := cell.BeginCell().MustStoreUInt(0, off).MustStoreSlice(data[:], n)
			if i%3 == 0 {
				b.MustStoreRef(cell.BeginCell().EndCell())
			}
			s := b.EndCell().MustBeginParse()
			s.SkipFirst(off, 0)
			ref := *s
			old := func() error {
				if fees {
					if err := skipGrams(&ref); err != nil {
						return err
					}
				}
				if err := skipGrams(&ref); err != nil {
					return err
				}
				_, err := ref.LoadMaybeRef()
				return err
			}
			expected := old()
			var err error
			if fees {
				err = (AugInMsgDescr{}).SkipExtra(s)
			} else {
				err = (AugOutMsgDescr{}).SkipExtra(s)
			}
			if fmt.Sprint(err) != fmt.Sprint(expected) || *s != ref {
				t.Fatalf("trial %d fees %v: got %d bits/%d refs %v, want %d/%d %v", i, fees, s.BitsLeft(), s.RefsNum(), err, ref.BitsLeft(), ref.RefsNum(), expected)
			}
		}
	}
}

func TestAugCurrencyCompactSum(t *testing.T) {
	rnd := rand.New(rand.NewSource(90321))
	number := func(n int) *big.Int {
		if n == 0 {
			return new(big.Int)
		}
		b := make([]byte, n)
		rnd.Read(b)
		b[0] |= 0x80
		return new(big.Int).SetBytes(b)
	}
	for _, fees := range []bool{false, true} {
		for i := range 4096 {
			makeInput := func(fee, amount *big.Int, off uint) *cell.Slice {
				b := cell.BeginCell().MustStoreUInt(0, off)
				if fees {
					b.MustStoreBigCoins(fee)
				}
				s := b.MustStoreBigCoins(amount).MustStoreBoolBit(false).EndCell().MustBeginParse()
				s.SkipFirst(off, 0)
				return s
			}
			a, b := number(rnd.Intn(5)), number(rnd.Intn(5))
			c, d := number(rnd.Intn(10)), number(rnd.Intn(10))
			x, y := makeInput(a, c, uint(i%8)), makeInput(b, d, uint(i/8%8))
			off := uint(i / 64 % 8)
			got, want := cell.BeginCell().MustStoreUInt(0, off), cell.BeginCell().MustStoreUInt(0, off)
			var err error
			if fees {
				want.MustStoreBigCoins(new(big.Int).Add(a, b))
				err = (AugInMsgDescr{}).CombineExtra(x, y, got)
			} else {
				err = (AugOutMsgDescr{}).CombineExtra(x, y, got)
			}
			want.MustStoreBigCoins(new(big.Int).Add(c, d)).MustStoreBoolBit(false)
			if err != nil || x.BitsLeft() != 0 || y.BitsLeft() != 0 || got.EndCell().HashKey() != want.EndCell().HashKey() {
				t.Fatalf("trial %d fees %v: %v", i, fees, err)
			}
		}
	}
}

func TestAugCurrencyCompactFallback(t *testing.T) {
	for _, fees := range []bool{false, true} {
		for i := range 4 {
			makeInput := func(regular bool) *cell.Slice {
				b := cell.BeginCell()
				if fees {
					b.MustStoreCoins(8000)
				}
				if regular {
					return b.MustStoreCoins(800000).MustStoreBoolBit(false).EndCell().MustBeginParse()
				}
				switch i {
				case 0:
					b.MustStoreUInt(1, 4).MustStoreUInt(0, 8).MustStoreBoolBit(false)
				case 1:
					b.MustStoreCoins(8000).MustStoreBoolBit(true).MustStoreRef(cell.BeginCell().EndCell())
				case 2:
					b.MustStoreCoins(8000).MustStoreBoolBit(false).MustStoreUInt(0, 8)
				case 3:
					b.MustStoreCoins(8000).MustStoreBoolBit(false)
				}
				return b.EndCell().MustBeginParse()
			}
			x, y := makeInput(true), makeInput(false)
			xb, yb := *x, *y
			dst := cell.BeginCell()
			if i == 3 {
				if err := dst.StoreSameBit(false, 1019); err != nil {
					t.Fatal(err)
				}
			}
			used := dst.BitsUsed()
			if combineSmallCurrency(dst, x, y, fees) || *x != xb || *y != yb || dst.BitsUsed() != used {
				t.Fatalf("fallback %d fees %v changed state", i, fees)
			}
		}
	}
}

func TestGramsWordPartialCursors(t *testing.T) {
	// Keep the observable prefix on every possible truncation. Header,
	// upper limb and lower limb are separate operations on the error path.
	for n := uint(0); n <= 15; n++ {
		data := [15]byte{0x9b, 0x1d, 0xc0, 0x40, 0x3f, 0x51, 0xef, 0x85, 0xf2, 0xa0, 0x21, 0x01, 0x17, 0xde, 0xff}
		for off := uint(0); off < 8; off++ {
			width := 4 + 8*n
			c := cell.BeginCell().MustStoreUInt(0, off).MustStoreUInt(uint64(n), 4).MustStoreSlice(data[:], 8*n).MustStoreUInt(255, 8).EndCell()
			base := c.MustBeginParse()
			base.SkipFirst(off, 0)
			for length := uint(0); length <= width+8; length++ {
				x := *base
				x.OnlyFirst(length, 0)
				y := x
				var want gramsU128
				var err error
				if _, e := y.LoadUInt(4); e != nil {
					err = fmt.Errorf("failed to load grams length: %w", e)
				} else {
					if n > 8 {
						want.hi, err = y.LoadUInt((n - 8) * 8)
					}
					if err == nil {
						want.lo, err = y.LoadUInt(min(n, 8) * 8)
					}
					if err != nil {
						want = gramsU128{}
						err = fmt.Errorf("failed to load grams value: %w", err)
					}
				}
				got, e := loadGramsU128(&x)
				if x != y || got != want || fmt.Sprint(e) != fmt.Sprint(err) {
					t.Fatalf("offset=%d n=%d length=%d got %v/%v want %v/%v", off, n, length, got, e, want, err)
				}
			}
		}
		value := new(big.Int).SetBytes(data[:n])
		amount := gramsU128{lo: value.Uint64(), hi: new(big.Int).Rsh(value, 64).Uint64()}
		for left := uint(0); left <= 4+8*n+8; left++ {
			got, want := cell.BeginCell(), cell.BeginCell()
			if got.StoreSameBit(true, 1023-left) != nil || want.StoreSameBit(true, 1023-left) != nil {
				t.Fatal("prefix")
			}
			a := amount.storeTo(got)
			b := want.StoreUInt(uint64(n), 4)
			if b == nil && n > 8 {
				b = want.StoreUInt(amount.hi, (n-8)*8)
			}
			if b == nil {
				b = want.StoreUInt(amount.lo, min(n, 8)*8)
			}
			if fmt.Sprint(a) != fmt.Sprint(b) || got.EndCell().HashKey() != want.EndCell().HashKey() {
				t.Fatalf("store n=%d left=%d got %v want %v", n, left, a, b)
			}
		}
	}
}

func TestAugCurrencyLongAmounts(t *testing.T) {
	for _, fees := range []bool{false, true} {
		for i := range 16 {
			for j := range 16 {
				// Both sums can carry from the low to the high limb. A 121-bit
				// result is checked separately below.
				x := new(big.Int).Rsh(new(big.Int).Lsh(big.NewInt(1), uint(8*i)), 1)
				if i > 0 {
					x.Sub(x, big.NewInt(1))
				}
				y := new(big.Int).Rsh(new(big.Int).Lsh(big.NewInt(1), uint(8*j)), 1)
				sum := new(big.Int).Add(x, y)
				makeInput := func(a, b *big.Int, off uint) *cell.Slice {
					cur := cell.BeginCell().MustStoreUInt(0, off)
					if fees {
						cur.MustStoreBigCoins(a)
					}
					v := cur.MustStoreBigCoins(b).MustStoreBoolBit(false).EndCell().MustBeginParse()
					v.SkipFirst(off, 0)
					return v
				}
				left, right := makeInput(x, y, uint(i&7)), makeInput(y, x, uint(j&7))
				got, want := cell.BeginCell(), cell.BeginCell()
				var aug cell.Augmentation = AugOutMsgDescr{}
				if fees {
					aug = AugInMsgDescr{}
					want.MustStoreBigCoins(sum)
				}
				want.MustStoreBigCoins(sum).MustStoreBoolBit(false)
				if err := aug.CombineExtra(left, right, got); err != nil || left.BitsLeft() != 0 || right.BitsLeft() != 0 || got.EndCell().HashKey() != want.EndCell().HashKey() {
					t.Fatalf("fees=%v sizes=%d/%d err=%v", fees, i, j, err)
				}
			}
		}
		max := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 120), big.NewInt(1))
		var aug cell.Augmentation = AugOutMsgDescr{}
		b := cell.BeginCell()
		if fees {
			aug = AugInMsgDescr{}
			b.MustStoreBigCoins(max)
		}
		v := b.MustStoreBigCoins(max).MustStoreBoolBit(false).EndCell()
		if err := aug.CombineExtra(v.MustBeginParse(), v.MustBeginParse(), cell.BeginCell()); err == nil {
			t.Fatal("accepted a 121-bit sum")
		}
	}
}
