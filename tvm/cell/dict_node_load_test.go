package cell

import (
	"encoding/binary"
	"fmt"
	"testing"
)

// Reuse a dirty destination. A plain load must not inherit trace, ref or
// copy-on-write flags from either of the preceding views.
func TestFixedDictNodeLoadInto(t *testing.T) {
	var p [128]byte
	c := Cell{data: p[:]}
	tr := NewTrace(TraceHooks{})
	dirty := Slice{trace: tr, cell: dictSameOnesCell, bitStart: 2, bitEnd: 9, refStart: 1, refEnd: 2, forceCopyOnToCell: true}
	check := func(width uint) {
		dst := fixedDictNode{cell: dictSameZerosCell, loader: dirty, label: dirty, labelLen: 30000}
		err := dst.load(&c, width, nil)
		want, refErr := parseFixedDictNodeWithTrace(&c, width, nil)
		if dst != want || (err != nil || refErr != nil) && fmt.Sprint(err) != fmt.Sprint(refErr) {
			t.Fatalf("prefix %x width %d size %d: got %+v %v want %+v %v", p[:2], width, c.bitsSz, dst, err, want, refErr)
		}
	}
	for h := 0; h < 65536; h++ {
		binary.BigEndian.PutUint16(p[:], uint16(h))
		c.setRefsCount(h % 5)
		c.bitsSz = 1023
		c.data = p[:]
		check(256)
		c.bitsSz = uint16(h % 37)
		c.data = p[:(c.bitsSz+7)/8]
		check(uint(h % 1024))
	}
}
