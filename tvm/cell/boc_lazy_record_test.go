package cell

import (
	"bytes"
	"testing"
)

func TestLazyRecordLengthAndOffsets(t *testing.T) {
	for bits := 0; bits < 1024; bits++ {
		n := (bits + 7) >> 3
		d2 := byte(n + bits/8)
		payload := make([]byte, n+2)
		payload[1] = d2
		if bits&7 != 0 {
			payload[n+1] = 0x80 >> (bits & 7)
		}
		info, next, err := parseBOCPayloadCellInfo(payload, 0, len(payload), 2, true)
		if err != nil || next != len(payload) || int(info.bitLen()) != bits {
			t.Fatalf("length %d: record=%+v next=%d err=%v", bits, info, next, err)
		}
		var fast bocPayloadCellInfo
		if scanBOCRecord2(payload, 0, len(payload), true, &fast) != next || fast != info {
			t.Fatalf("length %d: fast=%+v parsed=%+v", bits, fast, info)
		}
		view := &BOCView{r: bytes.NewReader(payload), size: int64(len(payload)), payloadSize: uint64(len(payload)), refSize: 2}
		var scratch [3]byte
		raw, end, err := view.readCellInfoAt(0, uint64(len(payload)), &scratch)
		if err != nil || raw.bitLen() != info.bitLen() || int(end) != next {
			t.Fatalf("length %d: view=%+v end=%d err=%v", bits, raw, end, err)
		}
	}

	// One cell has stored metadata and a pruned branch takes two slots.
	// Trusting the stored value leaves no hole in the computed arrays.
	empty := BeginCell().EndCell().Hash()
	payload := append([]byte{0, 0, 16, 0}, empty...)
	payload = append(payload, 0, 0, 0, 0, 0x28, 72, byte(PrunedCellType), 1)
	payload = append(payload, empty...)
	payload = append(payload, 0, 0, 0, 0)
	for _, trust := range []bool{false, true} {
		l := lazyBOCLoader{cells: make([]bocPayloadCellInfo, 5), refSzBytes: 2, payload: payload, trustedHashes: trust}
		if err := l.init([]uint32{0, 1, 2, 3, 4}, bocCellIndex{}); err != nil {
			t.Fatal(trust, err)
		}
		m := l.computedMeta.Load()
		var at uint32
		for i, info := range l.cells {
			if trust && i == 1 {
				continue
			}
			if info.hashOffset != at {
				t.Fatalf("trust=%t i=%d offset=%d want %d", trust, i, info.hashOffset, at)
			}
			at++
			if i == 3 {
				at++
			}
		}
		if len(m.hashes) != int(at)*hashSize || len(m.depths) != int(at) {
			t.Fatal(trust, len(m.hashes), len(m.depths))
		}
		for _, id := range []int{0, 1, 2, 4} {
			c, err := l.loadDataCell(id)
			if err != nil || !bytes.Equal(c.Hash(), empty) {
				t.Fatal(trust, id, err)
			}
		}
	}
}
