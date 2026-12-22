package adnl

import (
	"context"
	"errors"
	"net"
	"testing"
	"unsafe"

	"github.com/xssnick/tonutils-go/tl"
)

func TestADNLQueuedWriterNativeOnly(t *testing.T) {
	native := &SyncConn{conn: &net.UDPConn{}}
	for _, tc := range []struct {
		name string
		mgr  NetManager
		want *SyncConn
	}{
		{"single", &SingleNetManager{conn: native}, native},
		{"multi", &MultiNetManager{conn: native}, native},
		{"custom", &SingleNetManager{conn: &SyncConn{conn: newBatchTestPacketConn()}}, nil},
		{"nested", &MultiNetManager{conn: &SyncConn{conn: native}}, nil},
		{"before-init", &SingleNetManager{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newWriter(&peerConn{server: &Gateway{reader: tc.mgr}}, nil)
			if c.queue != tc.want {
				t.Fatalf("native queue = %p, want %p", c.queue, tc.want)
			}
		})
	}
}

// Hold all packets in the queue through many subsequent calls, including
// retries after partial writes, and decrypt them only in the batch writer.
func TestADNLQueuedChannelPackets(t *testing.T) {
	const count = 16
	sender := newPreparedSendPeer(t, true)
	conn := newBatchTestPacketConn()
	addr := conn.LocalAddr()
	var views []syncPacket
	finished := make(chan struct{})
	next := 0
	batch := &batchTestConn{write: func(packets []syncPacket) (int, error) {
		if next == 0 {
			views = packets
		}
		p := packets[0]
		if p.owner == nil || &p.buf[0] != &p.owner.Bytes()[0] {
			t.Error("writer did not receive the packet build buffer")
			return 0, net.ErrClosed
		}
		body, err := sender.peerCh.decodePacket(p.buf[32:])
		if err != nil {
			t.Error(err)
			return 0, net.ErrClosed
		}
		packet, err := parsePacket(body)
		if err != nil {
			t.Error(err)
			return 0, net.ErrClosed
		}
		if got := packet.Messages[0].(MessageCustom).Data.(MessagePing).Value; got != int64(next) {
			t.Errorf("packet %d changed to %d while queued", next, got)
		}
		next++
		if next == count {
			close(finished)
		}
		return 1, nil
	}}
	s := newBatchTestSyncConn(conn, batch, count)
	peer := &peerConn{server: &Gateway{reader: &SingleNetManager{conn: s}}, addr: unsafe.Pointer(&addr)}
	w := newWriter(peer, nil)
	w.queue = s // exercise the native handoff against a controlled batch writer
	sender.adnl.writer = w
	for i := range count {
		req := MessagePing{Value: int64(i)}
		if i%2 == 0 {
			if err := sender.adnl.SendCustomMessage(context.Background(), req); err != nil {
				t.Fatal(err)
			}
		} else {
			prepared, err := PrepareCustomMessage(req)
			if err != nil {
				t.Fatal(err)
			}
			if err := sender.adnl.SendPreparedCustomMessage(context.Background(), prepared); err != nil {
				t.Fatal(err)
			}
		}
	}
	go s.writer()
	defer s.Close()
	select {
	case <-finished:
	case <-s.writeDone:
		t.Fatal("writer stopped early")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	for i, p := range views {
		if p.owner != nil || p.addr != nil || p.buf != nil {
			t.Fatalf("writer retained packet %d", i)
		}
	}
	if stats := sender.adnl.Stats(); stats.Outbound.Packets != count {
		t.Fatalf("stats do not include queued packets: %+v", stats.Outbound)
	}
	if err := sender.adnl.SendCustomMessage(context.Background(), MessagePing{}); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("send on closed queue: %v", err)
	}
}

// Root packets and multipart messages use the normal private-copy path.
func TestADNLQueuedBuildFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name    string
		channel bool
		size    int
	}{
		{"root", false, 100},
		{"multipart", true, 3000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPreparedSendPeer(t, tc.channel)
			wire := PrepareCustomMessageParts(make([]byte, tc.size))
			var queued syncPacket
			packet, packets, err := p.adnl.buildRequestMaySplitWire(wire.Wire(), false, &queued)
			if err != nil {
				t.Fatal(err)
			}
			if queued.owner != nil || (packet == nil && len(packets) == 0) {
				t.Fatal("expected privately owned packets")
			}
		})
	}
}

func TestADNLQueuedWriterMissingEndpoint(t *testing.T) {
	var addr net.Addr
	sender := newPreparedSendPeer(t, true)
	s := newBatchTestSyncConn(newBatchTestPacketConn(), nil, 1)
	peer := &peerConn{server: &Gateway{reader: &SingleNetManager{conn: s}}, addr: unsafe.Pointer(&addr)}
	w := newWriter(peer, nil)
	w.queue = s
	sender.adnl.writer = w
	if err := sender.adnl.SendCustomMessage(context.Background(), tl.Raw{0, 0, 0, 0}); !errors.Is(err, ErrNoUDPAddress) {
		t.Fatalf("missing address error = %v", err)
	}
	if len(s.chWrite) != 0 {
		t.Fatal("enqueued without an address")
	}
	if stats := sender.adnl.Stats(); stats.Outbound.WriteErrors != 1 {
		t.Fatalf("missing address: %+v", stats.Outbound)
	}
}
