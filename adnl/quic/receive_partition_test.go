package quic

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	quicgo "github.com/xssnick/quic-go-ton"
)

// Replies and unsolicited streams must spend the same identity and connection
// budgets even when the receiving gateway initiated the QUIC connection.
func TestReceivePartitionCoversDialedStreamsAndQueryReplies(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxObjectSize = 4096
	limits.MaxBufferedIncomingBytes = 16 << 10
	limits.ReservedIncomingBytes = 8 << 10
	limits.MaxBufferedIncomingBytesPerConnection = 4096
	gateway, err := NewGatewayWithLimits(limits, mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gateway.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var queries atomic.Int32
	gateway.SetConnectionHandler(func(peer *Peer) error {
		peer.SetMessageHandler(func(ctx context.Context, _ []byte) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		peer.SetQueryHandler(func(_ context.Context, data []byte) ([]byte, error) {
			queries.Add(1)
			return data, nil
		})
		return nil
	})

	first, reverseFirst := receivePartitionRemote(t, ctx, gateway)
	second, reverseSecond := receivePartitionRemote(t, ctx, gateway)
	third, reverseThird := receivePartitionRemote(t, ctx, gateway)
	committee, _ := receivePartitionRemote(t, ctx, gateway)
	committeeKey := [32]byte(committee.PeerKey())
	gateway.SetReceiveClassifier(func(key [32]byte) ReceiveClass {
		if key == committeeKey {
			return ReceiveReserved
		}
		return ReceiveOrdinary
	})

	hold := func(peer *Peer) {
		t.Helper()
		for range 2 {
			if err := peer.SendMessage(ctx, make([]byte, 2048)); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("dialed connection did not deliver unsolicited messages")
			}
		}
	}
	query := func(peer *Peer) error {
		t.Helper()
		answer, err := peer.Query(ctx, []byte("answer"), 0)
		if err == nil && !bytes.Equal(answer, []byte("answer")) {
			t.Fatalf("query returned %q", answer)
		}
		return err
	}

	hold(reverseFirst)
	if got := gateway.receive.ordinary.reservedPayloadBytes(); got != 4096 {
		t.Fatalf("dialed messages charged %d ordinary bytes, want 4096", got)
	}
	if err = query(first); !errors.Is(err, errPayloadAdmissionFull) {
		t.Errorf("reply bypassed the connection budget shared with messages: %v", err)
	}
	if err = query(second); err != nil {
		t.Fatalf("another connection lost remaining ordinary capacity: %v", err)
	}

	hold(reverseSecond)
	if got := gateway.receive.ordinary.reservedPayloadBytes(); got != 8192 {
		t.Fatalf("dialed messages charged %d ordinary bytes, want 8192", got)
	}
	if err = query(third); !errors.Is(err, errPayloadAdmissionFull) {
		t.Errorf("reply bypassed the exhausted ordinary pool: %v", err)
	}
	if _, err = reverseThird.Query(ctx, []byte("reverse"), 0); err == nil {
		t.Fatal("unsolicited dialed-path query bypassed the exhausted ordinary pool")
	}
	if queries.Load() != 0 {
		t.Fatal("ordinary request reached its handler without receive admission")
	}
	if err = query(committee); err != nil {
		t.Fatalf("ordinary traffic consumed reserved reply capacity: %v", err)
	}
	if got := gateway.receive.reserved.reservedPayloadBytes(); got != 0 {
		t.Fatalf("completed committee reply retained %d bytes", got)
	}

	unblock()
	waitPhase1ReviewCondition(t, time.Second, "ordinary message leases released", func() bool {
		return gateway.receive.ordinary.reservedPayloadBytes() == 0
	})
	for _, peer := range []*Peer{first, second, third} {
		if err = query(peer); err != nil {
			t.Fatalf("refused reply leaked admission capacity: %v", err)
		}
		if got := peer.outboundClient().receive.connection.reservedPayloadBytes(); got != 0 {
			t.Fatalf("released connection retained %d bytes", got)
		}
	}
	if _, err = reverseThird.Query(ctx, []byte("reverse"), 0); err != nil {
		t.Fatalf("refused unsolicited stream leaked admission capacity: %v", err)
	}
}

func receivePartitionRemote(t *testing.T, ctx context.Context, gateway *Gateway) (*Peer, *Peer) {
	t.Helper()
	remote, err := NewGateway(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan *Peer, 1)
	remote.SetConnectionHandler(func(peer *Peer) error {
		peer.SetQueryHandler(func(_ context.Context, data []byte) ([]byte, error) {
			return data, nil
		})
		accepted <- peer
		return nil
	})
	address := startGateway(t, remote)
	peer, err := gateway.DialDefault(ctx, remote.PublicKey(), address)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case reverse := <-accepted:
		return peer, reverse
	case <-ctx.Done():
		t.Fatal("remote did not authenticate the dialed connection")
		return nil, nil
	}
}

