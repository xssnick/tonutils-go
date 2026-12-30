package tlb

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestAugAccountFeeVirtualRefs(t *testing.T) {
	plain := cell.BeginCell().MustStoreUInt(1, 1).EndCell()
	source := cell.BeginCell().MustStoreRef(plain).EndCell()
	pruned, err := cell.CreatePrunedBranch(source, 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Project an ordinary child. A direct pruned ref would also be special.
	high := cell.BeginCell().MustStoreRef(pruned).EndCell()

	for _, tc := range []struct {
		name      string
		label     uint
		consumed  int
		projected int
	}{
		{"leaf-update", 64, 1, 1},
		{"leaf-transaction", 64, 1, 0},
		{"fork-update", 13, 2, 2},
		{"fork-left", 13, 2, 0},
		{"fork-right", 13, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Start at a nonzero bit and ref offset. The state update follows
			// the transaction dictionary and must not affect its root fees.
			b := cell.BeginCell().MustStoreUInt(7, 3).MustStoreRef(plain)
			b.MustStoreUInt(5, 4).MustStoreSlice(make([]byte, 32), 256)
			b.MustStoreUInt(2, 2).MustStoreUInt(uint64(tc.label), 7).MustStoreUInt(1, tc.label)
			b.MustStoreCoins(257).MustStoreBoolBit(false)
			for i := 0; i <= tc.consumed; i++ {
				ref := plain
				if i == tc.projected {
					ref = high
				}
				b.MustStoreRef(ref)
			}
			root := b.EndCell().Virtualize(0)
			input := root.MustBeginParse()
			if !root.IsVirtualized() || !input.SkipFirst(3, 1) {
				t.Fatal("expected a virtualized account block")
			}
			for i := 0; i <= tc.consumed; i++ {
				ref, err := input.PeekRefCellAt(i)
				if err != nil || ref.IsSpecial() || ref.IsLazy() || ref.IsVirtualized() != (i == tc.projected) {
					t.Fatalf("unexpected projection of ref %d: %v", i, err)
				}
			}
			// Also exclude the state update from the caller's view entirely.
			for _, refs := range []int{tc.consumed + 1, tc.consumed} {
				s := input.Copy()
				if !s.OnlyFirst(input.BitsLeft(), refs) {
					t.Fatal("bad bounds")
				}
				before := *s
				var dst cell.Builder
				if err := (AugShardAccountBlocks{}).LeafExtra(s, &dst); err != nil {
					t.Fatal(err)
				}
				out := dst.ToSlice()
				if *s != before || out.MustLoadCoins() != 257 || out.MustLoadBoolBit() || out.BitsLeft() != 0 || out.RefsNum() != 0 {
					t.Fatalf("refs=%d: changed input or incorrect fees", refs)
				}
			}
		})
	}
}
