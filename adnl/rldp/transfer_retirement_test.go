package rldp

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xssnick/tonutils-go/tl"
)

func inboundTransferCount(addr string) int {
	return transferCounts(addr).active
}

func transferCounts(addr string) inboundTransferCounts {
	ip := netip.MustParseAddr(addr)
	inboundTransfers.Lock()
	defer inboundTransfers.Unlock()
	return inboundTransfers.byIP[ip]
}

func TestRLDPCodecFailureReleasesAdmission(t *testing.T) {
	client := newAdmissionClient(t, "192.0.2.111:1000")
	for i := uint64(0); i < 1600; i++ {
		part := admissionPart(i)
		part.TotalSize = 56404
		part.FecType = FECRaptorQ{DataSize: 56404, SymbolSize: 1, SymbolsCount: 56404}
		part.Data = []byte{1}
		if err := client.handleMessagePart(part, true); err == nil {
			t.Fatal("codec failure expected")
		}
		if n := inboundTransferCount("192.0.2.111"); n != 0 {
			t.Fatalf("codec failure retained %d slots", n)
		}
	}
	if len(client.recvStreams) != 0 {
		t.Fatal("codec failures retained streams")
	}
	if err := client.handleMessagePart(admissionPart(2000), true); err != nil {
		t.Fatal(err)
	}
}

func singleSymbolMessage(t *testing.T, index uint64) *MessagePart {
	t.Helper()
	data, err := tl.Serialize(Message{ID: make([]byte, 32)}, true)
	if err != nil {
		t.Fatal(err)
	}
	part := admissionPart(index)
	part.TotalSize = uint64(len(data))
	part.FecType = FECRoundRobin{DataSize: uint32(len(data)), SymbolSize: 512, SymbolsCount: 1}
	copy(part.Data, data)
	return part
}

func TestRLDPCompletedTransferReleasesAdmissionImmediately(t *testing.T) {
	const ip = "192.0.2.112"
	client := newAdmissionClient(t, ip+":1000")
	part := singleSymbolMessage(t, 1)
	if err := client.handleMessagePart(part, true); err != nil {
		t.Fatal(err)
	}
	id := [32]byte(part.TransferID)
	receipt := client.completedTransfers[id]
	if receipt == nil || client.recvStreams[id] != nil {
		t.Fatal("expected only a compact receipt after completion")
	}
	if got := transferCounts(ip); got != (inboundTransferCounts{completed: 1}) {
		t.Fatalf("after completion: %+v", got)
	}
	client.cleanupRecvStreams(receipt.expiresAt.Add(-time.Nanosecond))
	if client.completedTransfers[id] != receipt {
		t.Fatal("receipt expired too early")
	}
	client.cleanupRecvStreams(receipt.expiresAt)
	if len(client.completedTransfers) != 0 || transferCounts(ip) != (inboundTransferCounts{}) {
		t.Fatal("expiry did not release the receipt")
	}
	if err := client.handleMessagePart(part, true); err != nil {
		t.Fatal(err)
	}
	if got := client.Stats(); got.Active.InboundStreams != 0 || got.Inbound.TransfersCompleted != 2 ||
		got.Inbound.TransfersExpired != 0 || got.Inbound.TransfersCanceled != 0 {
		t.Fatalf("after transfer ID reuse: %+v", got)
	}
	client.closeState()
	client.closeState()
	if got := transferCounts(ip); got != (inboundTransferCounts{}) {
		t.Fatalf("double close corrupted quota: %+v", got)
	}
}

func TestRLDPCompletedTransfersDoNotExhaustDecoderBudget(t *testing.T) {
	const ip = "192.0.2.115"
	client := newAdmissionClient(t, ip+":1000")
	const count = maxInboundTransfersPerIP * 2
	for i := range count {
		if err := client.handleMessagePart(singleSymbolMessage(t, uint64(i)), true); err != nil {
			t.Fatalf("transfer %d: %v", i, err)
		}
	}
	if got := client.Stats(); got.Active.InboundStreams != 0 || got.Inbound.TransfersStarted != count ||
		got.Inbound.TransfersCompleted != count || got.Inbound.SymbolsReceived != count {
		t.Fatalf("unexpected transfer stats: %+v", got)
	}
	if got := transferCounts(ip); got != (inboundTransferCounts{completed: count}) {
		t.Fatalf("retained: %+v", got)
	}
}

func TestRLDPCompletedTransferLimitAcrossClients(t *testing.T) {
	const ip = "192.0.2.116"
	first := newAdmissionClient(t, ip+":1000")
	second := newAdmissionClient(t, ip+":2000")
	// Fill the rest of the shared budget without constructing 32K decoders.
	addr := netip.MustParseAddr(ip)
	inboundTransfers.Lock()
	inboundTransfers.byIP[addr] = inboundTransferCounts{completed: maxRetainedTransferIDs - 1}
	inboundTransfers.Unlock()
	t.Cleanup(func() {
		first.closeState()
		second.closeState()
		inboundTransfers.Lock()
		delete(inboundTransfers.byIP, addr)
		inboundTransfers.Unlock()
	})
	part := singleSymbolMessage(t, 1)
	if err := first.handleMessagePart(part, true); err != nil {
		t.Fatal(err)
	}
	if err := second.handleMessagePart(admissionPart(2), true); !errors.Is(err, ErrTooManyInboundTransfers) {
		t.Fatalf("second connection bypassed the receipt limit: %v", err)
	}
	if err := first.handleMessagePart(part, true); err != nil {
		t.Fatalf("duplicate at capacity: %v", err)
	}
	first.closeState()
	if err := second.handleMessagePart(admissionPart(2), true); err != nil {
		t.Fatalf("admission after freeing the receipt: %v", err)
	}
}

