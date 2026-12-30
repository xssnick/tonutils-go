package cell

import (
	"bytes"
	"math/rand"
	"testing"
)

// Use ordinary nodes of all arities and a mixture of plain, pruned,
// and computed higher-level children. The wide base forces several
// workers to consume comparable waves. Every node has a known level
// layout before serialization, including the wire top-up bit.
func TestLazyPacketLevels(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(19, 5).EndCell()
	hidden := BeginCell().MustStoreRef(leaf).EndCell()
	cuts := []*Cell{leaf}
	for level := 1; level <= 3; level++ {
		branch, err := CreatePrunedBranch(hidden, level, 3)
		if err != nil {
			t.Fatal(err)
		}
		cuts = append(cuts, branch)
		hidden = BeginCell().MustStoreRef(leaf).MustStoreRef(branch).EndCell()
	}
	for _, higher := range []bool{false, true} {
		r := rand.New(rand.NewSource(76428))
		cells := make([]*Cell, 1024)
		for i := range cells {
			var data [128]byte
			r.Read(data[:])
			b := BeginCell().MustStoreUInt(uint64(i), 10).MustStoreSlice(data[:], uint(i*37%1014))
			for k := 0; k < i%5; k++ {
				slot := (i + k) % 2
				if higher && i%7 == 0 {
					slot = (i + k) % 4
				}
				b.MustStoreRef(cuts[slot])
			}
			cells[i] = b.EndCell()
		}
		for len(cells) > 1 {
			next := make([]*Cell, len(cells)/4)
			for i := range next {
				b := BeginCell().MustStoreUInt(uint64(i), 10)
				for _, child := range cells[4*i : 4*i+4] {
					b.MustStoreRef(child)
				}
				next[i] = b.EndCell()
			}
			cells = next
		}
		root := cells[0]
		for _, stored := range []bool{false, true} {
			options := BOCSerializeOptions{WithIndex: stored, WithCacheBits: stored, WithIntHashes: stored, WithTopHash: stored}
			raw, err := root.ToBOCWithOptionsErr(options)
			if err != nil {
				t.Fatal(err)
			}
			h, err := readBOCViewHeader(bytes.NewReader(raw), int64(len(raw)))
			if err != nil || h.refSize != 2 {
				t.Fatal("header", err)
			}
			_, expected, err := FromBOCMultiRootReader(NewBOCNoCopyReader(raw), BOCParseOptions{AllowNonZeroLevelRoot: true, refGraphSink: &bocRefGraphSink{}})
			if err != nil || len(expected) != int(h.cells) {
				t.Fatal("eager", err)
			}
			for k := 0; k <= 3; k++ {
				if expected[h.roots[0]].HashKeyAt(k) != root.HashKeyAt(k) || expected[h.roots[0]].Depth(k) != root.Depth(k) {
					t.Fatal("root", k)
				}
			}
			var idx bocCellIndex
			if stored {
				idx = bocCellIndex{data: raw[h.indexOffset:h.payloadStart], hasCacheBits: true, offsetBytes: int(h.offsetSize)}
			}
			for _, trusted := range []bool{false, true} {
				view, err := OpenBOCView(bytes.NewReader(raw), int64(len(raw)), BOCViewOptions{BuildIndex: true, TrustedHashes: trusted})
				if err != nil {
					t.Fatal(err)
				}
				reader := view.NewReader()
				for i := range expected {
					v, err := reader.ReadCell(uint32(i))
					if err != nil {
						t.Fatal(err)
					}
					meta, err := view.CellMeta(uint32(i))
					if err != nil || meta != v.Meta || !bytes.Equal(v.Body, expected[i].data) {
						t.Fatalf("view cell %d: %v", i, err)
					}
					for k := 0; k <= 3; k++ {
						if meta.HashAtLevel(k) != expected[i].HashKeyAt(k) || meta.DepthAtLevel(k) != expected[i].Depth(k) {
							t.Fatalf("view higher=%v stored=%v trusted=%v cell=%d level=%d", higher, stored, trusted, i, k)
						}
					}
				}
				l := lazyBOCLoader{cells: make([]bocPayloadCellInfo, h.cells), refSzBytes: 2, payload: raw[h.payloadStart : h.payloadStart+h.payloadSize], trustedHashes: trusted}
				if err := l.init(h.roots, idx); err != nil {
					t.Fatal(err)
				}
				m := l.computedMeta.Load()
				check := func(stage int) {
					t.Helper()
					for i := range expected {
						for k := 0; k <= 3; k++ {
							want := expected[i].HashKeyAt(k)
							if !bytes.Equal(l.cellMetaHash(m, i, k), want[:]) || l.cellMetaDepth(m, i, k) != expected[i].Depth(k) {
								t.Fatalf("higher=%v stored=%v trusted=%v stage=%d cell=%d level=%d", higher, stored, trusted, stage, i, k)
							}
						}
					}
				}
				check(0)
				if m != nil {
					for i := range m.hashes {
						m.hashes[i] = 0x57
					}
					for i := range m.depths {
						m.depths[i] = 0x233
					}
					if err := l.computeAllCellMetaParallel(m, 4); err != nil {
						t.Fatal(err)
					}
					check(1)
				}
			}
		}
	}
}
