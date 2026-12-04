package quic

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestReassemblyPressureExcludesDispatchedWorkAndReservedPeers(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxBufferedIncomingBytes = 4000
	limits.ReservedIncomingBytes = 2000
	limits.MaxBufferedIncomingBytesPerConnection = 2000
	a := newReceiveAdmission(limits)
	m := &a.memory
	m.sweeping.Store(true)
	slots := newStreamAdmission(10, 4000)
	var closed []byte
	newPeer := func(id byte, size int64) *streamAdmissionLease {
		c := newReceiveConnection(limits, a, [32]byte{id})
		c.closeForPressure = func() { c.buffer.close(); closed = append(closed, id) }
		c.trackInboundMemory()
		l := c.lease(slots)
		if err := l.chargeBytes(size); err != nil {
			t.Fatal(err)
		}
		return l
	}
	reserved := ReceiveClassifier(func(peer [32]byte) ReceiveClass {
		if peer[0] == 4 {
			return ReceiveReserved
		}
		return ReceiveOrdinary
	})
	a.classifier.Store(&reserved)
	handler := newPeer(1, 60)
	if !handler.dispatch() {
		t.Fatal("handler admission failed")
	}
	first := newPeer(2, 950)
	second := newPeer(3, 950)
	trusted := newPeer(4, 1800)

	m.sweep()
	if !bytes.Equal(closed, []byte{3}) {
		t.Fatalf("eviction order = %v", closed)
	}
	if got := m.ordinary.reassembly.Load(); got != 950 {
		t.Fatalf("ordinary pending = %d", got)
	}
	if got := m.reserved.reassembly.Load(); got != 1800 {
		t.Fatalf("reserved pending = %d", got)
	}
	if !first.dispatch() || second.dispatch() {
		t.Fatal("pending dispatch ignored connection state")
	}
	handler.peer.buffer.close()
	if got := m.ordinary.inflight.Load(); got != 2*inboundHandlerOverhead+1010 {
		t.Fatalf("closing connection released posted handler work: %d", got)
	}
	if a.ordinary.reservedPayloadBytes() != 1960 {
		t.Fatalf("shared physical quota released while leases were live")
	}
	second.release()
	first.release()
	trusted.release()
	handler.finishWork()
	handler.release()
	if m.ordinary.reassembly.Load() != 0 || m.reserved.reassembly.Load() != 0 || m.ordinary.inflight.Load() != 0 || a.ordinary.reservedPayloadBytes() != 0 {
		t.Fatal("memory leaked after final releases")
	}
}

func TestInflightCapChargesEmptyWorkAndKeepsExistingPayloadQuota(t *testing.T) {
	l := DefaultLimits()
	l.Inflight = InflightLimits{OrdinaryBytes: inboundHandlerOverhead, ReservedBytes: 2 * inboundHandlerOverhead}
	a := newReceiveAdmission(l)
	slots := newStreamAdmission(8, 2000)
	c := newReceiveConnection(l, a, [32]byte{1})
	c.trackInboundMemory()
	first := c.lease(slots)
	second := c.lease(slots)
	if !first.dispatch() || second.dispatch() {
		t.Fatal("an empty handler failed to spend its overhead")
	}
	if err := second.chargeBytes(1); err != nil {
		t.Fatal(err)
	}
	if got := slots.reservedPayloadBytes(); got != 1 {
		t.Fatalf("legacy quota charges = %d, want 1 payload byte", got)
	}
	first.finishWork()
	if second.dispatch() {
		t.Fatal("overhead plus one payload byte exceeded ordinary in-flight cap")
	}
	if a.memory.ordinary.reassembly.Load() != 1 {
		t.Fatal("refused dispatch lost pending charge")
	}
	first.release()
	second.release()
}

func TestReassemblySweepChecksCurrentTrust(t *testing.T) {
	l := DefaultLimits()
	l.MaxBufferedIncomingBytes = 1000
	l.MaxBufferedIncomingBytesPerConnection = 1000
	a := newReceiveAdmission(l)
	a.memory.sweeping.Store(true)
	c := newReceiveConnection(l, a, [32]byte{1})
	c.closeForPressure = func() { t.Fatal("evicted a promoted peer") }
	c.trackInboundMemory()
	lease := c.lease(newStreamAdmission(1, 1000))
	if err := lease.chargeBytes(950); err != nil {
		t.Fatal(err)
	}
	reserved := ReceiveClassifier(func([32]byte) ReceiveClass { return ReceiveReserved })
	a.classifier.Store(&reserved)
	a.memory.sweep()
	if a.memory.ordinary.reassembly.Load() != 0 || a.memory.reserved.reassembly.Load() != 950 {
		t.Fatal("promotion lost or retained ordinary reassembly bytes")
	}
	lease.release()
}

func TestInboundHandlerWorkSurvivesTransportClose(t *testing.T) {
	l := DefaultLimits()
	entered, unblock := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(unblock) })
	defer finish()
	addr, server := startPhase1ReviewServer(t, Handler{OnQuery: func(_ context.Context, _ ed25519.PublicKey, data []byte) ([]byte, error) {
		close(entered)
		<-unblock
		return data, nil
	}}, l, mustKey(t))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, addr, mustKey(t), server.defaultID.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	done := make(chan error, 1)
	go func() { _, err := client.Query(ctx, []byte("hello"), 0); done <- err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("handler did not start")
	}
	if err = client.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-done:
	case <-ctx.Done():
		t.Fatal("closed client did not finish query")
	}
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("client close result: %v", err)
	}
	m := &server.receive.memory.ordinary
	if m.reassembly.Load() != 0 || m.inflight.Load() != inboundHandlerOverhead+5 || server.admission.reservedPayloadBytes() != 5 {
		t.Fatal("closed connection discarded a live handler charge")
	}
	finish()
	waitPhase1ReviewCondition(t, time.Second, "handler returned its work charge", func() bool { return m.inflight.Load() == 0 && server.admission.reservedPayloadBytes() == 0 })
}
