package tlb

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestAugAccountFeeTraceSeesOriginalCursor(t *testing.T) {
	tx := cell.BeginCell().MustStoreUInt(1, 1).EndCell()
	update := cell.BeginCell().EndCell()
	b := cell.BeginCell().MustStoreUInt(5, 4).MustStoreSlice(make([]byte, 32), 256)
	// An inline hml_long label for LT 1, empty fees, transaction and update.
	b.MustStoreUInt(2, 2).MustStoreUInt(64, 7).MustStoreUInt(1, 64)
	b.MustStoreUInt(0, 5).MustStoreRef(tx).MustStoreRef(update)
	value := b.EndCell().MustBeginParse()
	bits, refs := value.BitsLeft(), value.RefsNum()
	reads := 0
	value.SetTrace(cell.NewTrace(cell.TraceHooks{
		OnChild: func(int) *cell.Trace {
			reads++
			if value.BitsLeft() != bits || value.RefsNum() != refs {
				t.Errorf("input during child read: got %d bits, %d refs, want %d bits, %d refs",
					value.BitsLeft(), value.RefsNum(), bits, refs)
			}
			return nil
		},
	}))

	before := *value
	var dst cell.Builder
	if err := (AugShardAccountBlocks{}).LeafExtra(value, &dst); err != nil {
		t.Fatal(err)
	}
	if reads == 0 || *value != before || dst.BitsUsed() != 5 || dst.ToSlice().MustLoadUInt(5) != 0 {
		t.Fatalf("child reads=%d, input changed=%t, output bits=%d", reads, *value != before, dst.BitsUsed())
	}
}
