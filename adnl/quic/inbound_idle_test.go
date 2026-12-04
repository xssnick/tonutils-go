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

func TestOrdinaryInboundApplicationInactivity(t *testing.T) {
	limits := DefaultLimits()
	if limits.OrdinaryInactivityTimeout != 120*time.Second {
		t.Fatalf("default application inactivity = %s", limits.OrdinaryInactivityTimeout)
	}
	limits.OrdinaryInactivityTimeout = 200 * time.Millisecond
	started := make(chan struct{})
	release := make(chan struct{})
	handler := Handler{OnQuery: func(ctx context.Context, _ ed25519.PublicKey, body []byte) ([]byte, error) {
		if string(body) == "hold" {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return body, nil
	}}
	addr, server := startPhase1ReviewServer(t, handler, limits, mustKey(t))
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	dial := func(key ed25519.PrivateKey) *Client {
		t.Helper()
		client, err := Dial(ctx, addr, key, server.defaultID.PublicKey())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	expectIdle := func(client *Client) {
		t.Helper()
		select {
		case <-client.conn.Context().Done():
		case <-ctx.Done():
			t.Fatal("ordinary inbound application inactivity did not close the connection")
		}
		var appErr *quicgo.ApplicationError
		if cause := context.Cause(client.conn.Context()); !errors.As(cause, &appErr) || appErr.ErrorCode != 200 {
			t.Fatalf("inactivity close = %v, want QUIC 200", cause)
		}
	}
	query := func(client *Client) {
		t.Helper()
		answer, err := client.Query(ctx, []byte("still connected"), 0)
		if err != nil || string(answer) != "still connected" {
			t.Fatalf("query = %q, %v", answer, err)
		}
	}
	trustedKey := mustKey(t)
	trustedPublic := [32]byte(trustedKey.Public().(ed25519.PublicKey))
	var trust atomic.Bool
	trust.Store(true)
	server.SetReceiveClassifier(func(peer [32]byte) ReceiveClass {
		if peer == trustedPublic && trust.Load() {
			return ReceiveReserved
		}
		return ReceiveOrdinary
	})
	trusted := dial(trustedKey)
	busy := dial(mustKey(t))
	answer := make(chan error, 1)
	go func() {
		_, err := busy.Query(ctx, []byte("hold"), 0)
		answer <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("handler did not start")
	}
	reading := dial(mustKey(t))
	partial := openPhase1ReviewPartialQuery(t, ctx, reading, 32<<10)
	idleKey := mustKey(t)
	expectIdle(dial(idleKey))
	query(trusted)
	query(reading)
	partial.CancelWrite(1)
	partial.CancelRead(1)
	retired := time.Now()
	close(release)
	if err := <-answer; err != nil {
		t.Fatalf("handler was reaped while active: %v", err)
	}
	expectIdle(busy)
	if time.Since(retired) < limits.OrdinaryInactivityTimeout {
		t.Fatal("a completed handler did not receive its full idle interval")
	}
	trust.Store(false)
	expectIdle(trusted)
	// A clean 200 adds no source-IP discouragement. Two consecutive connections
	// from the same loopback address can immediately send a query.
	query(dial(idleKey))
	query(dial(idleKey))
}

func TestOutboundPathBypassesOrdinaryInactivity(t *testing.T) {
	limits := DefaultLimits()
	limits.OrdinaryInactivityTimeout = 80 * time.Millisecond
	local, err := NewGatewayWithLimits(limits, mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	limits.OrdinaryInactivityTimeout = 0
	remote, err := NewGatewayWithLimits(limits, mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	startGateway(t, local)
	addr := startGateway(t, remote)
	remote.SetConnectionHandler(func(peer *Peer) error {
		peer.SetQueryHandler(func(_ context.Context, body []byte) ([]byte, error) { return body, nil })
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	path, err := local.Dial(ctx, local.PublicKey(), remote.PublicKey(), addr)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	answer, err := path.QueryOutbound(ctx, []byte("outbound"), 0)
	if err != nil || string(answer) != "outbound" {
		t.Fatalf("outbound path closed through ordinary-inactivity timer: %q, %v", answer, err)
	}
}

func TestPendingLocalAnswerKeepsInboundConnectionActive(t *testing.T) {
	// On a legacy bidirectional path, the accepting gateway can issue its own
	// query. It has no admitted inbound application stream while waiting.
	limits := DefaultLimits()
	limits.OrdinaryInactivityTimeout = 100 * time.Millisecond
	listener, err := NewGatewayWithLimits(limits, mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	dialer, err := NewGateway(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	addr := startGateway(t, listener)
	startGateway(t, dialer)
	accepted := make(chan *Peer, 1)
	listener.SetConnectionHandler(func(peer *Peer) error { accepted <- peer; return nil })
	dialer.SetConnectionHandler(func(peer *Peer) error {
		peer.SetQueryHandler(func(ctx context.Context, body []byte) ([]byte, error) {
			select {
			case <-time.After(300 * time.Millisecond):
				return body, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if _, err := dialer.Dial(ctx, dialer.PublicKey(), listener.PublicKey(), addr); err != nil {
		t.Fatal(err)
	}
	select {
	case peer := <-accepted:
		answer, err := peer.Query(ctx, []byte("waiting for local query answer"), 0)
		if err != nil || string(answer) != "waiting for local query answer" {
			t.Fatalf("pending answer interrupted by idle close: %q, %v", answer, err)
		}
	case <-ctx.Done():
		t.Fatal("inbound gateway path was not registered")
	}
}
