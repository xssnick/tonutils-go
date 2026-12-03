package quic

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	quicgo "github.com/xssnick/quic-go-ton"
)

func TestStreamChurnCreditRefills(t *testing.T) {
	var credit rateLimitState
	now := time.Unix(100, 0)
	for i := 0; i < 64; i++ {
		if !credit.take(now, streamChurnBurst, streamChurnPeriod) {
			t.Fatalf("initial credit %d was refused", i+1)
		}
	}
	if credit.take(now, streamChurnBurst, streamChurnPeriod) || credit.take(now.Add(time.Second/64-1), streamChurnBurst, streamChurnPeriod) {
		t.Fatal("credit granted before the refill interval")
	}
	if !credit.take(now.Add(time.Second/64), streamChurnBurst, streamChurnPeriod) {
		t.Fatal("one credit did not refill")
	}
	now = now.Add(2 * time.Second)
	for i := 0; i < 64; i++ {
		if !credit.take(now, streamChurnBurst, streamChurnPeriod) {
			t.Fatalf("idle credit %d was refused", i+1)
		}
	}
	if credit.take(now, streamChurnBurst, streamChurnPeriod) {
		t.Fatal("idle time increased capacity beyond 64")
	}
}

func TestStreamChurnObservesOnlyUndeliveredOrdinaryInboundReset(t *testing.T) {
	for _, direction := range []string{"bidi", "uni"} {
		t.Run(direction, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			limits := DefaultLimits()
			limits.MessageUniStreams = true
			handler := Handler{OnQuery: func(_ context.Context, _ ed25519.PublicKey, body []byte) ([]byte, error) { return body, nil }}
			addr, server := startPhase1ReviewServer(t, handler, limits, mustKey(t))
			c, err := DialWithLimits(ctx, addr, mustKey(t), server.defaultID.PublicKey(), limits)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err := c.Query(ctx, []byte("connected"), 64); err != nil {
				t.Fatal(err)
			}
			guard := server.receive
			guard.inbound.mu.Lock()
			var inbound *quicgo.Conn
			// Start with spent credit to cover the verdict using a single canceled
			// stream. Capacity and refill are tested with a synthetic clock above.
			spentUntil := time.Now().Add(time.Minute)
			for conn, peer := range guard.inbound.peers {
				inbound = conn
				peer.churn.readyAt = spentUntil
				guard.inbound.peers[conn] = peer
			}
			guard.inbound.mu.Unlock()
			if inbound == nil {
				t.Fatal("missing authenticated inbound connection")
			}
			remoteReset := &quicgo.StreamError{Remote: true}
			for _, readErr := range []error{nil, io.EOF, io.ErrUnexpectedEOF, context.Canceled, os.ErrDeadlineExceeded, errPayloadAdmissionFull, &quicgo.StreamError{Remote: false}} {
				guard.observeStreamReadError(inbound, readErr)
			}
			guard.observeStreamReadError(c.conn, remoteReset)
			server.SetReceiveClassifier(func([32]byte) ReceiveClass { return ReceiveReserved })
			guard.observeStreamReadError(inbound, remoteReset)
			server.SetReceiveClassifier(nil)
			if _, err := c.Query(ctx, []byte("clean FIN"), 64); err != nil {
				t.Fatal(err)
			}
			guard.inbound.mu.Lock()
			unchanged := guard.inbound.peers[inbound].churn.readyAt.Equal(spentUntil)
			guard.inbound.mu.Unlock()
			if !unchanged {
				t.Fatal("a clean FIN, local refusal, outbound or reserved event consumed credit")
			}

			accepted := make(chan struct{})
			var once sync.Once
			server.SetReceiveClassifier(func([32]byte) ReceiveClass {
				once.Do(func() { close(accepted) })
				return ReceiveOrdinary
			})
			var cancelStream func(quicgo.StreamErrorCode)
			var writer io.Writer
			if direction == "bidi" {
				st, err := c.conn.OpenStreamSync(ctx)
				if err != nil {
					t.Fatal(err)
				}
				writer, cancelStream = st, st.CancelWrite
			} else {
				st, err := c.conn.OpenUniStreamSync(ctx)
				if err != nil {
					t.Fatal(err)
				}
				writer, cancelStream = st, st.CancelWrite
			}
			if _, err := writer.Write([]byte{0}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-accepted:
			case <-ctx.Done():
				t.Fatal("stream was not admitted")
			}
			cancelStream(1)
			select {
			case <-c.conn.Context().Done():
			case <-ctx.Done():
				t.Fatal("peer did not receive the churn verdict")
			}
			var appErr *quicgo.ApplicationError
			if err := context.Cause(c.conn.Context()); !errors.As(err, &appErr) || appErr.ErrorCode != 429 {
				t.Fatalf("connection close = %v, want QUIC 429", err)
			}
			rates := server.connRateLimiter
			rates.mu.Lock()
			remaining := time.Until(rates.perIP[remoteIPKey(inbound.RemoteAddr())].discouragedUntil)
			rates.mu.Unlock()
			if remaining < 25*time.Second || remaining > 30*time.Second {
				t.Fatalf("churn source cooldown = %s, want 30s at the verdict", remaining)
			}
		})
	}
}
