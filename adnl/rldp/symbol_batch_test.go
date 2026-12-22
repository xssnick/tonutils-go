package rldp

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xssnick/raptorq"
	"github.com/xssnick/tonutils-go/tl"
)

type symbolBatchPeer struct {
	MockADNL
	submit func([]tl.Serializable) (int, error)
}

func (m symbolBatchPeer) SendCustomMessages(_ context.Context, messages []tl.Serializable) (int, error) {
	return m.submit(messages)
}

type pointerBatchPeer struct{ symbolBatchPeer }

func (pointerBatchPeer) SupportsBatchMessagePointers() bool { return true }

func TestSymbolBatchPointers(t *testing.T) {
	data := make([]byte, 38*DefaultSymbolSize-11)
	for i := range data {
		data[i] = byte(i + i/256)
	}
	p := prepareOutboundPart(t, data)
	p.transfer.id = bytes.Repeat([]byte{42}, 32)
	c := newInertClient()
	defer c.finishOutboundTransfer(p.transfer, outboundTransferCompleted)
	enc, err := raptorq.NewRaptorQ(p.fecSymbolSize).CreateEncoder(data)
	if err != nil {
		t.Fatal(err)
	}
	var next uint32
	var sizes []int
	c.adnl = pointerBatchPeer{symbolBatchPeer{submit: func(msgs []tl.Serializable) (int, error) {
		sizes = append(sizes, len(msgs))
		for _, msg := range msgs {
			got, ok := msg.(*MessagePartV2)
			if !ok || got == nil {
				t.Fatalf("unexpected message %T", msg)
			}
			want := MessagePartV2{TransferID: p.transfer.id, FecType: p.fec, TotalSize: uint64(len(data)), Seqno: next, Data: enc.GenSymbol(next)}
			wire, err := tl.Serialize(got, true)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := tl.Serialize(want, true)
			if err != nil || !bytes.Equal(wire, ref) {
				t.Fatalf("unexpected symbol %d, err %v", next, err)
			}
			next++
		}
		return len(msgs), nil
	}}}
	n, err := c.sendSymbols(t.Context(), p, 0, 43, nowMs(), true)
	if err != nil || n != 43 || !slices.Equal(sizes, []int{32, 6, 5}) {
		t.Fatalf("sent %d, batches %v, err %v", n, sizes, err)
	}
}

func TestSymbolBatchFlushOrder(t *testing.T) {
	// Start mid-part and end mid-batch, with the repair boundary in between.
	data := make([]byte, 42*DefaultSymbolSize-11)
	for i := range data {
		data[i] = byte(i*37 + i/123)
	}
	p := prepareOutboundPart(t, data)
	c := newInertClient()
	defer c.finishOutboundTransfer(p.transfer, outboundTransferCompleted)
	want, err := raptorq.NewRaptorQ(p.fecSymbolSize).CreateEncoder(data)
	if err != nil {
		t.Fatal(err)
	}

	var sizes []int
	next := uint32(7)
	c.adnl = symbolBatchPeer{submit: func(messages []tl.Serializable) (int, error) {
		sizes = append(sizes, len(messages))
		if next < p.fecSymbolsCount && p.encoder != nil {
			t.Fatal("started a repair solve before handing off every source")
		}
		for _, msg := range messages {
			part := msg.(MessagePartV2)
			if part.Seqno != next || !bytes.Equal(part.Data, want.GenSymbol(next)) {
				t.Fatalf("wrong symbol for seq %d, got seq %d", next, part.Seqno)
			}
			if _, ok := p.sendClock.SentAt(next); !ok {
				t.Fatalf("seq %d has no send timestamp during handoff", next)
			}
			next++
		}
		return len(messages), nil
	}}
	sent, err := c.sendSymbols(t.Context(), p, 7, 75, nowMs(), true)
	if err != nil || sent != 75 || !slices.Equal(sizes, []int{32, 3, 32, 8}) {
		t.Fatalf("sent %d, batches %v, err %v", sent, sizes, err)
	}
}

