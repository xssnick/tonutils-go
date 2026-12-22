package adnl

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xssnick/tonutils-go/tl"
)

// Do not start the writer until the caller has discarded its messages.
func customBatchPeer(t *testing.T, channel bool) (*preparedSendPeer, *SyncConn) {
	t.Helper()
	p := newPreparedSendPeer(t, channel)
	conn := newBatchTestPacketConn()
	s := newBatchTestSyncConn(conn, &batchTestConn{}, 4*udpBatchSize)
	w := queuedBatchClient(s, conn.LocalAddr())
	w.peer.server = &Gateway{reader: &SingleNetManager{conn: s}}
	p.adnl.writer = w
	t.Cleanup(func() {
		_ = s.closeConn()
		for len(s.chWrite) > 0 {
			s.discard(<-s.chWrite)
		}
	})
	return p, s
}

// Snapshot the accepted datagrams before returning pooled buffers and reuse
// the ordinary single-packet decryptor and TL parser for interoperability.
func snapshotCustomBatches(t *testing.T, p *preparedSendPeer, s *SyncConn) []int {
	t.Helper()
	var sizes []int
	for len(s.chWrite) > 0 {
		entry := <-s.chWrite
		packets := []syncPacket{entry}
		if entry.batch != nil {
			packets = entry.batch.packets[:entry.batch.n]
		}
		sizes = append(sizes, len(packets))
		for _, pkt := range packets {
			if len(pkt.buf) == 0 || len(pkt.buf) > MaxMTU {
				t.Fatalf("queued %d-byte packet", len(pkt.buf))
			}
			p.writer.packets = append(p.writer.packets, bytes.Clone(pkt.buf))
		}
		s.discard(entry)
	}
	return sizes
}

func TestSendCustomMessagesChannel(t *testing.T) {
	const count = udpBatchSize*2 + 3
	p, s := customBatchPeer(t, true)
	p.adnl.seqno = 100
	p.adnl.confirmSeqno = 77
	reqs := make([]tl.Serializable, count)
	for i := range reqs {
		msg := TestMsg{Data: bytes.Repeat([]byte{byte(i + 1)}, 768)}
		if i%2 == 0 {
			reqs[i] = &msg
		} else {
			reqs[i] = msg
		}
	}
	peer := &peerConn{client: p.adnl}
	if !peer.SupportsBatchMessagePointers() || !p.adnl.SupportsBatchMessagePointers() {
		t.Fatal("native sender does not accept pointers")
	}
	if n, err := peer.SendCustomMessages(t.Context(), reqs); err != nil || n != count {
		t.Fatalf("accepted %d: %v", n, err)
	}
	for _, v := range reqs {
		switch m := v.(type) {
		case *TestMsg:
			clear(m.Data)
			*m = TestMsg{}
		case TestMsg:
			clear(m.Data)
		}
	}
	clear(reqs)
	sizes := snapshotCustomBatches(t, p, s)
	if !slices.Equal(sizes, []int{udpBatchSize, udpBatchSize, 3}) {
		t.Fatalf("queue entries: %v", sizes)
	}
	var total uint64
	for i, data := range p.writer.packets {
		if i%udpBatchSize != 0 && len(data) != len(p.writer.packets[i-1]) {
			t.Fatalf("packet %d changed length within a batch", i)
		}
		total += uint64(len(data))
	}
	stats := p.adnl.Stats()
	if st := stats.Outbound; st.Packets != count || st.Bytes != total || st.WriteErrors != 0 || st.LastPacketAt.IsZero() || stats.Sequences.LocalSeqno != 100+count {
		t.Fatalf("incorrect statistics: %+v", stats)
	}
	var prev *PacketContent
	for i, data := range p.writer.packets {
		if !bytes.Equal(data[:32], p.peerCh.id) {
			t.Fatalf("wrong channel ID for packet %d", i)
		}
		body, err := p.peerCh.decodePacket(data[32:])
		if err != nil {
			t.Fatal(err)
		}
		packet, err := parsePacket(body)
		if err != nil {
			t.Fatal(err)
		}
		if packet.SeqnoValue() != int64(101+i) || packet.ConfirmSeqnoValue() != 77 {
			t.Fatalf("incorrect sequence numbers for packet %d", i)
		}
		if prev != nil && bytes.Equal(prev.Rand1, packet.Rand1) && bytes.Equal(prev.Rand2, packet.Rand2) {
			t.Fatalf("packet %d reused both random fields", i)
		}
		prev = packet
		want := bytes.Repeat([]byte{byte(i + 1)}, 768)
		if len(packet.Messages) != 1 || !bytes.Equal(packet.Messages[0].(MessageCustom).Data.(TestMsg).Data, want) {
			t.Fatalf("payload %d changed", i)
		}
	}
}

