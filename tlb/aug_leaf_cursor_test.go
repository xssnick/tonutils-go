package tlb

import (
	"github.com/xssnick/tonutils-go/tvm/cell"
	"testing"
)

func TestAugAccountBlockLeafPreservesInput(t *testing.T) {
	for _, ok := range []bool{false, true} {
		b := cell.BeginCell().MustStoreUInt(5, 4).MustStoreSlice(make([]byte, 32), 256)
		// hml_same zero key of length 64 and an empty collection.
		b.MustStoreUInt(6, 3).MustStoreUInt(64, 7).MustStoreUInt(0, 5)
		if ok {
			b.MustStoreRef(cell.BeginCell().EndCell())
		}
		value := b.EndCell().MustBeginParse()
		saved := *value
		var dst cell.Builder
		err := (AugShardAccountBlocks{}).LeafExtra(value, &dst)
		if *value != saved || (err == nil) != ok || ok && dst.BitsUsed() != 5 {
			t.Fatalf("valid=%t input changed or error %v", ok, err)
		}
	}
}