func TestRLDPCompletedTransferConcurrentDuplicates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, v2 := range []bool{false, true} {
			client := newAdmissionClient(t, "192.0.2.117:1000")
			part := singleSymbolMessage(t, 1)
			var replies, dispatched atomic.Int32
			a := client.adnl.(admissionADNL)
			a.sendCustomMessage = func(ctx context.Context, req tl.Serializable) error {
				var complete Complete
				if v2 {
					complete = Complete(req.(CompleteV2))
				} else {
					complete = req.(Complete)
				}
				if !bytes.Equal(complete.TransferID, part.TransferID) || complete.Part != part.Part {
					t.Errorf("wrong Complete: %+v", complete)
				}
				replies.Add(1)
				return nil
			}
			client.adnl = a
			client.SetOnMessage(func([]byte, []byte) error {
				dispatched.Add(1)
				return nil
			})
			sendCopies := func() {
				var wg sync.WaitGroup
				for range 32 {
					wg.Go(func() {
						if err := client.handleMessagePart(part, v2); err != nil {
							t.Error(err)
						}
					})
				}
				wg.Wait()
			}
			// Simultaneous first symbols must not open another decoder even
			// if it completed between the read and write locks at admission.
			sendCopies()
			if replies.Load() != 1 {
				t.Fatalf("initial Complete count = %d", replies.Load())
			}

			time.Sleep(cancelledTransferCompleteThrottle + time.Millisecond)
			sendCopies()
			if replies.Load() != 2 || dispatched.Load() != 1 || client.Stats().Inbound.TransfersStarted != 1 {
				t.Fatalf("replies=%d deliveries=%d", replies.Load(), dispatched.Load())
			}
			client.closeState()
		}
	})
}

func TestRLDPCompletedOnlyClientKeepsCleanupArmed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ip = "192.0.2.119"
		client := newAdmissionClient(t, ip+":1000")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		a := client.adnl.(admissionADNL)
		a.closerCtx = ctx
		client.adnl = a
		go client.stateCleaner()
		if err := client.handleMessagePart(singleSymbolMessage(t, 1), true); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(_recvStreamFinishedTimeout + 2*recvStreamCleanupInterval)
		synctest.Wait()
		if len(client.completedTransfers) != 0 || transferCounts(ip) != (inboundTransferCounts{}) {
			t.Fatal("receipt kept past its timeout without active decoders")
		}
	})
}

func TestRLDPCloseDuringCompletedTransferDispatch(t *testing.T) {
	const ip = "192.0.2.118"
	client := newAdmissionClient(t, ip+":1000")
	part := singleSymbolMessage(t, 1)
	client.SetOnMessage(func([]byte, []byte) error {
		if err := client.handleMessagePart(part, true); err != nil {
			t.Fatal(err)
		}
		client.closeState()
		return nil
	})
	if err := client.handleMessagePart(part, true); err != nil {
		t.Fatal(err)
	}
	if len(client.completedTransfers) != 0 || transferCounts(ip) != (inboundTransferCounts{}) {
		t.Fatal("completion after close retained a receipt")
	}
	if got := client.Stats().Inbound; got.TransfersCompleted != 1 || got.TransfersCanceled != 0 {
		t.Fatalf("completion after close: %+v", got)
	}
}

func TestRLDPCancellationReleasesAdmission(t *testing.T) {
	client := newAdmissionClient(t, "192.0.2.113:1000")
	part := admissionPart(1)
	id := [32]byte(part.TransferID)
	request := &activeRequest{id: "request", expectedTransferID: id, maxAnswerSize: 1024, deadline: time.Now().Add(time.Minute).UnixMilli()}
	client.activeRequests[request.id] = request
	client.expectedTransfers[id] = request
	if err := client.handleMessagePart(part, true); err != nil {
		t.Fatal(err)
	}
	client.cancelActiveRequest(request)
	if n := inboundTransferCount("192.0.2.113"); n != 0 {
		t.Fatalf("cancellation retained %d", n)
	}
	if err := client.handleMessagePart(part, true); err != nil {
		t.Fatal(err)
	}
	if n := inboundTransferCount("192.0.2.113"); n != 0 {
		t.Fatalf("late canceled part reserved %d", n)
	}
}

func TestRLDPConcurrentRetirementReleasesAdmissionOnce(t *testing.T) {
	client := newAdmissionClient(t, "192.0.2.114:1000")
	part := admissionPart(1)
	if err := client.handleMessagePart(part, true); err != nil {
		t.Fatal(err)
	}
	stream := client.recvStreams[[32]byte(part.TransferID)]
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { client.retireInboundStream(stream, inboundStreamCanceled) })
	}
	wg.Go(client.closeState)
	wg.Wait()
	if n := inboundTransferCount("192.0.2.114"); n != 0 {
		t.Fatalf("concurrent retirement corrupted quota %d", n)
	}
	if err := client.handleMessagePart(admissionPart(2), true); err != nil {
		t.Fatal(err)
	}
	if n := inboundTransferCount("192.0.2.114"); n != 0 {
		t.Fatalf("closed client reserved %d", n)
	}
}
