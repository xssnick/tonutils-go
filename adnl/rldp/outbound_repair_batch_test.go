package rldp

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/xssnick/tonutils-go/tl"
)

// repairBatchRecorder records which repairs were generated as one prefix.
type repairBatchRecorder struct {
	k, size uint32
	batches []int
	singles []uint32
	err     error
}

func (e *repairBatchRecorder) ResetView([]byte) error { return nil }

func (e *repairBatchRecorder) GenSymbolInto(dst []byte, id uint32) error {
	e.singles = append(e.singles, id)
	dst[0], dst[len(dst)-1] = byte(id), ^byte(id)
	return nil
}

func (e *repairBatchRecorder) GenRepairSymbolsInto(dst []byte) error {
	e.batches = append(e.batches, len(dst))
	for i := uint32(0); i < uint32(len(dst)); i += e.size {
		id := e.k + i/e.size
		dst[i], dst[i+e.size-1] = byte(id), ^byte(id)
	}
	return e.err
}

func recordedRepairPart(t *testing.T) (*activeTransferPart, *repairBatchRecorder) {
	t.Helper()
	p := prepareOutboundPart(t, make([]byte, 89*DefaultSymbolSize-71))
	rec := &repairBatchRecorder{k: p.fecSymbolsCount, size: p.fecSymbolSize}
	outboundEncoders.put(len(p.payload), rec.size, rec)
	t.Cleanup(func() {
		p.releaseEncoder()
		if outboundEncoders.take(len(p.payload), rec.size) != rec {
			t.Error("unexpected encoder returned to pool")
		}
	})
	return p, rec
}

func TestRepairBatchBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		offset, count, prepared uint32
	}{
		{"one", 0, 1, 1},
		{"short", 0, 11, 11},
		{"full", 0, 32, 32},
		{"continued", 0, 39, 32},
		{"lateStart", 5, 4, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, rec := recordedRepairPart(t)
			start := rec.k + tc.offset
			b := symbolBatch{end: start + tc.count}
			if _, err := p.symbol(rec.k-1, &b); err != nil || p.encoder != nil {
				t.Fatalf("source acquired encoder, err %v", err)
			}

			var held [][]byte
			for id := start; id < b.end; id++ {
				data, err := p.symbol(id, &b)
				if err != nil {
					t.Fatal(err)
				}
				held = append(held, data)
			}

			var batches []int
			if tc.prepared > 0 {
				batches = []int{int(tc.prepared * rec.size)}
			}
			var singles []uint32
			for id := start + tc.prepared; id < b.end; id++ {
				singles = append(singles, id)
			}
			if !slices.Equal(rec.batches, batches) || !slices.Equal(rec.singles, singles) {
				t.Fatalf("batch bytes %v and single IDs %v, want %v and %v", rec.batches, rec.singles, batches, singles)
			}
			for i, data := range held {
				id := start + uint32(i)
				if len(data) != int(rec.size) || cap(data) != len(data) || data[0] != byte(id) || data[len(data)-1] != ^byte(id) {
					t.Fatalf("bad repair slice for ID %d", id)
				}
			}
		})
	}
}

func TestRepairBatchRetry(t *testing.T) {
	p, rec := recordedRepairPart(t)
	c := newInertClient()
	c.rateLimit = NewTokenBucket(1<<20, "test")
	rejected := errors.New("partial write")
	var first, held []byte
	next := rec.k
	c.adnl = symbolBatchPeer{submit: func(msgs []tl.Serializable) (int, error) {
		for i, m := range msgs {
			part := m.(MessagePartV2)
			if part.Seqno != next+uint32(i) || part.Data[0] != byte(part.Seqno) {
				t.Fatalf("wrong repair %d", part.Seqno)
			}
		}
		if held == nil {
			held = msgs[0].(MessagePartV2).Data
			first = bytes.Clone(held)
			return 3, rejected
		}
		return len(msgs), nil
	}}

	sent, err := c.sendSymbols(t.Context(), p, next, 7, nowMs(), true)
	if sent != 3 || !errors.Is(err, rejected) {
		t.Fatalf("sent %d, err %v", sent, err)
	}

	next += sent
	if sent, err = c.sendSymbols(t.Context(), p, next, 4, nowMs(), true); sent != 4 || err != nil {
		t.Fatalf("resume sent %d, err %v", sent, err)
	}

	next = rec.k
	if sent, err = c.sendSymbols(t.Context(), p, next, 2, nowMs(), true); sent != 2 || err != nil {
		t.Fatalf("retry sent %d, err %v", sent, err)
	}

	k := rec.k
	want := []uint32{k + 3, k + 4, k + 5, k + 6, k, k + 1}
	if !slices.Equal(rec.batches, []int{7 * int(rec.size)}) || !slices.Equal(rec.singles, want) {
		t.Fatalf("retry regenerated prefix: batches %v, singles %v", rec.batches, rec.singles)
	}
	if !bytes.Equal(held, first) {
		t.Fatal("retry changed a retained repair")
	}
}

func TestRepairBatchFailure(t *testing.T) {
	p, rec := recordedRepairPart(t)
	rec.err = errors.New("failed to generate repairs")
	c := newInertClient()
	c.rateLimit = NewTokenBucket(1<<20, "test")
	c.activeTransfers[string(p.transfer.id)] = p.transfer

	sent, err := c.sendSymbols(t.Context(), p, rec.k, 6, nowMs(), true)
	if sent != 0 || !errors.Is(err, rec.err) || !p.transfer.terminal.Load() || p.encoder != nil || len(rec.singles) != 0 {
		t.Fatalf("sent %d after batch error %v, terminal %v", sent, err, p.transfer.terminal.Load())
	}
}
