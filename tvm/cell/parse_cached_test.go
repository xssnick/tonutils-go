package cell

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"
)

func cachedReadFixture(n, size int, hashes, crc bool) []byte {
	leaf := BeginCell().EndCell()
	tip := leaf
	var next *Cell
	for i := range n {
		b := BeginCell().MustStoreUInt(uint64(i), 16).MustStoreSlice(bytes.Repeat([]byte{byte(i)}, size), uint(size*8-i%8)).MustStoreRef(tip)
		if i%2 == 0 {
			b.MustStoreRef(leaf)
		}
		if i%7 == 0 {
			b.MustStoreRef(leaf)
		}
		if i%14 == 0 {
			b.MustStoreRef(tip)
		}
		tip = b.EndCell()
		if i == n/2 {
			next = tip
		}
	}
	opts := BOCSerializeOptions{WithIndex: true, WithCacheBits: true, WithCRC32C: crc, WithTopHash: hashes, WithIntHashes: hashes}
	return ToBOCWithOptions([]*Cell{tip, next}, opts)
}

func TestCachedRead(t *testing.T) {
	for _, hashes := range []bool{false, true} {
		for _, width := range []int{2, 3} {
			data := cachedReadFixture(340, map[int]int{2: 4, 3: 112}[width], hashes, true)
			h, err := readBOCViewHeader(bytes.NewReader(data), int64(len(data)))
			if err != nil || int(h.offsetSize) != width || h.refSize != 2 || !h.flags.hasCacheBits {
				t.Fatalf("fixture %+v %v", h, err)
			}
			idx := bocCellIndex{data: data[h.indexOffset:h.payloadStart], offsetBytes: width, hasCacheBits: true}
			for _, borrow := range []bool{false, true} {
				tmp := make([]Cell, h.cells)
				stored, ok := readDirectBOCCells(tmp, data[h.payloadStart:h.payloadStart+h.payloadSize], h.roots, idx, borrow)
				if !ok || (len(stored) > 0) != hashes {
					t.Fatal("fast path not exercised", len(stored))
				}
				for _, trusted := range []bool{false, true} {
					source := bytes.Clone(data)
					opt := BOCParseOptions{NoCopyPayload: borrow, TrustedHashes: trusted}
					roots, got, e := FromBOCMultiRootReader(NewBOCNoCopyReader(source), opt)
					if e != nil || len(roots) != 2 {
						t.Fatal("fast parse", e)
					}
					// Requesting the reference graph selects the original scanner.
					opt.refGraphSink = &bocRefGraphSink{}
					want, old, e := FromBOCMultiRootReader(NewBOCNoCopyReader(data), opt)
					if e != nil || len(want) != 2 || len(old) != len(got) {
						t.Fatal("reference", e)
					}
					if !borrow {
						clear(source)
					}
					for i := range got {
						a, b := &got[i], &old[i]
						if a.flags != b.flags || a.bitsSz != b.bitsSz || a.typ != b.typ || a.depth0 != b.depth0 || a.hash0 != b.hash0 ||
							(a.data == nil) != (b.data == nil) || cap(a.data) != cap(b.data) || !bytes.Equal(a.data, b.data) {
							t.Fatalf("cell %d: copy=%v trusted=%v hashed=%v", i, !borrow, trusted, hashes)
						}
						if borrow && len(a.data) > 0 {
							start := int(h.payloadStart)
							if i > 0 {
								start += idx.cellEnd(i - 1)
							}
							if &a.data[0] != &source[start+2+int(source[start]>>4&1)*(hashSize+depthSize)] {
								t.Fatal("not borrowed", i)
							}
						}
						for j := 0; j < a.refsCount(); j++ {
							if a.refs[j] != &got[opt.refGraphSink.graph[i][j]] {
								t.Fatal("reference", i, j)
							}
						}
					}
					for i := range roots {
						if roots[i] != &got[h.roots[i]] || roots[i].HashKey() != want[i].HashKey() {
							t.Fatal("root", i)
						}
					}
				}
			}
		}
	}
}

// Invalid input must keep the original diagnostics and the reader position,
// including at a cache error or a late, incorrect serialized hash.
func TestCachedReadDiagnostics(t *testing.T) {
	original := cachedReadFixture(280, 5, true, false)
	h, err := readBOCViewHeader(bytes.NewReader(original), int64(len(original)))
	if err != nil {
		t.Fatal(err)
	}
	index := bocCellIndex{data: original[h.indexOffset:h.payloadStart], offsetBytes: int(h.offsetSize), hasCacheBits: true}
	start := int(h.payloadStart)
	end := start + index.cellEnd(0)
	for _, name := range []string{"offset", "cache", "refs", "truncated", "body", "metadata", "reference", "trailer"} {
		t.Run(name, func(t *testing.T) {
			data := bytes.Clone(original)
			switch name {
			case "offset":
				clear(data[h.indexOffset : h.indexOffset+uint64(h.offsetSize)])
			case "cache":
				data[h.payloadStart-1] ^= 1
			case "refs":
				data[start] |= 7
			case "truncated":
				data = data[:len(data)-1]
			case "body":
				data[start+1] ^= 8
			case "metadata":
				if data[start]&16 == 0 {
					t.Fatal("fixture missing root hash")
				}
				data[start+2] ^= 64
			case "reference":
				if data[start]&7 == 0 {
					t.Fatal("fixture missing root ref")
				}
				binary.BigEndian.PutUint16(data[end-2:], 0)
			case "trailer":
				data = append(data, 128)
			}
			for _, b := range []bool{false, true} {
				for _, trusted := range []bool{false, true} {
					run := func(sink *bocRefGraphSink) (string, int) {
						r := NewBOCNoCopyReader(data)
						_, _, e := FromBOCMultiRootReader(r, BOCParseOptions{NoCopyPayload: b, TrustedHashes: trusted, refGraphSink: sink})
						return fmt.Sprint(e), r.Len()
					}
					want, pos := run(&bocRefGraphSink{})
					got, left := run(nil)
					if want != got || left != pos || (want == "<nil>" && (name != "metadata" || !trusted)) {
						t.Fatalf("borrow=%v trusted=%v: %s (%d) vs %s (%d)", b, trusted, got, left, want, pos)
					}
				}
			}
		})
	}
}