func TestSendCustomMessagesAcceptedPrefix(t *testing.T) {
	p, s := customBatchPeer(t, true)
	reqs := []tl.Serializable{MessagePing{Value: 1}, MessagePing{Value: 2}, MessageCreateChannel{Key: []byte{1}}, MessagePing{Value: 4}}
	if n, err := p.adnl.SendCustomMessages(t.Context(), reqs); n != 2 || err == nil {
		t.Fatalf("accepted %d: %v", n, err)
	}
	if n, err := p.adnl.SendCustomMessages(t.Context(), reqs[2:]); n != 0 || err == nil {
		t.Fatalf("accepted %d: %v", n, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if n, err := p.adnl.SendCustomMessages(ctx, reqs[:2]); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("accepted %d: %v", n, err)
	}
	p.adnl.writer = queuedBatchClient(s, nil)
	if n, err := p.adnl.SendCustomMessages(t.Context(), reqs[:2]); n != 0 || !errors.Is(err, ErrNoUDPAddress) {
		t.Fatalf("accepted %d: %v", n, err)
	}
	if st := p.adnl.Stats().Outbound; st.Packets != 2 || st.WriteErrors != 1 {
		t.Fatal(st)
	}
	snapshotCustomBatches(t, p, s)
	_, msgs := p.decodeSent(t)
	if len(msgs) != 2 {
		t.Fatal(len(msgs))
	}
	for i, m := range msgs {
		if m[0].(MessageCustom).Data.(MessagePing).Value != int64(i+1) {
			t.Fatalf("unexpected message: %v", m)
		}
	}
}

func TestSendCustomMessagesFallback(t *testing.T) {
	t.Run("single-only peer", func(t *testing.T) {
		p := newPreparedSendPeer(t, true)
		peer := &peerConn{client: stubPeerConnClient{Peer: p.adnl}}
		if peer.SupportsBatchMessagePointers() {
			t.Fatal("single-only wrapper unexpectedly opted in")
		}
		msgs := []tl.Serializable{MessagePing{Value: 1}, MessagePing{Value: 2}}
		if n, err := peer.SendCustomMessages(t.Context(), msgs); n != 2 || err != nil {
			t.Fatalf("accepted %d: %v", n, err)
		}
		_, got := p.decodeSent(t)
		if len(got) != 2 || got[0][0].(MessageCustom).Data != msgs[0] || got[1][0].(MessageCustom).Data != msgs[1] {
			t.Fatal("single-only peer lost messages")
		}
	})
	t.Run("root", func(t *testing.T) {
		p, s := customBatchPeer(t, false)
		reqs := []tl.Serializable{MessagePing{Value: 1}, MessagePing{Value: 2}}
		if n, err := p.adnl.SendCustomMessages(t.Context(), reqs); err != nil || n != 2 {
			t.Fatalf("accepted %d: %v", n, err)
		}
		snapshotCustomBatches(t, p, s)
		_, msgs := p.decodeSent(t)
		if len(msgs) != 2 {
			t.Fatal(len(msgs))
		}
		for i, m := range msgs {
			if _, ok := m[0].(MessageCreateChannel); !ok || len(m) != 2 || m[1].(MessageCustom).Data.(MessagePing).Value != int64(i+1) {
				t.Fatalf("unexpected root packet: %v", m)
			}
		}
	})
	t.Run("multipart", func(t *testing.T) {
		p, s := customBatchPeer(t, true)
		big := TestMsg{Data: packetCorpusBytes(3000, 0x11)}
		reqs := []tl.Serializable{MessagePing{Value: 1}, big, MessagePing{Value: 3}}
		if n, err := p.adnl.SendCustomMessages(t.Context(), reqs); err != nil || n != 3 {
			t.Fatalf("accepted %d: %v", n, err)
		}
		snapshotCustomBatches(t, p, s)
		_, msgs := p.decodeSent(t)
		if len(msgs) < 4 || msgs[0][0].(MessageCustom).Data.(MessagePing).Value != 1 || msgs[len(msgs)-1][0].(MessageCustom).Data.(MessagePing).Value != 3 {
			t.Fatal("incorrect order around fragmented message")
		}
		var wire []byte
		for _, m := range msgs[1 : len(msgs)-1] {
			part := m[0].(MessagePart)
			if int(part.Offset) != len(wire) {
				t.Fatal("noncontiguous fragment")
			}
			wire = append(wire, part.Data...)
		}
		want, err := tl.Serialize(MessageCustom{Data: big}, true)
		if err != nil || !bytes.Equal(wire, want) {
			t.Fatalf("wrong multipart payload: %v", err)
		}
	})
}

func TestSendCustomMessagesCancelHandoff(t *testing.T) {
	for _, name := range []string{"batch slot", "write queue"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, s := customBatchPeer(t, true)
				s.chWrite = make(chan syncPacket, udpBatchSize)
				msgs := make([]tl.Serializable, udpBatchSize+1)
				for i := range msgs {
					msgs[i] = MessagePing{Value: int64(i)}
				}

				wantN, wantErr := udpBatchSize, context.Canceled
				if name == "write queue" {
					// Fill the queue without consuming the batch slot.
					for range cap(s.chWrite) {
						if _, err := s.WriteTo([]byte{1}, s.conn.LocalAddr()); err != nil {
							t.Fatal(err)
						}
					}
					wantN, wantErr = 0, context.DeadlineExceeded
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				var n int
				var err error
				done := make(chan struct{})
				go func() {
					defer close(done)
					n, err = p.adnl.SendCustomMessages(ctx, msgs)
				}()
				synctest.Wait()
				if len(s.batchSlots) != 1 {
					t.Fatal("sender did not block")
				}
				pending, before := len(s.chWrite), p.adnl.Stats().Outbound
				if wantErr == context.Canceled {
					cancel()
				}
				<-done // synctest advances the clock for the deadline case
				if n != wantN || !errors.Is(err, wantErr) {
					t.Fatalf("accepted %d: %v", n, err)
				}
				if st := p.adnl.Stats(); st.Closed || st.Outbound != before || st.Outbound.Packets != uint64(wantN) {
					t.Fatalf("unexpected peer state: %+v", st)
				}
				if len(s.chWrite) != pending || len(s.batchSlots) != wantN/udpBatchSize {
					t.Fatal("canceled batch changed queue or leaked a reservation")
				}
				for len(s.chWrite) > 0 {
					s.discard(<-s.chWrite)
				}
				if n, err := p.adnl.SendCustomMessages(t.Context(), msgs[:2]); n != 2 || err != nil {
					t.Fatalf("retry accepted %d: %v", n, err)
				}
			})
		})
	}
}
