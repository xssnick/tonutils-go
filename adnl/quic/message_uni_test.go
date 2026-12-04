package quic

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"testing"
	"time"
)

func TestDirectionalMessageStreams(t *testing.T) {
	for _, tc := range []struct {
		name string
		uni  bool
	}{{"one-way only", true}, {"legacy bidirectional only", false}} {
		t.Run(tc.name, func(t *testing.T) {
			key := mustKey(t)
			received := make(chan string, 1)
			addr, _ := startServerWithConfig(t, Handler{
				OnQuery:   func(_ context.Context, _ ed25519.PublicKey, data []byte) ([]byte, error) { return data, nil },
				OnMessage: func(ctx context.Context, peer ed25519.PublicKey, data []byte) { received <- string(data) },
			}, func(server *Server) {
				if tc.uni {
					server.limits.MessageUniStreams = true
					server.quicConf = defaultQUICConfig(server.limits)
					server.quicConf.MaxIncomingStreams = -1
				}
			}, key)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			limits := DefaultLimits()
			limits.MessageUniStreams = true
			client, err := DialWithLimits(ctx, addr, mustKey(t), key.Public().(ed25519.PublicKey), limits)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			if err := client.SendMessageParts(ctx, []byte("prefix"), []byte("body")); err != nil {
				t.Fatal(err)
			}
			select {
			case data := <-received:
				if data != "prefixbody" {
					t.Fatalf("message %q", data)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestDirectionalAdmissionSharesOneHandlerSlot(t *testing.T) {
	key := mustKey(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	addr, _ := startServerWithConfig(t, Handler{
		OnMessage: func(ctx context.Context, peer ed25519.PublicKey, data []byte) {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		},
		OnQuery: func(ctx context.Context, peer ed25519.PublicKey, data []byte) ([]byte, error) { return data, nil },
	}, func(s *Server) {
		s.limits.MessageUniStreams = true
		s.limits.MaxConcurrentIncomingStreamsPerConnection = 1
		s.quicConf = defaultQUICConfig(s.limits)
	}, key)
	limits := DefaultLimits()
	limits.MessageUniStreams = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := DialWithLimits(ctx, addr, mustKey(t), key.Public().(ed25519.PublicKey), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err = client.SendMessage(ctx, []byte{1}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	result := make(chan error, 1)
	go func() {
		got, err := client.Query(ctx, []byte("query"), 100)
		if err == nil && !bytes.Equal(got, []byte("query")) {
			t.Errorf("answer %q", got)
		}
		result <- err
	}()
	close(release)
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