func TestSymbolBatchRetirementDuringHandoff(t *testing.T) {
	p := prepareOutboundPart(t, bytes.Repeat([]byte{7}, 10000))
	c := newInertClient()
	c.rateLimit = NewTokenBucket(1<<20, "peer")
	c.rateLimit.ConsumeUpTo(1 << 20)
	resume := make(chan struct{})
	queued := make(chan struct{})
	c.adnl = symbolBatchPeer{submit: func(msgs []tl.Serializable) (int, error) {
		first := msgs[0].(MessagePartV2)
		before := bytes.Clone(first.Data)
		close(queued)
		<-resume
		if !bytes.Equal(first.Data, before) {
			t.Error("repair buffer changed during handoff")
		}
		return len(msgs), nil
	}}
	go func() {
		<-queued
		c.finishOutboundTransfer(p.transfer, outboundTransferCanceled)
		close(resume)
	}()
	sent, err := c.sendSymbols(t.Context(), p, p.fecSymbolsCount, 40, nowMs(), true)
	if err != nil || sent != 32 || p.encoder != nil || c.rateLimit.GetTokensLeft() != int64(8*p.fecSymbolSize) {
		t.Fatalf("sent %d, encoder retained %v, tokens %d, err %v", sent, p.encoder != nil, c.rateLimit.GetTokensLeft(), err)
	}
}

func TestSymbolBatchAcceptedPrefix(t *testing.T) {
	rejected := errors.New("batch rejected")
	for _, tc := range []struct {
		name string
		n    int
		err  error
		want uint32
	}{
		{"partial", 5, rejected, 37},
		{"short", 5, nil, 37},
		{"negative", -1, nil, 32},
		{"excess", 33, nil, 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newInertClient()
			c.rateCtrl, c.rateLimit = newBBR(t, 8<<20, BBRv2Options{})
			c.rateLimit.ConsumeUpTo(8 << 20)
			p := prepareOutboundPart(t, make([]byte, 80*DefaultSymbolSize))
			calls := 0
			c.adnl = symbolBatchPeer{submit: func(msgs []tl.Serializable) (int, error) {
				calls++
				if calls == 1 {
					return len(msgs), nil
				}
				return tc.n, tc.err
			}}
			sent, err := c.sendSymbols(t.Context(), p, 4, 72, nowMs(), true)
			if err == nil || (tc.err != nil && !errors.Is(err, tc.err)) || sent != tc.want || calls != 2 {
				t.Fatalf("sent %d, calls %d, err %v", sent, calls, err)
			}
			stats := c.Stats().Outbound
			if stats.SymbolsSent != uint64(tc.want) || stats.SymbolBytesSent != uint64(tc.want*p.fecSymbolSize) {
				t.Fatalf("accepted prefix miscounted: %+v", stats)
			}
			if got, want := c.rateLimit.GetTokensLeft(), int64((72-tc.want)*p.fecSymbolSize); got != want {
				t.Fatalf("refunded %d bytes, want %d", got, want)
			}
		})
	}
}

func TestSymbolBatchRecoveryResumesAfterPrefix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c := newInertClient()
		c.useV2.Store(true)
		c.rateCtrl, c.rateLimit = newBBR(t, 8<<20, BBRv2Options{})
		p := prepareOutboundPart(t, make([]byte, 64*DefaultSymbolSize))
		p.startedAt = time.Now()
		p.recoveryReady.Store(true)
		c.activeTransfers[string(p.transfer.id)] = p.transfer
		var starts []uint32
		c.adnl = symbolBatchPeer{MockADNL: MockADNL{closerCtx: ctx}, submit: func(msgs []tl.Serializable) (int, error) {
			starts = append(starts, msgs[0].(MessagePartV2).Seqno)
			if len(starts) == 1 {
				return 5, errors.New("temporary write error")
			}
			return len(msgs), nil
		}}
		go c.recoverySender()
		c.activateRecoveryLoop()
		time.Sleep(2 * time.Millisecond)
		synctest.Wait()
		if !slices.Equal(starts, []uint32{0, 5, 37, 64}) || p.seqno != p.fastSeqnoTill {
			t.Fatalf("batch starts %v, next seq %d, want %d", starts, p.seqno, p.fastSeqnoTill)
		}
	})
}

func TestSymbolBatchLegacyFallback(t *testing.T) {
	c := newInertClient()
	p := prepareOutboundPart(t, make([]byte, 10*DefaultSymbolSize))
	var next uint32
	c.adnl = symbolBatchPeer{MockADNL: MockADNL{sendCustomMessage: func(_ context.Context, m tl.Serializable) error {
		if got := m.(MessagePart).Seqno; got != next {
			t.Fatalf("seq %d, want %d", got, next)
		}
		next++
		return nil
	}}}
	if sent, err := c.sendSymbols(t.Context(), p, 0, 10, nowMs(), false); sent != 10 || next != 10 || err != nil {
		t.Fatalf("sent %d, calls %d, err %v", sent, next, err)
	}
}
