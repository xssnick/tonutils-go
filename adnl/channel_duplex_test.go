package adnl

import (
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

func TestChannelConcurrentInboundReplay(t *testing.T) {
	a, _, ch := testADNLWithReadyChannel(t)
	atomic.StoreInt64(&a.respondWithNopAfter, math.MaxInt64)
	var deliveries [256]atomic.Int32
	a.SetCustomMessageHandler(func(m *MessageCustom) error {
		deliveries[m.Data.(MessagePong).Value-1].Add(1)
		return nil
	})

	// Root and channel packets share the peer's sequence space.
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			for i := range deliveries {
				seqno := int64(i + 1)
				packet := &PacketContent{
					Seqno:    &seqno,
					Messages: []any{MessageCustom{Data: MessagePong{Value: seqno}}},
				}
				var err error
				if worker == 0 {
					err = a.processPacket(packet, false)
				} else {
					err = a.processChannelPacket(ch, packet, 120)
				}
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()

	for i := range deliveries {
		if count := deliveries[i].Load(); count != 1 {
			t.Fatalf("seqno %d delivered %d times", i+1, count)
		}
	}
	if confirmed := atomic.LoadInt64(&a.confirmSeqno); confirmed != int64(len(deliveries)) {
		t.Fatalf("confirm seqno = %d, want %d", confirmed, len(deliveries))
	}
}

func TestChannelConcurrentPeerReinit(t *testing.T) {
	a, _, ch := testADNLWithReadyChannel(t)
	seqno := int64(1)
	epoch := int32(100)
	reinit := &PacketContent{Seqno: &seqno, ReinitDate: &epoch}
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			n := int64(i + 2)
			if err := a.processChannelPacket(ch, &PacketContent{Seqno: &n}, 120); err != nil && err != errStaleChannel {
				t.Error(err)
			}
		})
	}
	if err := a.processChannelPacket(ch, reinit, 120); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	if err := a.processChannelPacket(ch, &PacketContent{}, 120); err != errStaleChannel {
		t.Fatalf("old channel returned %v after reinit", err)
	}
	if confirmed := atomic.LoadInt64(&a.confirmSeqno); confirmed != seqno {
		t.Fatalf("old channel advanced the new replay window to %d", confirmed)
	}
}

// Each iteration builds one outgoing packet while the same peer processes
// one already decoded inbound packet. No socket or timer drives the workload.
func BenchmarkADNLChannelDuplex(b *testing.B) {
	a, ch, _ := packetBuildPeer(b)
	a.channelPtr = unsafe.Pointer(ch)
	wire := make([]byte, 836)
	var seqno int64
	packet := &PacketContent{Seqno: &seqno, Messages: []any{MessageNop{}}}
	done := make(chan error, 1)
	b.ReportAllocs()
	b.ResetTimer()
	go func() {
		for range b.N {
			seqno++
			if err := a.processChannelPacket(ch, packet, 120); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for range b.N {
		if _, err := a.buildRequestMessage(nil, wire, nil); err != nil {
			b.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		b.Fatal(err)
	}
}
