package tl

import (
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

type TwoCells struct {
	Cells []*cell.Cell `tl:"cell 2"`
}

type OptionalTwoCells struct {
	Cells []*cell.Cell `tl:"cell optional 2"`
}

func init() {
	Register(TwoCells{}, "test.twoCells cells:bytes = test.TwoCells")
	Register(OptionalTwoCells{}, "")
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

		for _, parse := range []func(Serializable, []byte, bool) ([]byte, error){Parse, ParseNoCopy} {
			var required TwoCells
			var optional OptionalTwoCells
			for _, dst := range []Serializable{&required, &optional} {
				rest, err := parse(dst, data, false)
				if count == 2 {
					if err != nil || len(rest) != 0 {
						t.Fatalf("%T: two cells, rest %x, err %v", dst, rest, err)
					}
				} else if err == nil || !strings.HasSuffix(err.Error(), "want 2") {
					t.Fatalf("%T: %d cells for a field of two: %v", dst, count, err)
				}
			}
			if count == 2 && (len(required.Cells) != 2 || len(optional.Cells) != 2) {
				t.Fatal("unexpected root count")
			}
		}
	}

	var opt OptionalTwoCells
	if rest, err := Parse(&opt, []byte{0, 0, 0, 0}, false); err != nil || len(rest) != 0 || opt.Cells != nil {
		t.Fatalf("omitted optional cells: %v", err)
	}
}
