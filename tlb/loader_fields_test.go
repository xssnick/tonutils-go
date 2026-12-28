package tlb

import (
	"bytes"
	"errors"
	"math/big"
	"sync"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

type testPaymentFields struct {
	_     Magic      `tlb:"#42"`
	Flags uint8      `tlb:"## 3"`
	Value Coins      `tlb:"."`
	Extra *cell.Cell `tlb:"maybe ^"`
	Tail  *cell.Cell `tlb:"either . ^"`
}

func TestCodecFieldsPaymentLayout(t *testing.T) {
	leaf := cell.BeginCell().MustStoreUInt(0x5a, 8).EndCell()
	maxAmount := MustFromNano(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 120), big.NewInt(1)), 9)
	for _, amount := range []Coins{{}, MustFromTON("1.234"), maxAmount} {
		for _, n := range []uint{0, 7, 8, 121, 886, 887, 888, 1006, 1007, 1023} {
			for _, refs := range []int{0, 1, 3, 4} {
				tail := cell.BeginCell().MustStoreSlice(bytes.Repeat([]byte{0x31}, 128), n)
				for i := 0; i < refs; i++ {
					tail.MustStoreRef(leaf)
				}
				in := testPaymentFields{Flags: 3, Value: amount, Extra: leaf, Tail: tail.EndCell()}
				got, err := ToCell(in)
				if err != nil {
					t.Fatal(err)
				}
				w := cell.BeginCell().MustStoreUInt(0x42, 8).MustStoreUInt(3, 3).MustStoreBigCoins(amount.NanoRef()).MustStoreMaybeRef(leaf)
				if w.RefsLeft() >= uint(refs) && w.BitsLeft() > n {
					w.MustStoreBoolBit(false).MustStoreBuilder(tail)
				} else {
					w.MustStoreBoolBit(true).MustStoreRef(in.Tail)
				}
				if !bytes.Equal(w.EndCell().ToBOC(), got.ToBOC()) {
					t.Fatal("encoding", n, refs)
				}
				var out testPaymentFields
				if err = Parse(&out, got); err != nil || out.Value.NanoRef().Cmp(amount.NanoRef()) != 0 || out.Tail.HashKey() != in.Tail.HashKey() {
					t.Fatal("reading", n, refs, err)
				}
			}
		}
	}
	negative := testPaymentFields{Value: MustFromTON("-1")}
	if _, err := ToCell(negative); !errors.Is(err, cell.ErrNegative) {
		t.Fatal(err)
	}
	raw := cell.BeginCell().MustStoreUInt(0x42, 8).MustStoreUInt(3, 3).MustStoreUInt(15, 4).MustStoreUInt(2, 2).EndCell()
	s := raw.MustBeginParse()
	var p = testPaymentFields{Value: MustFromTON("1")}
	if err := LoadFromCell(&p, s); err == nil || s.BitsLeft() != 2 || p.Value.String() != "1" {
		t.Fatal("truncated amount", err, s.BitsLeft())
	}
}

func TestEitherBlankCell(t *testing.T) {
	var empty struct {
		_ *cell.Cell `tlb:"either . ^"`
	}
	c, err := ToCell(empty)
	if err != nil || c.BitsSize() != 1 || c.RefsNum() != 0 || c.MustBeginParse().MustLoadBoolBit() {
		t.Fatalf("expected an empty inline cell, got %v, %v", c, err)
	}
}

func TestEitherCellDepthAndReservedBits(t *testing.T) {
	// A cell at maximum depth can still be copied inline. Referencing it
	// from another cell would exceed the depth limit.
	deep := cell.BeginCell().EndCell()
	for range maxInlineCellDepth {
		deep = cell.BeginCell().MustStoreRef(deep).EndCell()
	}
	c, err := ToCell(struct {
		Body *cell.Cell `tlb:"either . ^"`
	}{deep})
	if err != nil || c.Depth() != maxInlineCellDepth || c.MustBeginParse().MustLoadBoolBit() {
		t.Fatalf("expected maximum-depth body inline, error %v", err)
	}

	// The body would fit by itself, but the final bit has to remain free.
	body := cell.BeginCell().MustStoreSlice(make([]byte, 128), 1022).EndCell()
	c, err = ToCell(struct {
		Body *cell.Cell `tlb:"either leave 1,0 . ^"`
		Flag bool       `tlb:"bool"`
	}{body, true})
	if err != nil || c.BitsSize() != 2 || c.MustBeginParse().MustLoadUInt(2) != 3 || c.MustPeekRef(0) != body {
		t.Fatalf("expected referenced body with room for the flag, error %v", err)
	}
}

func TestCodecFieldsConcurrent(t *testing.T) {
	type conditional struct {
		Has    bool       `tlb:"bool"`
		Amount Coins      `tlb:"?Has ."`
		Tail   *cell.Cell `tlb:"either . ^"`
	}
	var group sync.WaitGroup
	for id := 0; id < 8; id++ {
		group.Go(func() {
			for j := 0; j < 100; j++ {
				in := conditional{Has: (j+id)&1 == 1, Amount: MustFromTON("45.6")}
				c, err := ToCell(in)
				if err != nil {
					t.Error(err)
					return
				}
				var out conditional
				if err := Parse(&out, c); err != nil || out.Has != in.Has || (out.Has && out.Amount.Compare(in.Amount) != 0) || out.Tail == nil || out.Tail.BitsSize() != 0 {
					t.Error(j, err)
					return
				}
			}
		})
	}
	group.Wait()
}
