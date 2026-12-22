package adnl

import (
	"context"
	"slices"
	"testing"
)

func receiveGroupPackets(n int) []*UDPPacket {
	packets := make([]*UDPPacket, n)
	for i := range packets {
		data := make([]byte, 960)
		data[31], data[32] = 1, byte(i)
		packets[i] = &UDPPacket{data: data, n: len(data), groMore: i+1 < n}
	}
	return packets
}

func TestUDPRouteGroupBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		split func(a, b *UDPPacket)
	}{
		{"different channel", func(_, b *UDPPacket) { b.data[31]++ }},
		{"short final segment", func(_, b *UDPPacket) { b.n-- }},
		{"invalid packet", func(_, b *UDPPacket) { b.n, b.data = 0, nil }},
		{"next GRO message", func(a, _ *UDPPacket) { a.groMore = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := udpRoute{queue: make(chan *UDPPacket, udpBatchSize*2), group: true}
			p := receiveGroupPackets(4)
			tc.split(p[1], p[2])
			if n := r.publish(p); n != 2 || len(r.queue) != 1 {
				t.Fatalf("published %d packets in %d entries", n, len(r.queue))
			}
			if head := <-r.queue; head != p[0] || head.next != p[1] || p[1].next != nil || p[2].next != nil {
				t.Fatal("packet chain crossed the route or datagram boundary")
			}
		})
	}
}

func TestUDPRouteUngrouped(t *testing.T) {
	g := &Gateway{id: make([]byte, 32)}
	m := &MultiNetManager{
		processors: make(map[string]udpRoute),
		src:        make(map[*Gateway]chan *UDPPacket),
	}
	roots := make(chan *UDPPacket, udpBatchSize*2)
	if err := m.initWithRootPackets(g, "", roots); err != nil {
		t.Fatal(err)
	}
	check := func(id []byte, queue <-chan *UDPPacket) {
		t.Helper()
		r := m.processors[string(id)]
		p := receiveGroupPackets(2)
		for _, pkt := range p {
			copy(pkt.data, id)
		}
		if n := r.publish(p); n != 1 || len(queue) != 1 || <-queue != p[0] || p[0].next != nil {
			t.Fatalf("single-packet route accepted %d packets", n)
		}
	}
	check(g.id, roots)

	// Public InitConnection users expect one datagram per queue entry.
	if err := m.InitConnection(g, ""); err != nil {
		t.Fatal(err)
	}
	id := receiveGroupPackets(1)[0].data[:32]
	g.onChannelOpen(&Channel{id: id})
	check(id, m.GetReaderChan(g))
}

func TestUDPRouteFullQueue(t *testing.T) {
	r := udpRoute{queue: make(chan *UDPPacket, udpBatchSize*2), group: true}
	// Two full groups already account for the original queue capacity.
	for range 2 {
		if n := r.publish(receiveGroupPackets(udpBatchSize)); n != udpBatchSize {
			t.Fatalf("expected full group, got %d", n)
		}
	}
	if n := r.publish(receiveGroupPackets(3)); n != 1 {
		t.Fatalf("grouped %d packets under backlog", n)
	}
	for len(r.queue) < cap(r.queue) {
		r.queue <- &UDPPacket{}
	}
	p := receiveGroupPackets(3)
	if n := r.publish(p); n != 0 || len(r.queue) != cap(r.queue) {
		t.Fatalf("full queue accepted %d packets", n)
	}
	for _, pkt := range p {
		if pkt.next != nil {
			t.Fatal("rejected receive buffer still links to another slot")
		}
	}
}

type receiveGroupReader struct {
	NetManager
	t     *testing.T
	freed []*UDPPacket
}

func (r *receiveGroupReader) Free(p *UDPPacket) {
	if p.next != nil {
		r.t.Fatal("packet returned to pool with a live link")
	}
	r.freed = append(r.freed, p)
}

func TestGatewayReceiveGroupOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop bool
		want []byte
	}{
		{"normal", false, []byte{0, 1, 2, 3}},
		{"close during callback", true, []byte{0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := udpRoute{queue: make(chan *UDPPacket, udpBatchSize*2), group: true}
			p := receiveGroupPackets(4)
			if n := r.publish(p); n != len(p) || len(r.queue) != 1 {
				t.Fatalf("published %d packets in %d entries", n, len(r.queue))
			}
			close(r.queue)

			reader := &receiveGroupReader{t: t}
			var got []byte
			g := &Gateway{
				globalCtx: ctx, reader: reader,
				processors: map[string]*srvProcessor{
					string(p[0].data[:32]): {processor: func(buf []byte) error {
						got = append(got, buf[0])
						if tc.stop {
							cancel()
						}
						return nil
					}},
				},
			}
			g.listenPackets(r.queue, true)
			if !slices.Equal(got, tc.want) || !slices.Equal(reader.freed, p) {
				t.Fatalf("processed %v, freed %d packets", got, len(reader.freed))
			}
		})
	}
}