// A declared answer consumes capacity while it is still incomplete. Both local
// cancellation and a remote truncated answer must return that capacity.
func TestReceivePartitionReleasesIncompleteQueryReplies(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		name := "truncated"
		if canceled {
			name = "canceled"
		}
		t.Run(name, func(t *testing.T) {
			limits := DefaultLimits()
			limits.MaxObjectSize = 4096
			limits.MaxBufferedIncomingBytes = 16 << 10
			limits.ReservedIncomingBytes = 8 << 10
			limits.MaxBufferedIncomingBytesPerConnection = 4096
			gateway, err := NewGatewayWithLimits(limits, mustKey(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = gateway.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			remote, err := NewServer(Handler{OnQuery: func(context.Context, ed25519.PublicKey, []byte) ([]byte, error) {
				return nil, nil
			}}, mustKey(t))
			if err != nil {
				t.Fatal(err)
			}
			listener, err := quicgo.ListenAddr("127.0.0.1:0", remote.buildTLSConfig(), defaultQUICConfig(DefaultLimits()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			peer, err := gateway.DialDefault(ctx, remote.defaultID.PublicKey(), listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			connection, err := listener.Accept(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = connection.CloseWithError(0, "test complete") })

			queryCtx, cancelQuery := context.WithCancel(ctx)
			defer cancelQuery()
			result := make(chan error, 1)
			go func() {
				_, err := peer.Query(queryCtx, []byte("partial answer"), 0)
				result <- err
			}()
			stream, err := connection.AcceptStream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.CancelRead(0)
			defer stream.CancelWrite(0)
			if _, _, err = readBoxedObject(stream, limits.MaxObjectSize); err != nil {
				t.Fatal(err)
			}
			header, size, _, _, err := boxedObjectHeader(idQuicAnswer, 2048)
			if err != nil {
				t.Fatal(err)
			}
			if err = writeFull(stream, append(header[:size], 1)); err != nil {
				t.Fatal(err)
			}
			waitPhase1ReviewCondition(t, time.Second, "partial answer charged", func() bool {
				return gateway.receive.ordinary.reservedPayloadBytes() == 2048
			})
			if got := peer.outboundClient().receive.connection.reservedPayloadBytes(); got != 2048 {
				t.Fatalf("partial reply did not charge its connection: %d", got)
			}
			if canceled {
				cancelQuery()
			} else if err = stream.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err = <-result:
				want := io.ErrUnexpectedEOF
				if canceled {
					want = context.Canceled
				}
				if !errors.Is(err, want) {
					t.Fatalf("incomplete reply returned %v, want %v", err, want)
				}
			case <-ctx.Done():
				t.Fatal("incomplete reply did not terminate")
			}
			if got := gateway.receive.ordinary.reservedPayloadBytes(); got != 0 {
				t.Fatalf("incomplete reply retained %d ordinary bytes", got)
			}
			if got := peer.outboundClient().receive.connection.reservedPayloadBytes(); got != 0 {
				t.Fatalf("incomplete reply retained %d connection bytes", got)
			}
		})
	}
}
