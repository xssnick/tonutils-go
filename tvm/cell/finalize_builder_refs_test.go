package cell

import (
	"bytes"
	"testing"
)

func TestFinalizeActiveBuilderReferences(t *testing.T) {
	var payload [maxCellDataBytes]byte
	for i := range payload {
		payload[i] = byte(i*73 + 19)
	}
	var child [4]*Cell
	for i := range child {
		child[i] = BeginCell().MustStoreUInt(uint64(i), 3).EndCell()
	}
	for width := uint(0); width <= 1023; width++ {
		b := BeginCell().MustStoreSlice(payload[:], width)
		// Reusing a builder can leave old values in its unused slots.
		b.refs = child
		var arena [maxCellDataBytes]byte
		out := Cell{refs: child}
		for n := 0; n <= len(child); n++ {
			b.refsNum = uint8(n)
			c, err := finalizeCellFromBuilder(b, false)
			if err != nil {
				t.Fatalf("width=%d refs=%d: %v", width, n, err)
			}
			if err := finalizeCellInto(&out, arena[:], b, false); err != nil {
				t.Fatalf("arena width=%d refs=%d: %v", width, n, err)
			}
			if c.bitsSz != uint16(width) || out.bitsSz != c.bitsSz || c.refsCount() != n || out.refsCount() != n ||
				c.hash0 != out.hash0 || c.depth0 != out.depth0 || c.flags != out.flags || !bytes.Equal(c.data, out.data) ||
				cap(c.data) != len(c.data) || cap(out.data) != len(out.data) {
				t.Fatalf("shape or value differs at width=%d refs=%d", width, n)
			}
			var want [4]*Cell
			copy(want[:], child[:n])
			if c.refs != want || out.refs != want {
				t.Fatalf("inactive reference retained at width=%d refs=%d", width, n)
			}
			refCellHasher{}.require(t, "finalized builder", c)
		}
	}
}

func TestFinalizeBuilderRefErrorOrder(t *testing.T) {
	leaf := BeginCell().EndCell()
	deep := leaf
	for i := 0; i < maxDepth; i++ {
		deep = BeginCell().MustStoreRef(deep).EndCell()
	}
	for _, tc := range []struct {
		first, second *Cell
		want          error
	}{
		{nil, deep, ErrRefCannotBeNil},
		{deep, nil, ErrCellDepthLimit},
		{leaf, nil, ErrRefCannotBeNil},
		{leaf, deep, ErrCellDepthLimit},
	} {
		b := &Builder{refsNum: 2, refs: [4]*Cell{tc.first, tc.second}}
		if c, err := finalizeCellFromBuilder(b, false); c != nil || err != tc.want {
			t.Fatalf("builder: got %v, want %v", err, tc.want)
		}
		var dst Cell
		if err := finalizeCellInto(&dst, nil, b, false); err != tc.want {
			t.Fatalf("arena: got %v, want %v", err, tc.want)
		}
	}
}
