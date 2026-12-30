package cell

import "testing"

func TestCompactEmptyPayload(t *testing.T) {
	// Two cells, both with zero data bits. The root references the leaf.
	raw := []byte{0xb5, 0xee, 0x9c, 0x72, 1, 1, 2, 1, 0, 5, 0, 1, 0, 1, 0, 0}
	for _, borrow := range []bool{false, true} {
		opts := BOCParseOptions{NoCopyPayload: borrow}
		fast, err := FromBOCWithOptions(raw, opts)
		if err != nil {
			t.Fatal(err)
		}
		want, err := FromBOCMultiRootWithOptions(raw, opts)
		if err != nil || len(want) != 1 {
			t.Fatalf("reference: roots=%d err=%v", len(want), err)
		}
		for i, ref := range []*Cell{want[0], want[0].refs[0]} {
			if fast == nil || ref == nil || (fast.data == nil) != (ref.data == nil) || fast.HashKey() != ref.HashKey() || cap(fast.data) != cap(ref.data) {
				t.Fatalf("empty cell %d differs, borrow=%v", i, borrow)
			}
			fast = fast.refs[0]
		}
	}
}
