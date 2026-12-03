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

func TestReceiveLeasePinsClassAndRollsBackRefusedCharges(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxObjectSize = 128
	limits.MaxBufferedIncomingBytes = 1024
	limits.MaxBufferedIncomingBytesPerConnection = 256
	limits.ReservedIncomingBytes = 512
	gateway, err := NewGatewayWithLimits(limits, mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()
	peer := [32]byte{1}
	connection := newReceiveConnection(limits, gateway.receive, peer)
	ordinary := connection.lease(gateway.admission)
	defer ordinary.release()
	if err = ordinary.chargeBytes(192); err != nil {
		t.Fatal(err)
	}
	gateway.SetReceiveClassifier(func(key [32]byte) ReceiveClass {
		if key == peer {
			return ReceiveReserved
		}
		return ReceiveOrdinary
	})
	reserved := connection.lease(nil)
	defer reserved.release()
	if reserved.byteAdmission != gateway.receive.reserved || ordinary.byteAdmission != gateway.receive.ordinary {
		t.Fatal("promotion changed an in-flight lease or missed the next lease")
	}
	if err = reserved.chargeBytes(128); !errors.Is(err, errPayloadAdmissionFull) {
		t.Fatalf("combined same-connection byte cap was bypassed: %v", err)
	}
	if gateway.receive.reserved.reservedPayloadBytes() != 0 || connection.connection.reservedPayloadBytes() != 192 {
		t.Fatal("per-connection refusal leaked a reserved-pool charge")
	}
	ordinary.release()
	if err = reserved.chargeBytes(256); err != nil {
		t.Fatal(err)
	}
	gateway.SetReceiveClassifier(nil)
	demoted := connection.lease(nil)
	defer demoted.release()
	if demoted.byteAdmission != gateway.receive.ordinary || reserved.byteAdmission != gateway.receive.reserved {
		t.Fatal("demotion did not preserve old leases and reclassify new leases")
	}
	if err = demoted.chargeBytes(1); !errors.Is(err, errPayloadAdmissionFull) {
		t.Fatalf("demotion reset the connection's byte usage: %v", err)
	}
	reserved.release()
	if err = demoted.chargeBytes(128); err != nil {
		t.Fatal(err)
	}
	demoted.release()
	if gateway.receive.ordinary.reservedPayloadBytes() != 0 || gateway.receive.reserved.reservedPayloadBytes() != 0 || connection.connection.reservedPayloadBytes() != 0 {
		t.Fatal("class change leaked a byte charge")
	}
}

func TestReceiveClassesCannotBorrowCapacity(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxObjectSize = 128
	limits.MaxBufferedIncomingBytes = 512
	limits.MaxBufferedIncomingBytesPerConnection = 512
	limits.ReservedIncomingBytes = 256
	gateway, err := NewGatewayWithLimits(limits, mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	defer gateway.Close()
	gateway.SetReceiveClassifier(func(peer [32]byte) ReceiveClass {
		if peer == [32]byte{1} {
			return ReceiveReserved
		}
		return ReceiveOrdinary
	})
	ordinary := newReceiveConnection(limits, gateway.receive, [32]byte{2}).lease(nil)
	reserved := newReceiveConnection(limits, gateway.receive, [32]byte{1}).lease(nil)
	defer ordinary.release()
	defer reserved.release()
	if err = ordinary.chargeBytes(256); err != nil {
		t.Fatal(err)
	}
	if err = ordinary.chargeBytes(1); !errors.Is(err, errPayloadAdmissionFull) {
		t.Fatalf("ordinary peer borrowed unused reserved capacity: %v", err)
	}
	if err = reserved.chargeBytes(256); err != nil {
		t.Fatalf("ordinary saturation consumed reserved capacity: %v", err)
	}
	if err = reserved.chargeBytes(1); !errors.Is(err, errPayloadAdmissionFull) {
		t.Fatalf("reserved peer exceeded its fixed capacity: %v", err)
	}
	ordinary.release()
	if err = reserved.chargeBytes(1); !errors.Is(err, errPayloadAdmissionFull) {
		t.Fatalf("reserved peer borrowed unused ordinary capacity: %v", err)
	}
}

type receiveUsage struct {
	ordinary int64
	reserved int64
}

func TestStandaloneServerReclassifiesExistingAuthenticatedConnection(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxObjectSize = 128
	limits.MaxBufferedIncomingBytes = 512
	limits.MaxBufferedIncomingBytesPerConnection = 256
	limits.ReservedIncomingBytes = 256
	usage := make(chan receiveUsage, 1)
	var server *Server
	handler := Handler{OnQuery: func(_ context.Context, _ ed25519.PublicKey, payload []byte) ([]byte, error) {
		usage <- receiveUsage{server.receive.ordinary.reservedPayloadBytes(), server.receive.reserved.reservedPayloadBytes()}
		return payload, nil
	}}
	addr, server := startPhase1ReviewServer(t, handler, limits, mustKey(t))
	key := mustKey(t)
	pub := [32]byte(key.Public().(ed25519.PublicKey))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Dial(ctx, addr, key, server.defaultID.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, reserved := range []bool{false, true, false} {
		if reserved {
			server.SetReceiveClassifier(func(peer [32]byte) ReceiveClass {
				if peer == pub {
					return ReceiveReserved
				}
				return ReceiveOrdinary
			})
		} else {
			server.SetReceiveClassifier(nil)
		}
		if answer, err := client.Query(ctx, []byte("data"), 128); err != nil || string(answer) != "data" {
			t.Fatalf("query after class change: %q %v", answer, err)
		}
		got := <-usage
		if reserved && (got.ordinary != 0 || got.reserved != 4) || !reserved && (got.ordinary != 4 || got.reserved != 0) {
			t.Fatalf("wrong class on existing authenticated connection: %+v, reserved=%v", got, reserved)
		}
		waitPhase1ReviewCondition(t, time.Second, "completed receive lease", func() bool {
			return server.receive.ordinary.reservedPayloadBytes() == 0 && server.receive.reserved.reservedPayloadBytes() == 0
		})
	}
}

func TestStreamAdmissionSlots(t *testing.T) {
	admission := newStreamAdmission(2, 1024)

	if !admission.tryAcquireSlot() || !admission.tryAcquireSlot() {
		t.Fatal("slots within the limit were refused")
	}
	if admission.tryAcquireSlot() {
		t.Fatal("slot beyond the limit was granted")
	}
	if got := admission.activeStreams(); got != 2 {
		t.Fatalf("activeStreams = %d, want 2", got)
	}

	admission.releaseSlot()
	if !admission.tryAcquireSlot() {
		t.Fatal("slot freed by release was not reusable")
	}
}

// The slot semaphore is a channel so a blocked acceptor is released in arrival
// order; sync.Cond.Signal would wake an arbitrary one and let a busy peer keep
// winning the slot.
func TestStreamAdmissionAcquireSlotBlocksUntilRelease(t *testing.T) {
	admission := newStreamAdmission(1, 1024)
	if !admission.tryAcquireSlot() {
		t.Fatal("first slot was refused")
	}

	done := make(chan struct{})
	acquired := make(chan bool, 1)
	go func() { acquired <- admission.acquireSlot(done, time.Now().Add(time.Minute)) }()

	select {
	case <-acquired:
		t.Fatal("acquireSlot returned while the limit was exhausted")
	case <-time.After(50 * time.Millisecond):
	}

	admission.releaseSlot()
	select {
	case ok := <-acquired:
		if !ok {
			t.Fatal("acquireSlot reported failure after a slot was freed")
		}
	case <-time.After(time.Second):
		t.Fatal("acquireSlot did not wake after release")
	}
}

func TestStreamAdmissionAcquireSlotUnblocksOnDone(t *testing.T) {
	admission := newStreamAdmission(1, 1024)
	if !admission.tryAcquireSlot() {
		t.Fatal("first slot was refused")
	}

	done := make(chan struct{})
	acquired := make(chan bool, 1)
	go func() { acquired <- admission.acquireSlot(done, time.Now().Add(time.Minute)) }()

	close(done)
	select {
	case ok := <-acquired:
		if ok {
			t.Fatal("acquireSlot granted a slot after done was closed")
		}
	case <-time.After(time.Second):
		t.Fatal("acquireSlot did not observe done")
	}
}

// Bytes are charged as they arrive, so a lease grows its charge across chunks
// and gives all of it back at once.
func TestStreamAdmissionChargeBytesAccumulates(t *testing.T) {
	global := newStreamAdmission(4, 300)
	connection := newStreamAdmission(4, 200)
	lease := streamAdmissionLease{admission: global, byteAdmission: global, connection: connection}

	for i := 0; i < 2; i++ {
		if err := lease.chargeBytes(100); err != nil {
			t.Fatalf("charge %d rejected: %v", i, err)
		}
	}
	if got := global.reservedPayloadBytes(); got != 200 {
		t.Fatalf("global charged = %d, want 200", got)
	}
	if got := connection.reservedPayloadBytes(); got != 200 {
		t.Fatalf("connection charged = %d, want 200", got)
	}

	// The per-connection budget is the tighter one and must reject first,
	// without leaving a partial charge behind on the global scope.
	if err := lease.chargeBytes(100); !errors.Is(err, errPayloadAdmissionFull) {
		t.Fatalf("charge past the per-connection budget = %v, want %v", err, errPayloadAdmissionFull)
	}
	if got := global.reservedPayloadBytes(); got != 200 {
		t.Fatalf("global charged after a rejected chunk = %d, want 200 (no leak)", got)
	}

	lease.release()
	if got := global.reservedPayloadBytes(); got != 0 {
		t.Fatalf("global charged after release = %d, want 0", got)
	}
	if got := connection.reservedPayloadBytes(); got != 0 {
		t.Fatalf("connection charged after release = %d, want 0", got)
	}
}

func TestStreamAdmissionReleaseIsIdempotent(t *testing.T) {
	global := newStreamAdmission(2, 1024)
	if !global.tryAcquireSlot() {
		t.Fatal("slot was refused")
	}
	lease := streamAdmissionLease{admission: global, byteAdmission: global, globalSlot: true}
	if err := lease.chargeBytes(64); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			lease.release()
		}()
	}
	close(start)
	wg.Wait()

	if got := global.reservedPayloadBytes(); got != 0 {
		t.Fatalf("charged after concurrent release = %d, want 0", got)
	}
	if got := global.activeStreams(); got != 0 {
		t.Fatalf("activeStreams after concurrent release = %d, want 0", got)
	}
	if err := lease.chargeBytes(1); !errors.Is(err, errStreamAdmissionReleased) {
		t.Fatalf("charge after release = %v, want %v", err, errStreamAdmissionReleased)
	}
}

// A peer that declares a huge payload and sends nothing must cost one chunk,
// not the declared length. This is the property that keeps a few silent peers
// from holding the whole byte budget and dropping everyone else's broadcasts.
func TestReadAdmittedPayloadChargesOnlyArrivedBytes(t *testing.T) {
	global := newStreamAdmission(4, 64<<20)
	lease := streamAdmissionLease{admission: global, byteAdmission: global}

	declared := 16 << 20
	if _, err := readAdmittedPayload(bytes.NewReader(make([]byte, 4)), declared, &lease); err == nil {
		t.Fatal("a truncated payload was accepted")
	}
	if got := global.reservedPayloadBytes(); got > payloadReadChunk {
		t.Fatalf("charged %d bytes for a peer that sent 4, want at most one chunk (%d)", got, payloadReadChunk)
	}

	lease.release()
	if got := global.reservedPayloadBytes(); got != 0 {
		t.Fatalf("charged after release = %d, want 0", got)
	}
}

func TestReadAdmittedPayloadReadsWholePayload(t *testing.T) {
	for _, size := range []int{
		1,
		payloadReadChunk - 1,
		payloadReadChunk,
		payloadReadChunk + 1,
		payloadCommitThreshold - 1,
		payloadCommitThreshold,
		payloadCommitThreshold + 1,
		4*payloadCommitThreshold + 7,
	} {
		want := make([]byte, size)
		for i := range want {
			want[i] = byte(i)
		}

		global := newStreamAdmission(4, 64<<20)
		lease := streamAdmissionLease{admission: global, byteAdmission: global}
		got, err := readAdmittedPayload(bytes.NewReader(want), size, &lease)
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("size %d: payload mismatch", size)
		}
		if charged := global.reservedPayloadBytes(); charged != int64(size) {
			t.Fatalf("size %d: charged %d, want %d", size, charged, size)
		}
	}
}

