package rldp

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/xssnick/raptorq"
	"github.com/xssnick/tonutils-go/tl"
)

func prepareOutboundPart(t *testing.T, data []byte) *activeTransferPart {
	t.Helper()
	tx := &activeTransfer{data: data, totalSize: uint64(len(data)), timeoutAt: time.Now().Add(time.Minute).UnixMilli()}
	if ok, err := tx.prepareNextPart(); err != nil || !ok {
		t.Fatalf("prepare part: %v, %v", ok, err)
	}
	return tx.getCurrentPart()
}

func TestOutboundRaptorSymbols(t *testing.T) {
	for _, n := range []int{1, 768, 769, 3 * 768, 262720} {
		data := make([]byte, n)
		for i := range data {
			data[i] = byte(i*17 + 5)
		}
		p := prepareOutboundPart(t, data)
		want, err := raptorq.NewRaptorQ(p.fecSymbolSize).CreateEncoder(data)
		if err != nil {
			t.Fatal(err)
		}
		batch := symbolBatch{end: want.BaseSymbolsNum() + 37}
		outputs := make([][]byte, batch.end)
		for id := range batch.end {
			if id <= want.BaseSymbolsNum() && p.encoder != nil {
				t.Fatalf("size %d: created encoder before first repair", n)
			}
			outputs[id], err = p.symbol(id, &batch)
			if err != nil {
				t.Fatal(err)
			}
		}

		// A transport can keep every message until after another transfer
		// of the same size reuses the encoder.
		enc := p.encoder
		if enc == nil {
			t.Fatal("no encoder for repairs")
		}
		c := newInertClient()
		c.finishOutboundTransfer(p.transfer, outboundTransferCompleted)
		if p.encoder != nil {
			t.Fatal("completed part retained encoder")
		}
		next := prepareOutboundPart(t, bytes.Repeat([]byte{0xe1}, n))
		b := symbolBatch{end: next.fecSymbolsCount + 1}
		got, err := next.symbol(next.fecSymbolsCount, &b)
		if err != nil {
			t.Fatal(err)
		}
		if enc != next.encoder {
			t.Fatal("encoder was not reused")
		}
		fresh, err := raptorq.NewRaptorQ(next.fecSymbolSize).CreateEncoder(next.payload)
		if err != nil || !bytes.Equal(got, fresh.GenSymbol(next.fecSymbolsCount)) {
			t.Fatalf("size %d: wrong repair after reset, err %v", n, err)
		}
		c.finishOutboundTransfer(next.transfer, outboundTransferCanceled)
		for id, sym := range outputs {
			if !bytes.Equal(sym, want.GenSymbol(uint32(id))) {
				t.Fatalf("size %d: stale or incorrect symbol %d", n, id)
			}
		}
	}
}

func TestOutboundEncoderRetiredDuringSend(t *testing.T) {
	p := prepareOutboundPart(t, bytes.Repeat([]byte{7}, 10000))
	c := newInertClient()
	c.rateLimit = NewTokenBucket(1<<20, "test")
	ctx := t.Context()
	started, resume := make(chan struct{}), make(chan struct{})
	c.adnl = MockADNL{sendCustomMessage: func(_ context.Context, v tl.Serializable) error {
		msg := v.(MessagePartV2)
		before := bytes.Clone(msg.Data)
		close(started)
		<-resume
		if !bytes.Equal(msg.Data, before) {
			t.Error("repair changed while send was blocked")
		}
		return nil
	}}
	var wg sync.WaitGroup
	wg.Go(func() {
		sent, err := c.sendSymbols(ctx, p, p.fecSymbolsCount, 3, time.Now().UnixMilli(), true)
		if err != nil || sent != 1 {
			t.Errorf("sent %d, err %v", sent, err)
		}
	})
	<-started
	c.finishOutboundTransfer(p.transfer, outboundTransferCanceled)
	next := prepareOutboundPart(t, bytes.Repeat([]byte{9}, len(p.payload)))
	batch := symbolBatch{end: next.fecSymbolsCount + 1}
	if _, err := next.symbol(next.fecSymbolsCount, &batch); err != nil {
		t.Error(err)
	}
	close(resume)
	wg.Wait()
	if p.encoder != nil {
		t.Fatal("stale sender reopened encoder")
	}
	c.finishOutboundTransfer(next.transfer, outboundTransferCompleted)
}

