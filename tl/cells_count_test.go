package tl

import (
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

type TwoCells struct {
	Cells []*cell.Cell `tl:"cell 2"`
}

func init() {
	Register(TwoCells{}, "test.twoCells cells:bytes = test.TwoCells")
}

// The number of roots is what a peer sends, so another one than the schema names
// is an error of the data and nothing more.
func TestParseRefusesAnotherNumberOfCells(t *testing.T) {
	var roots []*cell.Cell
	for count := 1; count <= 3; count++ {
		roots = append(roots, cell.BeginCell().MustStoreUInt(uint64(count), 8).EndCell())
		data, err := AppendBytes(nil, cell.ToBOCWithOptions(roots, cell.BOCSerializeOptions{WithCRC32C: true}))
		if err != nil {
			t.Fatal(err)
		}

		var parsed TwoCells
		if _, err = Parse(&parsed, data, false); (err == nil) != (count == 2) {
			t.Fatalf("%d cells for a field of two: %v", count, err)
		}
		if err == nil && len(parsed.Cells) != 2 {
			t.Fatalf("two cells were read as %d", len(parsed.Cells))
		}
	}
}
