package quic

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"golang.org/x/net/ipv4"
)

func TestGatewayIPv4Allowlist(t *testing.T) {
	server, err := NewGateway(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	server.SetConnectionHandler(func(peer *Peer) error {
		peer.SetQueryHandler(func(ctx context.Context, payload []byte) ([]byte, error) {
			return payload, nil
		})
		return nil
	})
	addr := startGateway(t, server)
	client, err := NewGateway(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	client.SetIPv4Allowlist(map[[4]byte]struct{}{})
	if _, err := client.DialDefault(ctx, server.PublicKey(), addr); !errors.Is(err, ErrIPNotAllowed) {
		t.Fatalf("blocked dial: %v", err)
	}
	ips := map[[4]byte]struct{}{{127, 0, 0, 1}: {}}
	client.SetIPv4Allowlist(ips)
	server.SetIPv4Allowlist(ips)
	clear(ips)
	peer, err := client.DialDefault(ctx, server.PublicKey(), addr)
	if err != nil {
		t.Fatal(err)
	}
	server.SetIPv4Allowlist(map[[4]byte]struct{}{{127, 0, 0, 1}: {}, {192, 0, 2, 1}: {}})
	if reply, err := peer.Query(ctx, []byte("hello"), 0); err != nil || string(reply) != "hello" {
		t.Fatalf("query after allowlist update: %q, %v", reply, err)
	}
	remote := server.Peer(server.PublicKey(), client.PublicKey())
	if remote == nil {
		t.Fatal("missing inbound peer")
	}
	remote.mu.RLock()
	inbound := remote.inbound
	remote.mu.RUnlock()
	outbound := peer.outboundClient()
	if inbound == nil || outbound == nil {
		t.Fatal("missing connection")
	}
	server.SetIPv4Allowlist(ips)
	client.SetIPv4Allowlist(ips)
	for _, path := range []*Client{inbound, outbound} {
		select {
		case <-path.conn.Context().Done():
		case <-ctx.Done():
			t.Fatal("revoked connection was not closed")
		}
	}

	other, err := NewGateway(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	blocked, stop := context.WithTimeout(ctx, 200*time.Millisecond)
	defer stop()
	if _, err := other.DialDefault(blocked, server.PublicKey(), addr); err == nil || blocked.Err() == nil {
		t.Fatalf("server answered a blocked handshake: %v", err)
	}
	server.SetIPv4Allowlist(nil)
	client.SetIPv4Allowlist(nil)
	if _, err := client.DialDefault(ctx, server.PublicKey(), addr); err != nil {
		t.Fatalf("dial after public access restored: %v", err)
	}
}

func TestIPv4AllowlistPreservesQUICBatchBufferOwnership(t *testing.T) {
	ips := ipv4Allowlist{{192, 0, 2, 1}: {}}
	ms := make([]ipv4.Message, 4)
	for i := range ms {
		ms[i] = ipv4.Message{
			Buffers: [][]byte{{byte(i), 0}},
			OOB:     []byte{byte(10 + i), 0},
			N:       1, NN: 1, Flags: i,
			Addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, byte(i%2)), Port: 1000 + i},
		}
	}
	ms[0].Addr = &net.UDPAddr{IP: net.IPv6loopback}
	first := &ms[0].Buffers[0][0]
	second := &ms[1].Buffers[0][0]
	if kept := ips.filterBatch(ms); kept != 2 {
		t.Fatalf("kept %d packets", kept)
	}
	if first != &ms[0].Buffers[0][0] || second != &ms[1].Buffers[0][0] {
		t.Fatal("QUIC batch buffer ownership changed")
	}
	for i, want := range []int{1, 3} {
		m := ms[i]
		if m.N != 1 || m.NN != 1 || m.Buffers[0][0] != byte(want) || m.OOB[0] != byte(10+want) ||
			m.Flags != want || m.Addr.(*net.UDPAddr).Port != 1000+want {
			t.Fatalf("unexpected message %d: %+v", i, m)
		}
	}
}

func BenchmarkIPv4AllowlistQUICBatch(b *testing.B) {
	ips := make(ipv4Allowlist, 1024)
	for i := range 1024 {
		ips[[4]byte{10, 0, byte(i >> 8), byte(i)}] = struct{}{}
	}
	ms := make([]ipv4.Message, 32)
	for i := range ms {
		ms[i].Addr = &net.UDPAddr{IP: net.IPv4(10, 0, 1, byte(i)), Port: 1234}
	}
	b.ReportAllocs()
	for b.Loop() {
		if ips.filterBatch(ms) != len(ms) {
			b.Fatal("allowed batch dropped")
		}
	}
}
