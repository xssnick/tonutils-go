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

func TestGatewayDialBackoffDurationsAndBound(t *testing.T) {
	start := time.Unix(500, 0)
	now := start
	var b gatewayDialBackoff
	key := pathKey{peer: adnlID{11}}
	failure := errors.New("peer failed")
	for _, seconds := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
		b.fail(key, failure, now, 2)
		until := now.Add(time.Duration(seconds) * time.Second)
		if err := b.check(key, until.Add(-1)); err != failure {
			t.Fatalf("%ds window ended early: %v", seconds, err)
		}
		if err := b.check(key, until); err != nil {
			t.Fatalf("%ds window did not end: %v", seconds, err)
		}
		now = until
	}
	b.gc(now.Add(2 * maxDialBackoff))
	if len(b.entries) != 0 {
		t.Fatal("stale history retained")
	}
	now = now.Add(2 * maxDialBackoff)
	for i := range 3 {
		b.fail(pathKey{peer: adnlID{byte(i)}}, failure, now, 2)
	}
	if len(b.entries) != 2 || b.oldest.Len() != 2 || b.check(pathKey{}, now) != nil {
		t.Fatalf("bounded oldest-failure eviction = %+v", b.entries)
	}
}

func TestGatewayHandshakeErrorClassification(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, quicgo.ErrTransportClosed, quicgo.ErrServerClosed} {
		if err := gatewayHandshakeError(t.Context(), "endpoint", cause); errors.Is(err, ErrHandshakeFailed) || !errors.Is(err, cause) {
			t.Fatalf("local failure classified as a wire handshake: %v", err)
		}
	}
	cause := &quicgo.HandshakeTimeoutError{}
	if err := gatewayHandshakeError(t.Context(), "endpoint", cause); !errors.Is(err, ErrHandshakeFailed) || !errors.Is(err, cause) {
		t.Fatalf("lost wire handshake timeout: %v", err)
	}
	if err := gatewayHandshakeError(ctx, "endpoint", cause); errors.Is(err, ErrHandshakeFailed) || !errors.Is(err, context.Canceled) || !errors.Is(err, cause) {
		t.Fatal("caller cancellation armed a retry window")
	}
}

func TestGatewayWireHandshakesClearOverlappingDialBackoff(t *testing.T) {
	g, err := NewGateway(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	gAddr := startGateway(t, g)
	remoteKey := mustKey(t)
	right, err := NewGateway(remoteKey)
	if err != nil {
		t.Fatal(err)
	}
	rightAddr := startGateway(t, right)
	other, err := NewGateway(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	wrongAddr := startGateway(t, other)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	attached := make(chan *Peer, 4)
	g.SetInboundHandshakeHandler(func(p *Peer) { attached <- p })

	_, err = g.Dial(ctx, g.PublicKey(), right.PublicKey(), wrongAddr)
	if !errors.Is(err, ErrHandshakeFailed) {
		t.Fatalf("wrong server key/SNI: %v", err)
	}
	next := func(context.Context) (string, error) { t.Error("retried during cooldown"); return wrongAddr, nil }
	if _, err = g.DialResolved(ctx, g.PublicKey(), right.PublicKey(), next); !errors.Is(err, ErrHandshakeFailed) {
		t.Fatalf("lost cached handshake failure: %v", err)
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if _, err = g.DialResolved(canceled, g.PublicKey(), right.PublicKey(), next); !errors.Is(err, context.Canceled) || errors.Is(err, ErrHandshakeFailed) {
		t.Fatalf("canceled request observed cached handshake error: %v", err)
	}

	dialInbound := func() *Client {
		t.Helper()
		client, err := Dial(ctx, gAddr, remoteKey, g.PublicKey())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	waitAttached := func() *Peer {
		t.Helper()
		select {
		case p := <-attached:
			return p
		case <-ctx.Done():
			t.Fatal("inbound handshake callback was not delivered")
			return nil
		}
	}
	pausing := make(chan struct{})
	handlerEntered := make(chan struct{}, 1)
	g.SetConnectionHandler(func(*Peer) error {
		handlerEntered <- struct{}{}
		select {
		case <-pausing:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	firstWire := dialInbound()
	first := waitAttached()
	select {
	case <-handlerEntered:
	case <-ctx.Done():
		t.Fatal("path handler did not start")
	}
	dialInbound()
	second := waitAttached()
	if first != second {
		t.Fatal("replacement handshake did not attach to the existing path")
	}
	select {
	case <-firstWire.conn.Context().Done():
	case <-ctx.Done():
		t.Fatal("replaced inbound connection stayed open")
	}
	close(pausing)
	if _, err = g.Dial(ctx, g.PublicKey(), right.PublicKey(), rightAddr); err != nil {
		t.Fatalf("inbound handshake did not clear old cooldown: %v", err)
	}

	generation, err := g.checkDialBackoff(second)
	if err != nil {
		t.Fatal(err)
	}
	dialInbound()
	if p := waitAttached(); p != second {
		t.Fatal("unexpected logical path")
	}
	g.recordDialFailure(second, generation, ErrHandshakeFailed)
	if _, err := g.checkDialBackoff(second); err != nil {
		t.Fatalf("superseded failure restored cooldown: %v", err)
	}
}

func TestExternalAndPreHandshakeGatewayFailures(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	key := mustKey(t)
	expected := mustKey(t).Public().(ed25519.PublicKey)
	limits := DefaultLimits()
	limits.ExternalDialBackoff = true
	g, err := NewGatewayWithLimits(limits, key)
	if err != nil {
		t.Fatal(err)
	}
	startGateway(t, g)
	other, err := NewGateway(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	addr := startGateway(t, other)
	var attempts atomic.Int32
	resolve := func(context.Context) (string, error) { attempts.Add(1); return addr, nil }
	for range 2 {
		_, err = g.DialResolved(ctx, g.PublicKey(), expected, resolve)
		if !errors.Is(err, ErrHandshakeFailed) {
			t.Fatalf("external mode lost actual handshake failure: %v", err)
		}
	}
	if attempts.Load() != 2 {
		t.Fatal("external mode installed an extra cooldown")
	}

	g, err = NewGateway(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	missing := errors.New("missing resolution")
	if _, err := g.DialResolved(ctx, g.PublicKey(), expected, func(context.Context) (string, error) { return "", missing }); !errors.Is(err, missing) || errors.Is(err, ErrHandshakeFailed) {
		t.Fatalf("resolver error: %v", err)
	}
	if _, err := g.Dial(ctx, g.PublicKey(), expected, "bad address"); err == nil || errors.Is(err, ErrHandshakeFailed) {
		t.Fatalf("malformed endpoint: %v", err)
	}
	short, stop := context.WithTimeout(ctx, 40*time.Millisecond)
	defer stop()
	if _, err := g.Dial(short, g.PublicKey(), expected, "127.0.0.1:1"); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrHandshakeFailed) {
		t.Fatalf("explicit dial deadline: %v", err)
	}
	if len(g.backoff.entries) != 0 {
		t.Fatal("pre-handshake failures armed path cooldowns")
	}
}
