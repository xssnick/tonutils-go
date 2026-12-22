package adnl

import (
	"bytes"
	"errors"
	"net"
	"testing"
	"testing/synctest"
	"unsafe"
)

func queuedBatchClient(s *SyncConn, addr net.Addr) *clientConn {
	return &clientConn{peer: &peerConn{server: &Gateway{}, addr: unsafe.Pointer(&addr)}, queue: s, closer: make(chan bool)}
}

func queuedBatchPackets(n int) []syncPacket {
	packets := make([]syncPacket, n)
	for i := range packets {
		owner := getPacketBuild(0)
		owner.WriteByte(byte(i + 1))
		packets[i] = syncPacket{buf: owner.Bytes(), owner: owner}
	}
	return packets
}

func TestQueuedBatchOrderAndPartialWrite(t *testing.T) {
	conn := newBatchTestPacketConn()
	addr := conn.LocalAddr()
	var seen [][]byte
	done := make(chan struct{})
	batch := &batchTestConn{write: func(packets []syncPacket) (int, error) {
		data := make([]byte, len(packets))
		for i, p := range packets {
			if p.addr != addr || len(p.buf) != 1 {
				t.Error("invalid queued packet")
				return 0, net.ErrClosed
			}
			data[i] = p.buf[0]
		}
		seen = append(seen, data)
		if len(seen) == 2 {
			return 2, nil
		}
		if data[0] == 5 {
			close(done)
		}
		return len(packets), nil
	}}
	s := newBatchTestSyncConn(conn, batch, 4)
	c := queuedBatchClient(s, addr)
	if _, err := s.WriteTo([]byte{0}, addr); err != nil {
		t.Fatal(err)
	}
	packets := queuedBatchPackets(4)
	if err := c.writePackets(t.Context(), packets); err != nil {
		t.Fatal(err)
	}
	clear(packets)
	if _, err := s.WriteTo([]byte{5}, addr); err != nil {
		t.Fatal(err)
	}
	if n := len(s.chWrite); n != 3 {
		t.Fatalf("got %d queue entries, want 3", n)
	}
	go s.writer()
	t.Cleanup(func() { _ = s.Close() })
	waitBatchTestDone(t, done)
	_ = s.Close()
	want := [][]byte{{0}, {1, 2, 3, 4}, {3, 4}, {5}}
	if len(seen) != len(want) {
		t.Fatal(seen)
	}
	for i := range want {
		if !bytes.Equal(seen[i], want[i]) {
			t.Fatal(seen)
		}
	}
	if len(s.batchSlots) != 0 {
		t.Fatal("reservation not released")
	}
}

func TestQueuedBatchCloseAndBackpressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newBatchTestPacketConn()
		batch := &batchTestConn{write: func(packets []syncPacket) (int, error) {
			return 0, net.ErrClosed
		}}
		s := newBatchTestSyncConn(conn, batch, 2*udpBatchSize)
		c := queuedBatchClient(s, conn.LocalAddr())
		// One held batch behind a failing single and one still in the queue.
		_, _ = s.WriteTo([]byte{0}, conn.LocalAddr())
		for range 2 {
			if err := c.writePackets(t.Context(), queuedBatchPackets(udpBatchSize)); err != nil {
				t.Fatal(err)
			}
		}
		pending := queuedBatchPackets(udpBatchSize)
		result := make(chan error, 1)
		go func() { result <- c.writePackets(t.Context(), pending) }()
		synctest.Wait()
		if len(result) != 0 || len(s.chWrite) != 3 {
			t.Fatal("exceeded the batch queue budget")
		}
		go s.writer()
		if err := <-result; !errors.Is(err, net.ErrClosed) {
			t.Fatalf("pending batch returned %v", err)
		}
		<-s.writeDone
		if len(s.batchSlots) != 0 || len(s.chWrite) != 0 {
			t.Fatal("batch left queued during close")
		}
		for i := range pending {
			if pending[i].owner == nil || pending[i].buf[0] != byte(i+1) {
				t.Fatal("caller lost rejected buffer")
			}
			pending[i].release()
		}
	})
}

func TestQueuedBatchInvalidPeer(t *testing.T) {
	s := newBatchTestSyncConn(newBatchTestPacketConn(), &batchTestConn{}, 1)
	c := queuedBatchClient(s, nil)
	packets := queuedBatchPackets(1)
	defer packets[0].release()
	if err := c.writePackets(t.Context(), packets); !errors.Is(err, ErrNoUDPAddress) {
		t.Fatal(err)
	}
	_ = c.Close()
	if err := c.writePackets(t.Context(), packets); !errors.Is(err, ErrPeerConnClosed) {
		t.Fatal(err)
	}
	if len(s.chWrite) != 0 {
		t.Fatal("invalid peer enqueued packets")
	}
}

func TestQueuedBatchPeerCloseCancelsHandoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := newBatchTestPacketConn()
		s := newBatchTestSyncConn(conn, &batchTestConn{}, 0)
		c := queuedBatchClient(s, conn.LocalAddr())
		packets := queuedBatchPackets(1)
		defer packets[0].release()
		done := make(chan error, 1)
		go func() { done <- c.writePackets(t.Context(), packets) }()
		synctest.Wait()
		if len(s.batchSlots) != 1 {
			t.Fatal("not waiting on writer")
		}
		_ = c.Close()
		if err := <-done; !errors.Is(err, ErrPeerConnClosed) {
			t.Fatal(err)
		}
		if len(s.batchSlots) != 0 || packets[0].owner == nil {
			t.Fatal("rejected batch retained reservation or lost buffer")
		}
	})
}
