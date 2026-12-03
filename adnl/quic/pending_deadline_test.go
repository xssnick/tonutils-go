package quic

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"testing"
	"time"
)

func TestPendingDeadlinesPinAuthenticatedClass(t *testing.T) {
	limits := DefaultLimits()
	admission := newReceiveAdmission(limits)
	peer := [32]byte{17}
	connection := newReceiveConnection(limits, admission, peer)
	global := newStreamAdmission(1, 4096)
	check := func(slots *streamAdmission, want time.Duration) *streamAdmissionLease {
		t.Helper()
		begin := time.Now()
		lease := connection.lease(slots)
		if lease.pendingUntil.Before(begin.Add(want)) || lease.pendingUntil.After(time.Now().Add(want)) {
			t.Fatalf("pending deadline %s, want %v", lease.pendingUntil, want)
		}
		return lease
	}
	ordinary := check(global, 10*time.Second)
	pinned := ordinary.pendingUntil
	admission.setClassifier(func(key [32]byte) ReceiveClass {
		if key != peer {
			t.Fatalf("unexpected peer %x", key)
		}
		return ReceiveReserved
	})
	check(global, 300*time.Second)
	if ordinary.pendingUntil != pinned {
		t.Fatalf("previously admitted ordinary deadline changed")
	}
	admission.setClassifier(nil)
	check(nil, 300*time.Second)
}

func TestPendingDeadlineIncludesAdmissionAndReassembly(t *testing.T) {
	limits := DefaultLimits()
	limits.StreamTotalTimeout = 250 * time.Millisecond
	limits.StreamReadTimeout = 5 * time.Second
	limits.MaxConcurrentIncomingStreamsPerConnection = 1
	admission := newReceiveAdmission(limits)
	connection := newReceiveConnection(limits, admission, [32]byte{})
	global := newStreamAdmission(1, 4096)
	lease := connection.acquireStream(context.Background(), global, limits)

	if next := connection.acquireStream(context.Background(), global, limits); next != nil {
		t.Fatal("pending stream acquired an occupied slot")
	}
	connection.connection.releaseSlot()
	lease.release()
	lease = connection.acquireStream(context.Background(), global, limits)
	defer connection.connection.releaseSlot()
	defer lease.release()

	reader, writer := net.Pipe()
	defer reader.Close()
	defer writer.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		var partial [5]byte
		binary.LittleEndian.PutUint32(partial[:], idQuicQuery)
		partial[4] = 12
		_, _ = writer.Write(partial[:])
	}()
	_, _, err := readIncomingBoxedObject(reader, limits.MaxObjectSize, limits, lease)
	_ = writer.Close()
	<-done
	if !errors.Is(err, os.ErrDeadlineExceeded) || time.Now().Before(lease.pendingUntil) {
		t.Fatalf("stalled receive: %v, remaining %s", err, time.Until(lease.pendingUntil))
	}
}

func TestQueryCallerDeadlineOverridesLocalPendingDefault(t *testing.T) {
	limits := DefaultLimits()
	limits.StreamTotalTimeout = 80 * time.Millisecond
	addr, server := startPhase1ReviewServer(t, Handler{
		OnQuery: func(ctx context.Context, _ ed25519.PublicKey, data []byte) ([]byte, error) {
			select {
			case <-time.After(250 * time.Millisecond):
				return data, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}, DefaultLimits(), mustKey(t))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := DialWithLimits(ctx, addr, mustKey(t), server.defaultID.PublicKey(), limits)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	if _, err := client.Query(context.Background(), []byte("default"), 0); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("query without caller deadline: %v", err)
	}
	want := []byte("caller deadline")
	got, err := client.Query(ctx, want, 0)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("query with explicit caller deadline: %q, %v", got, err)
	}
}