func TestReadAdmittedPayloadCommitRefusalStopsAtThreshold(t *testing.T) {
	data := make([]byte, 4*payloadCommitThreshold)
	reader := bytes.NewReader(data)
	admission := newStreamAdmission(1, payloadCommitThreshold)
	lease := streamAdmissionLease{admission: admission, byteAdmission: admission}

	payload, err := readAdmittedPayload(reader, len(data), &lease)
	if !errors.Is(err, errPayloadAdmissionFull) {
		t.Fatalf("read error = %v, want %v", err, errPayloadAdmissionFull)
	}
	if payload != nil {
		t.Fatalf("refused payload has %d bytes, want nil", len(payload))
	}
	if got := len(data) - reader.Len(); got != payloadCommitThreshold {
		t.Fatalf("bytes read before refusal = %d, want %d", got, payloadCommitThreshold)
	}
	if got := admission.reservedPayloadBytes(); got != payloadCommitThreshold {
		t.Fatalf("charged before refusal = %d, want %d", got, payloadCommitThreshold)
	}

	lease.release()
	if got := admission.reservedPayloadBytes(); got != 0 {
		t.Fatalf("charged after release = %d, want 0", got)
	}
}

// A stream the admission refuses must not allocate a payload buffer at all,
// otherwise the refusal itself becomes the amplification primitive.
func TestReadAdmittedPayloadRefusalDoesNotAllocate(t *testing.T) {
	admission := newStreamAdmission(1, 1)
	data := make([]byte, 4)

	allocs := testing.AllocsPerRun(100, func() {
		lease := streamAdmissionLease{admission: admission, byteAdmission: admission}
		payload, err := readAdmittedPayload(bytes.NewReader(data), 16<<20, &lease)
		if err == nil {
			t.Fatal("a payload over the byte budget was accepted")
		}
		if payload != nil {
			t.Fatalf("refused payload allocated %d bytes", len(payload))
		}
		lease.release()
	})
	// Only the bytes.Reader itself; no payload buffer.
	if allocs > 2 {
		t.Fatalf("refused stream allocated %v times, want at most 2", allocs)
	}
}
