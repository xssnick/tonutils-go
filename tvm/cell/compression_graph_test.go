package cell

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"math/big"
	"testing"
)

func TestCompressionGraphOrdering(t *testing.T) {
	// Variable-length leaves, duplicate content at different addresses,
	// repeated edges, multiple roots and several index growth boundaries.
	var level []*Cell
	var data [128]byte
	for i := range 517 {
		for j := range data {
			data[j] = byte(i*19 + j*31)
		}
		n := uint((i * 97) % 1024)
		level = append(level, BeginCell().MustStoreSlice(data[:], n).EndCell())
	}
	extra := level[410]
	for len(level) > 1 {
		var next []*Cell
		for i := 0; i < len(level); i += 3 {
			node := BeginCell().MustStoreUInt(uint64(i), 16).MustStoreRef(level[i])
			for _, child := range level[i:min(i+3, len(level))] {
				node.MustStoreRef(child)
			}
			next = append(next, node.EndCell())
		}
		level = next
	}
	roots := []*Cell{extra, level[0], level[0], BeginCell().EndCell()}
	if _, err := compressImprovedStructureLZ4(roots, false, 7, 0); err == nil {
		t.Fatal("cell limit ignored")
	}

	// Golden hash of the uncompressed V2 graph, before the LZ4 layer.
	const want = "fc7f86e6e6f3315d9828489d0ac8dddffff854ed5cbb52525cc41f132406b817"
	var first []byte
	for _, hint := range []int{0, -1, 1, 65, 800, 1 << 18, 0} {
		got, err := CompressBOCWithCellHint(roots, CompressionImprovedStructureLZ4, nil, hint)
		if err != nil {
			t.Fatal(err)
		}
		graph, err := decompressWithSizeHeader(got[1:], 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if h := fmt.Sprintf("%x", sha256.Sum256(graph)); h != want {
			t.Fatalf("hint %d: graph hash %s", hint, h)
		}
		if first == nil {
			first = bytes.Clone(got)
		}
		if !bytes.Equal(first, got) {
			t.Fatalf("hint %d changed the payload", hint)
		}
		clear(got)
	}
	decoded, err := DecompressBOC(first, 1<<20, nil)
	if err != nil || len(decoded) != len(roots) {
		t.Fatalf("decode: %v", err)
	}
	for i := range roots {
		if decoded[i].HashKey() != roots[i].HashKey() {
			t.Fatalf("root %d", i)
		}
	}
}

func TestCompressionLeavesPriority(t *testing.T) {
	for _, n := range []int{1, 127, 128, 129, 4096, 65536} {
		ids := make([]uint32, n)
		payloads := make([]compressionPayload, 2*n)
		for i := range ids {
			id := uint32(2*i + 1)
			ids[i] = id
			p := &payloads[id]
			if i%7 == 0 {
				p.typ = LibraryCellType
			} else {
				p.typ = OrdinaryCellType
			}
			p.bits = uint16(i * 13 % 1024)
		}
		orderCompressionLeaves(ids, make([]uint32, n), payloads)
		seen := make([]bool, len(payloads))
		for i, id := range ids {
			if seen[id] || id%2 != 1 {
				t.Fatalf("%d: duplicate or invalid index %d", n, id)
			}
			seen[id] = true
			if i == 0 {
				continue
			}
			prev := ids[i-1]
			a, b := payloads[prev], payloads[id]
			if a.typ != b.typ {
				if a.typ == OrdinaryCellType {
					t.Fatalf("%d: special popped before ordinary", n)
				}
			} else if a.bits < b.bits || a.bits == b.bits && prev < id {
				t.Fatalf("%d: wrong priority %d before %d", n, id, prev)
			}
		}
	}
}

func TestCompressionPacketOwnership(t *testing.T) {
	large := BeginCell().MustStoreSlice(bytes.Repeat([]byte{0xff}, 128), 1023).EndCell()
	for i := range 160 {
		large = BeginCell().MustStoreUInt(uint64(i), 10).MustStoreRef(large).EndCell()
	}
	small := BeginCell().MustStoreUInt(0, 7).EndCell()
	for _, algo := range []CompressionAlgorithm{CompressionBaselineLZ4, CompressionImprovedStructureLZ4, CompressionImprovedStructureLZ4WithState} {
		t.Run(fmt.Sprint(algo), func(t *testing.T) {
			data, err := CompressBOC([]*Cell{large}, algo, nil)
			if err != nil {
				t.Fatal(err)
			}
			ref := bytes.Clone(data)
			for i := range 40 {
				root := large
				if i%2 == 0 {
					root = small
				}
				wire, err := CompressBOCWithCellHint([]*Cell{root}, algo, nil, i*17)
				if err != nil {
					t.Fatal(err)
				}
				if i%2 != 0 && !bytes.Equal(wire, ref) {
					t.Fatal("different packet after scratch reuse")
				}
				decoded, err := DecompressBOC(wire, 1<<20, small)
				if err != nil || len(decoded) != 1 || decoded[0].HashKey() != root.HashKey() {
					t.Fatalf("round trip: %v", err)
				}
				clear(wire)
				if !bytes.Equal(data, ref) {
					t.Fatal("returned bytes alias scratch")
				}
			}
		})
	}
}

func TestCompressionAllPayloadLengths(t *testing.T) {
	var data [128]byte
	for i := range data {
		data[i] = byte(i*31 + 173)
	}
	for start := 0; start < 1024; start += 16 {
		roots := make([]*Cell, 16)
		for i := range roots {
			roots[i] = BeginCell().MustStoreSlice(data[:], uint(start+i)).EndCell()
		}
		got, err := CompressBOC(roots, CompressionImprovedStructureLZ4, nil)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := DecompressBOC(got, 1<<20, nil)
		if err != nil || len(decoded) != len(roots) {
			t.Fatalf("start %d: %v", start, err)
		}
		for i, r := range roots {
			if decoded[i].HashKey() != r.HashKey() || !bytes.Equal(r.data, decoded[i].data) {
				t.Fatalf("length %d: %x, want %x", start+i, decoded[i].data, r.data)
			}
		}
	}
}

func TestCompressionBalanceScratch(t *testing.T) {
	var scratch balanceDiffScratch
	large := new(big.Int).Lsh(big.NewInt(1), 117)
	parent := scratch.push()
	scratch.add(parent, large)

	child := scratch.push()
	scratch.add(child, large)
	scratch.add(parent, &scratch.sums[child])
	scratch.pop()

	// The next sibling reuses the slot, which has to start from zero.
	next := scratch.push()
	if next != child || scratch.sums[next].Sign() != 0 {
		t.Fatal("a reused slot kept the previous sum")
	}
	scratch.add(next, big.NewInt(-9))
	if scratch.sums[parent].Cmp(new(big.Int).Lsh(big.NewInt(1), 118)) != 0 || scratch.sums[next].Cmp(big.NewInt(-9)) != 0 {
		t.Fatal("a completed child's storage changed the active parent")
	}

	// Growing the stack moves the active sums.
	for range 100 {
		scratch.add(scratch.push(), large)
	}
	for range 100 {
		scratch.pop()
	}
	scratch.add(parent, &scratch.sums[next])
	scratch.add(parent, nil)
	scratch.pop()
	want := new(big.Int).Lsh(big.NewInt(1), 118)
	want.Sub(want, big.NewInt(9))
	if scratch.sums[parent].Cmp(want) != 0 || large.Cmp(new(big.Int).Lsh(big.NewInt(1), 117)) != 0 {
		t.Fatal("incorrect signed balance sum or mutated operand")
	}
}

func TestDecompressionScratchOwnership(t *testing.T) {
	root, state, want := buildStateAwareCompressionFixture(t)
	for _, algo := range []CompressionAlgorithm{CompressionImprovedStructureLZ4, CompressionImprovedStructureLZ4WithState} {
		packet, err := CompressBOC([]*Cell{root}, algo, nil)
		if err != nil {
			t.Fatal(err)
		}
		var work decompressionScratch
		graph, err := work.decompressStructureGraph(packet, 1<<20, state)
		if err != nil {
			t.Fatal(err)
		}
		got := graph.roots()
		file, err := serializeDecompressedGraph(graph, mode31Options())
		if err != nil {
			t.Fatal(err)
		}
		// Invalidate every borrowed buffer. Neither the file nor the returned
		// cells may point into the packet, graph or decompressed bytes.
		clear(packet)
		clear(work.raw)
		clear(work.nodes)
		clear(work.pending)
		clear(work.graph)
		clear(work.roots)
		clear(work.payloads)
		clear(work.refsCnt)
		clear(work.depth)
		clear(work.preset)
		if len(got) != 1 || got[0] == nil || !bytes.Equal(file, want) ||
			!bytes.Equal(got[0].ToBOCWithOptions(mode31Options()), want) {
			t.Fatalf("borrowed decode output for algorithm %d", algo)
		}
	}
}

func TestDecompressionPaddingChecks(t *testing.T) {
	// One root, one ordinary cell, large payload encoded in one byte.
	header := []byte{0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1, 0, 1}
	for _, tail := range [][]byte{nil, {0}, {0, 128}, {128, 128}} {
		var scratch compressionScratch
		packet, err := scratch.packet(append(bytes.Clone(header), tail...), CompressionImprovedStructureLZ4)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecompressBOC(packet, 1024, nil); err == nil {
			t.Fatalf("accepted invalid marker or trailing bytes %x", tail)
		}
	}
}

func TestDecompressionSharedSubtrees(t *testing.T) {
	// Wide enough to cross the worker threshold. Mix shared edges, all
	// prefix lengths and a boundary which must see finalized child hashes.
	var data [128]byte
	level := make([]*Cell, 2048)
	for i := range level {
		for j := range data {
			data[j] = byte(i*29 + j*71)
		}
		level[i] = BeginCell().MustStoreUInt(uint64(i), 16).
			MustStoreSlice(data[:], uint(i%1008)).EndCell()
	}
	first := level[31]
	for len(level) > 2 {
		for i := range len(level) / 2 {
			level[i] = BeginCell().MustStoreUInt(uint64(i), 15).
				MustStoreRef(level[2*i]).MustStoreRef(level[2*i+1]).MustStoreRef(first).EndCell()
		}
		level = level[:len(level)/2]
	}
	mu := mustMerkleUpdateCell(t, level[0], level[1])
	block := BeginCell().MustStoreRef(first).MustStoreRef(level[1]).MustStoreRef(mu).EndCell()
	roots := []*Cell{block, first, block, level[0]}
	want, err := ToBOCWithOptionsErr(roots, mode31Options())
	if err != nil {
		t.Fatal(err)
	}
	packet, err := CompressBOC(roots, CompressionImprovedStructureLZ4, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		out, got, err := DecompressBOCSerialized(packet, 8<<20, nil, mode31Options())
		if err != nil || len(out) != len(roots) || !bytes.Equal(got, want) {
			t.Fatalf("iteration %d: %v, roots=%d equal=%v", i, err, len(out), bytes.Equal(got, want))
		}
		for j := range roots {
			if out[j].HashKey() != roots[j].HashKey() || out[j].Depth() != roots[j].Depth() {
				t.Fatalf("root %d differs", j)
			}
		}
		if out[0] != out[2] || out[0].ref(0) != out[1] {
			t.Fatal("lost shared references")
		}
	}

	// The first leaf is also inside the state update. Regardless of the
	// order in which the surrounding body and the update are discovered,
	// reconstruction must respect the previous state.
	state, next := level[0], level[1]
	statePacket, err := CompressBOC(roots, CompressionImprovedStructureLZ4WithState, state)
	if err != nil {
		t.Fatal(err)
	}
	out, err := DecompressBOC(statePacket, 8<<20, state)
	if err != nil || len(out) != len(roots) {
		t.Fatalf("with state: %v, roots=%d", err, len(out))
	}
	for i, root := range roots {
		if out[i].HashKey() != root.HashKey() {
			t.Fatalf("with state: root %d differs", i)
		}
	}
	if out[0].ref(2).ref(1).HashKey() != next.HashKey() {
		t.Fatal("changed state update")
	}
}
