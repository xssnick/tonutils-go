package quic

import (
	"context"
	"crypto/ed25519"
	"testing"
	"time"
)

func TestReservedStreamsDoNotWaitForOrdinarySlots(t *testing.T) {
	const burst = 4
	limits := DefaultLimits()
	limits.MaxConcurrentIncomingStreams = burst
	limits.MaxConcurrentIncomingStreamsPerConnection = burst
	limits.GuaranteedStreamsPerConnection = 1

	entered := make(chan struct{}, burst)
	release := make(chan struct{})
	addr, server := startPhase1ReviewServer(t, Handler{
		OnQuery: func(ctx context.Context, _ ed25519.PublicKey, body []byte) ([]byte, error) {
			entered <- struct{}{}
			select {
			case <-release:
				return body, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}, limits, mustKey(t))
	reservedKey := mustKey(t)
	reservedPublic := [32]byte(reservedKey.Public().(ed25519.PublicKey))
	server.SetReceiveClassifier(func(key [32]byte) ReceiveClass {
		if key == reservedPublic {
			return ReceiveReserved
		}
		return ReceiveOrdinary
	})
	for range burst {
		if !server.admission.tryAcquireSlot() {
			t.Fatal("ordinary slot pool is smaller than configured")
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, addr, reservedKey, server.defaultID.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	answers := make(chan error, burst)
	for range burst {
		go func() {
			_, err := client.Query(ctx, []byte("vote"), 64)
			answers <- err
		}()
	}
	for i := range burst {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatalf("only %d of %d reserved queries ran beside a full ordinary pool", i, burst)
		}
	}
	close(release)
	for range burst {
		if err := <-answers; err != nil {
			t.Fatal(err)
		}
	}
}

func TestStreamSlotReturnsToItsPoolAfterReclassification(t *testing.T) {
	limits := DefaultLimits()
	limits.GuaranteedStreamsPerConnection = 1
	admission := newReceiveAdmission(limits)
	ordinary := newStreamAdmission(limits.MaxConcurrentIncomingStreams, limits.MaxBufferedIncomingBytes)
	connection := newReceiveConnection(limits, admission, [32]byte{1})

	first := connection.acquireStream(t.Context(), ordinary, limits)
	second := connection.acquireStream(t.Context(), ordinary, limits)
	admission.setClassifier(func([32]byte) ReceiveClass { return ReceiveReserved })
	third := connection.acquireStream(t.Context(), ordinary, limits)
	if ordinary.activeStreams() != 1 || admission.reservedSlots.activeStreams() != 1 {
		t.Fatalf("slots taken: %d ordinary, %d reserved, want 1 and 1", ordinary.activeStreams(), admission.reservedSlots.activeStreams())
	}

	admission.setClassifier(nil)
	for _, lease := range []*streamAdmissionLease{first, second, third} {
		lease.release()
	}
	if ordinary.activeStreams() != 0 || admission.reservedSlots.activeStreams() != 0 {
		t.Fatalf("slots left: %d ordinary, %d reserved", ordinary.activeStreams(), admission.reservedSlots.activeStreams())
	}
}
