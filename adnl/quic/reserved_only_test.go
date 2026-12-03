package quic

import (
	"context"
	"crypto/ed25519"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	quicgo "github.com/xssnick/quic-go-ton"
)

func TestReservedOnlyInboundTrustTransitions(t *testing.T) {
	handler := Handler{OnQuery: func(_ context.Context, _ ed25519.PublicKey, body []byte) ([]byte, error) { return body, nil }}
	// Trust transitions use one loopback source; the IP throttle has a separate controlled-clock test.
	limits := DefaultLimits()
	limits.DiscouragedIPInterval = time.Nanosecond
	addr, server := startPhase1ReviewServer(t, handler, limits, mustKey(t))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	trusted, ordinary := mustKey(t), mustKey(t)
	dial := func(key ed25519.PrivateKey) *Client {
		t.Helper()
		client, err := Dial(ctx, addr, key, server.defaultID.PublicKey())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	query := func(c *Client) {
		t.Helper()
		if answer, err := c.Query(ctx, []byte("query"), 64); err != nil || string(answer) != "query" {
			t.Fatalf("query = %q, error = %v", answer, err)
		}
	}
	forbidden := func(c *Client) {
		t.Helper()
		select {
		case <-c.conn.Context().Done():
		case <-ctx.Done():
			t.Fatal("authenticated connection was not closed")
		}
		var appErr *quicgo.ApplicationError
		if err := context.Cause(c.conn.Context()); !errors.As(err, &appErr) || appErr.ErrorCode != 403 {
			t.Fatalf("connection close = %v, want QUIC 403", err)
		}
	}
	allowed := dial(trusted)
	prior := dial(ordinary)
	query(allowed)
	query(prior)
	var trustedNow atomic.Bool
	trustedNow.Store(true)
	trustedKey := [32]byte(trusted.Public().(ed25519.PublicKey))
	server.SetReceiveClassifier(func(key [32]byte) ReceiveClass {
		if key == trustedKey && trustedNow.Load() {
			return ReceiveReserved
		}
		return ReceiveOrdinary
	})
	server.SetReservedOnly(true)
	forbidden(prior)
	forbidden(dial(ordinary))
	query(allowed)

	trustedNow.Store(false)
	_, _ = allowed.Query(ctx, []byte("after downgrade"), 64)
	forbidden(allowed)
	trustedNow.Store(true)
	allowed = dial(trusted)
	query(allowed)
	server.SetReceiveClassifier(nil)
	forbidden(allowed)

	server.SetReservedOnly(false)
	query(dial(ordinary))

	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for server.FloodStats().ClosedForbidden < 4 {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("observed %d forbidden closes, want 4", server.FloodStats().ClosedForbidden)
		}
	}
	if got := server.FloodStats().ClosedForbidden; got != 4 {
		t.Fatalf("observed %d forbidden closes, want 4", got)
	}
}

func TestGatewayReservedOnlyKeepsOutboundConnection(t *testing.T) {
	local, err := NewGateway(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	remote, err := NewGateway(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	localAddr, remoteAddr := startGateway(t, local), startGateway(t, remote)
	remote.SetConnectionHandler(func(p *Peer) error {
		p.SetQueryHandler(func(_ context.Context, query []byte) ([]byte, error) { return query, nil })
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	outbound, err := local.Dial(ctx, local.PublicKey(), remote.PublicKey(), remoteAddr)
	if err != nil {
		t.Fatal(err)
	}
	reverse, err := remote.Dial(ctx, remote.PublicKey(), local.PublicKey(), localAddr)
	if err != nil {
		t.Fatal(err)
	}
	local.SetReservedOnly(true)
	if _, err := reverse.QueryOutbound(ctx, []byte("ordinary"), 64); err == nil {
		t.Fatal("ordinary reverse connection remained usable")
	}
	if answer, err := outbound.QueryOutbound(ctx, []byte("outbound"), 64); err != nil || string(answer) != "outbound" {
		t.Fatalf("outbound connection = %q, error = %v", answer, err)
	}
}

func TestReservedOnlyInvalidatesStaleClosureDecision(t *testing.T) {
	for _, transition := range []string{"promotion", "mode disabled"} {
		t.Run(transition, func(t *testing.T) {
			handler := Handler{OnQuery: func(_ context.Context, _ ed25519.PublicKey, body []byte) ([]byte, error) { return body, nil }}
			addr, server := startPhase1ReviewServer(t, handler, DefaultLimits(), mustKey(t))
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			c, err := Dial(ctx, addr, mustKey(t), server.defaultID.PublicKey())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err = c.Query(ctx, []byte("before"), 64); err != nil {
				t.Fatal(err)
			}
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			server.SetReceiveClassifier(func([32]byte) ReceiveClass {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return ReceiveOrdinary
			})
			go func() { server.SetReservedOnly(true); close(done) }()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("classifier did not see authenticated peer")
			}
			if transition == "promotion" {
				server.SetReceiveClassifier(func([32]byte) ReceiveClass { return ReceiveReserved })
			} else {
				server.SetReservedOnly(false)
				server.SetReceiveClassifier(nil)
			}
			close(release)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("pending policy check did not finish")
			}
			if out, err := c.Query(ctx, []byte("after"), 64); err != nil || string(out) != "after" {
				t.Fatalf("stale decision closed the peer: %q, %v", out, err)
			}
		})
	}
}