func TestOutboundEncoderMultipart(t *testing.T) {
	data := bytes.Repeat([]byte{0x59}, int(PartSize)+101)
	p := prepareOutboundPart(t, data)
	b := symbolBatch{end: p.fecSymbolsCount + 1}
	tail, err := p.symbol(p.fecSymbolsCount-1, &b)
	if err != nil || !bytes.Equal(tail[PartSize%DefaultSymbolSize:], make([]byte, DefaultSymbolSize-PartSize%DefaultSymbolSize)) {
		t.Fatalf("source tail leaks data from next part: %v", err)
	}
	if _, err = p.symbol(p.fecSymbolsCount, &b); err != nil {
		t.Fatal(err)
	}
	if ok, err := p.transfer.prepareNextPart(); err != nil || !ok {
		t.Fatalf("next part: %v, %v", ok, err)
	}
	if _, err = p.symbol(p.fecSymbolsCount, &b); !errors.Is(err, errPartRetired) || p.encoder != nil {
		t.Fatalf("retired encoder still available: %v", err)
	}
	if !bytes.Equal(p.transfer.getCurrentPart().payload, data[PartSize:]) {
		t.Fatal("final part payload changed")
	}
}

type failedEncoder struct{}

func (*failedEncoder) GenSymbolInto([]byte, uint32) error { return errors.New("test repair failure") }
func (*failedEncoder) GenRepairSymbolsInto([]byte) error  { return errors.New("test repair failure") }
func (*failedEncoder) ResetView([]byte) error             { return errors.New("test reset failure") }

type blockingEncoder struct {
	failedEncoder
	started, resume chan struct{}
}

func (e *blockingEncoder) GenSymbolInto([]byte, uint32) error {
	close(e.started)
	<-e.resume
	return nil
}

// Completion is handled on the receive path and must not wait for a solve that
// is no longer needed. The encoder still has to return to the pool afterwards.
func TestOutboundEncoderReleaseDuringSolve(t *testing.T) {
	const size = 12347
	p := prepareOutboundPart(t, make([]byte, size))
	enc := &blockingEncoder{started: make(chan struct{}), resume: make(chan struct{})}
	p.encoder = enc

	var wg sync.WaitGroup
	wg.Go(func() {
		b := symbolBatch{end: p.fecSymbolsCount + 1}
		if _, err := p.symbol(p.fecSymbolsCount, &b); err != nil {
			t.Error(err)
		}
	})
	<-enc.started

	finished := make(chan struct{})
	go func() {
		newInertClient().finishOutboundTransfer(p.transfer, outboundTransferCompleted)
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Error("completion waited for the solve")
	}
	if outboundEncoders.take(size, p.fecSymbolSize) != nil {
		t.Error("encoder was pooled while in use")
	}

	close(enc.resume)
	wg.Wait()
	<-finished
	if p.encoder != nil || outboundEncoders.take(size, p.fecSymbolSize) != enc {
		t.Fatal("encoder was not returned after the solve")
	}
}

func TestOutboundEncoderPoolBounds(t *testing.T) {
	var pool encoderPool
	enc := &failedEncoder{}
	pool.put(100, 768, enc)
	if pool.take(101, 768) != nil || pool.take(100, 769) != nil || pool.take(100, 768) != enc || pool.take(100, 768) != nil {
		t.Fatal("cache did not match size and grant exclusive access")
	}
	for i := 1; i <= 100; i++ {
		pool.put(i, 768, enc)
	}
	if pool.count != len(pool.idle) || pool.take(1, 768) != nil {
		t.Fatal("unbounded entry count or wrong eviction")
	}
	pool.put(maxIdleEncoderBytes, 768, enc)
	pool.put(maxIdleEncoderBytes+1, 768, enc)
	if pool.count != 1 || pool.bytes != maxIdleEncoderBytes || pool.take(maxIdleEncoderBytes, 768) != enc || pool.bytes != 0 {
		t.Fatal("idle encoder input budget exceeded")
	}
}

func TestOutboundRepairFailureRetiresTransfer(t *testing.T) {
	p := prepareOutboundPart(t, make([]byte, 12345))
	c := newInertClient()
	c.rateLimit = NewTokenBucket(1<<20, "test")
	c.activeTransfers[string(p.transfer.id)] = p.transfer
	p.encoder = &failedEncoder{}
	defer outboundEncoders.take(len(p.payload), p.fecSymbolSize)
	sent, err := c.sendSymbols(t.Context(), p, p.fecSymbolsCount, 1, 0, true)
	if err == nil || sent != 0 || len(c.activeTransfers) != 0 || !p.transfer.terminal.Load() {
		t.Fatalf("failed solve left transfer active: sent %d, err %v", sent, err)
	}
}
