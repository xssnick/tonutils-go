package cell

import (
	"bytes"
	"fmt"
	"testing"
)

// Use the reference-graph reader to force the original per-field decoder.
// A view may borrow its private window while opening, never after returning
// a scratch buffer. Check both one-window and multi-window inputs.
func TestBOCViewOpeningWindows(t *testing.T) {
	for _, target := range []int{32 << 10, bocViewReadWindowSize + 64<<10} {
		root, _, _ := buildLargeBOCBenchmarkRoot(t, target)
		for _, idx := range []bool{false, true} {
			raw := root.ToBOCWithOptions(BOCSerializeOptions{WithIndex: idx, WithCacheBits: idx, WithCRC32C: true, WithIntHashes: true})
			if target > bocViewReadWindowSize && len(raw) <= bocViewReadWindowSize {
				t.Fatalf("fixture is only %d bytes", len(raw))
			}
			v, err := OpenBOCView(bytes.NewReader(raw), int64(len(raw)), BOCViewOptions{BuildIndex: true, ValidateCRC: true})
			if err != nil {
				t.Fatal(err)
			}
			roots, all, err := FromBOCMultiRootReader(NewBOCNoCopyReader(raw), BOCParseOptions{refGraphSink: &bocRefGraphSink{}})
			if err != nil {
				t.Fatal(err)
			}
			assertBOCViewMatchesParsed(t, v, roots, all)
			entry, err := v.Cell(0)
			if err != nil {
				t.Fatal(err)
			}
			clear(entry.Body)
			assertBOCViewMatchesParsed(t, v, roots, all)
		}
	}
}

func TestDirectBOCRecordShapes(t *testing.T) {
	raw := cachedReadFixture(352, 7, true, true)
	roots, err := FromBOCMultiRoot(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, index := range []bool{false, true} {
		for _, hashes := range []bool{false, true} {
			data := ToBOCWithOptions(roots, BOCSerializeOptions{WithIndex: index, WithTopHash: hashes, WithIntHashes: hashes})
			h, err := readBOCViewHeader(bytes.NewReader(data), int64(len(data)))
			if err != nil || h.refSize != 2 || h.cells < 128 {
				t.Fatal("fixture", err)
			}
			for _, borrow := range []bool{false, true} {
				for _, trusted := range []bool{false, true} {
					for j := -1; j < 18; j++ {
						source := bytes.Clone(data)
						if j >= 0 {
							start := int(h.payloadStart)
							source[start+(j*919)%int(h.payloadSize)] ^= byte(1 << (j % 8))
						}
						run := func(sink *bocRefGraphSink) ([]Cell, string, int) {
							r := NewBOCNoCopyReader(source)
							_, cc, e := FromBOCMultiRootReader(r, BOCParseOptions{NoCopyPayload: borrow, TrustedHashes: trusted, refGraphSink: sink})
							return cc, fmt.Sprint(e), r.Len()
						}
						ref, why, pos := run(&bocRefGraphSink{})
						got, reason, left := run(nil)
						if why != reason || pos != left || len(ref) != len(got) || j < 0 && len(got) == 0 {
							t.Fatalf("offset %d borrow %v index %v trusted %v: %q, %d vs %q, %d", j, borrow, index, trusted, reason, left, why, pos)
						}
						if !borrow {
							clear(source)
						}
						for i := range ref {
							a, b := &ref[i], &got[i]
							if a.hash0 != b.hash0 || a.depth0 != b.depth0 || a.typ != b.typ || a.flags != b.flags || a.bitsSz != b.bitsSz || !bytes.Equal(a.data, b.data) || cap(a.data) != cap(b.data) || (a.data == nil) != (b.data == nil) {
								t.Fatalf("cell %d offset %d borrow %v index %v trusted %v", i, j, borrow, index, trusted)
							}
						}
					}
				}
			}
		}
	}
}
