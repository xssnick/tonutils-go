package cell

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func TestBOCViewResidentRecords(t *testing.T) {
	roots, err := FromBOCMultiRoot(cachedReadFixture(340, 112, false, false))
	if err != nil {
		t.Fatal(err)
	}
	for _, opts := range []BOCSerializeOptions{
		{},
		{WithIndex: true},
		{WithIndex: true, WithCacheBits: true},
		{WithIndex: true, WithTopHash: true, WithCRC32C: true},
		{WithIndex: true, WithCacheBits: true, WithCRC32C: true, WithTopHash: true, WithIntHashes: true},
	} {
		t.Run(testBOCViewModeName(opts), func(t *testing.T) {
			raw := ToBOCWithOptions(roots, opts)
			expected, cells, err := FromBOCMultiRootReader(NewBOCNoCopyReader(raw), BOCParseOptions{refGraphSink: &bocRefGraphSink{}})
			if err != nil {
				t.Fatal(err)
			}
			for _, trusted := range []bool{false, true} {
				v, err := OpenBOCView(bytes.NewReader(raw), int64(len(raw)), BOCViewOptions{BuildIndex: true, ValidateCRC: true, TrustedHashes: trusted})
				if err != nil {
					t.Fatal(err)
				}
				assertBOCViewMatchesParsed(t, v, expected, cells)
				reader := v.NewReader()
				scratch := make([]byte, 0, maxSerializedBOCCellBytes)
				// Walk in reverse so a shorter record can follow a longer one.
				for j := v.Cells(); j > 0; j-- {
					i := j - 1
					a, buf, err := v.ReadCell(i, scratch)
					if err != nil {
						t.Fatal(err)
					}
					b, err := reader.ReadCell(i)
					if err != nil {
						t.Fatal(err)
					}
					m, err := v.CellMeta(i)
					if err != nil {
						t.Fatal(err)
					}
					stored := raw[v.payloadOffset+v.cellStart(i)]&16 != 0
					if m.Stored != (stored && trusted) || a.Meta != m || b.Meta != m || a.Index != i || b.Index != i || a.Refs != b.Refs || a.Bits != b.Bits || a.D1 != b.D1 || a.D2 != b.D2 {
						t.Fatalf("cell %d: inconsistent record, trusted=%t", i, trusted)
					}
					if !bytes.Equal(a.Body, b.Body) || cap(a.Body) != len(a.Body) || cap(b.Body) != len(b.Body) {
						t.Fatalf("cell %d: inconsistent body", i)
					}
					for k := int(m.Count); k < len(m.Hashes); k++ {
						if m.Hashes[k] != (Hash{}) || m.Depths[k] != 0 {
							t.Fatalf("cell %d: stale level %d", i, k)
						}
					}
					for k := int(a.Refs.Count); k < len(a.Refs.Items); k++ {
						if a.Refs.Items[k] != 0 {
							t.Fatalf("cell %d: stale ref %d", i, k)
						}
					}
					clear(buf)
					if !bytes.Equal(b.Body, cells[i].data) {
						t.Fatalf("cell %d: shared body", i)
					}
					scratch = buf
				}
				if m, e := v.CellMeta(v.Cells()); e == nil || m != (BOCCellMeta{}) {
					t.Fatal("invalid index")
				}
				if c, e := reader.ReadCell(v.Cells()); e == nil || c.Body != nil || c.Meta != (BOCCellMeta{}) {
					t.Fatal("invalid reader index")
				}
			}
		})
	}
}

func TestBOCViewResidentRefOrder(t *testing.T) {
	roots, err := FromBOCMultiRoot(cachedReadFixture(340, 7, false, false))
	if err != nil {
		t.Fatal(err)
	}
	for _, indexed := range []bool{false, true} {
		raw := ToBOCWithOptions(roots, BOCSerializeOptions{WithIndex: indexed})
		open := func(p []byte) (*BOCView, error) {
			return OpenBOCView(bytes.NewReader(p), int64(len(p)), BOCViewOptions{BuildIndex: true})
		}
		v, err := open(raw)
		if err != nil || v.refSize != 2 {
			t.Fatal("fixture", err)
		}
		const i = 9
		c, err := v.Cell(i)
		if err != nil || c.Refs.Count == 0 {
			t.Fatal("non-leaf expected", err)
		}
		for _, tc := range []struct {
			id  uint16
			msg string
		}{
			{i, "recursive reference of cells"},
			{i - 1, "reference to index which is behind parent cell"},
			{uint16(v.Cells()), "invalid index, out of scope"},
		} {
			p := bytes.Clone(raw)
			binary.BigEndian.PutUint16(p[v.payloadOffset+v.cellEnd(i)-2:], tc.id)
			if _, e := open(p); e == nil || !strings.HasSuffix(e.Error(), tc.msg) {
				t.Fatalf("indexed=%v ref=%d: %v", indexed, tc.id, e)
			}
		}
	}
}
