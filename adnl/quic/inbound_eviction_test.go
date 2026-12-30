package quic

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"testing"
	"time"

	quicgo "github.com/xssnick/quic-go-ton"
)

func TestSelectEvictionsThinsBusiestAddress(t *testing.T) {
	base := time.Now()
	candidate := func(id byte, age time.Duration) evictionCandidate {
		return evictionCandidate{receive: &receiveConnection{peer: [32]byte{id}}, last: base.Add(-age)}
	}
	address := func(last byte) remoteAddressKey {
		return remoteIPKey(&net.UDPAddr{IP: net.IPv4(192, 0, 2, last)})
	}
	byIP := map[remoteAddressKey][]evictionCandidate{
		address(1): {candidate(1, 100*time.Second)},
		address(2): {candidate(2, 10*time.Second), candidate(3, 30*time.Second), candidate(4, 20*time.Second)},
		address(3): {candidate(5, 40*time.Second), candidate(6, time.Second)},
	}

	// The third victim is chosen between two addresses holding two each.
	want := []byte{3, 5, 4}
	victims := selectEvictions(byIP, len(want))
	if len(victims) != len(want) {
		t.Fatalf("selected %d victims, want %d", len(victims), len(want))
	}
	for i, victim := range victims {
		if victim.receive.peer[0] != want[i] {
			t.Fatalf("victim %d is connection %d, want %d", i, victim.receive.peer[0], want[i])
		}
	}
}

type inboundTableTest struct {
	ctx      context.Context
	gateway  *Gateway
	addr     string
	reserved ed25519.PrivateKey
}

func newInboundTableTest(t *testing.T, limits Limits) *inboundTableTest {
	t.Helper()
	gateway, err := NewGatewayWithLimits(limits, mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	gateway.SetConnectionHandler(func(peer *Peer) error {
		peer.SetQueryHandler(func(_ context.Context, body []byte) ([]byte, error) { return body, nil })
		return nil
	})
	reserved := mustKey(t)
	reservedPublic := [32]byte(reserved.Public().(ed25519.PublicKey))
	gateway.SetReceiveClassifier(func(key [32]byte) ReceiveClass {
		if key == reservedPublic {
			return ReceiveReserved
		}
		return ReceiveOrdinary
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	return &inboundTableTest{ctx: ctx, gateway: gateway, addr: startGateway(t, gateway), reserved: reserved}
}

func (s *inboundTableTest) query(t *testing.T, client *Client) {
	t.Helper()
	if answer, err := client.Query(s.ctx, []byte("query"), 64); err != nil || string(answer) != "query" {
		t.Fatalf("query = %q, %v", answer, err)
	}
}

func (s *inboundTableTest) connect(t *testing.T, key ed25519.PrivateKey) *Client {
	t.Helper()
	client, err := Dial(s.ctx, s.addr, key, s.gateway.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	s.query(t, client)
	return client
}

func TestOrdinaryConnectionsOverLimitEvictLeastActive(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxConnections = 2
	// The activity order must not depend on the inactivity check.
	limits.OrdinaryInactivityTimeout = 0
	s := newInboundTableTest(t, limits)

	active, idle := s.connect(t, mustKey(t)), s.connect(t, mustKey(t))
	reserved := s.connect(t, s.reserved)
	s.query(t, idle)
	s.query(t, active)

	newcomer := s.connect(t, mustKey(t))
	select {
	case <-idle.conn.Context().Done():
	case <-s.ctx.Done():
		t.Fatal("no ordinary connection was evicted over the limit")
	}
	var appErr *quicgo.ApplicationError
	if cause := context.Cause(idle.conn.Context()); !errors.As(cause, &appErr) || appErr.ErrorCode != closeOverloaded {
		t.Fatalf("eviction close = %v, want QUIC 503", cause)
	}
	s.query(t, active)
	s.query(t, newcomer)
	s.query(t, reserved)
}

func TestReservedPeerIsAdmittedWhenOrdinaryTablesAreFull(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxConnections = 2
	limits.MaxPeerPaths = 4
	limits.OutboundPathReserve = 2
	s := newInboundTableTest(t, limits)

	first, second := s.connect(t, mustKey(t)), s.connect(t, mustKey(t))
	reserved := s.connect(t, s.reserved)
	s.query(t, first)
	s.query(t, second)
	s.query(t, reserved)
}
