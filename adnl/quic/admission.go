package quic

import (
	"errors"
	"sync/atomic"
	"time"
)

// ReceiveClass selects one of the disjoint buffered-payload budgets configured
// by Limits.ReservedIncomingBytes and, regardless of that setting, one of the
// disjoint inbound stream slot pools. Classes describe local resource policy only.
type ReceiveClass uint8

const (
	ReceiveOrdinary ReceiveClass = iota
	ReceiveReserved
)

// ReceiveClassifier selects a class using the TLS-authenticated remote key.
// It is called on send admission and for new receive streams and answers, including on
// existing connections. It must be concurrency safe and return promptly.
type ReceiveClassifier func(peer [32]byte) ReceiveClass

// PeerMTU returns the maximum size of an unsolicited boxed QUIC request or
// message from an authenticated Ed25519 key. Query replies retain their
// caller-specified answer limit. Zero disables incoming requests for that peer.
type PeerMTU func(peer [32]byte) int64

type receiveAdmission struct {
	closed          [4]atomic.Uint64
	inbound         inboundAccess
	memory          inboundMemory
	ordinary        *streamAdmission
	reserved        *streamAdmission
	reservedSlots   *streamAdmission
	classifier      atomic.Pointer[ReceiveClassifier]
	peerMTU         atomic.Pointer[PeerMTU]
	egress          egressAdmission
	ordinaryTimeout time.Duration
	reservedTimeout time.Duration
}

func newReceiveAdmission(limits Limits) *receiveAdmission {
	r := &receiveAdmission{
		reservedSlots:   newStreamAdmission(limits.MaxConcurrentIncomingStreams, 0),
		egress:          egressAdmission{limits: limits.Egress.withDefaults()},
		ordinaryTimeout: defaultOrdinaryPendingStreamTimeout, reservedTimeout: defaultReservedPendingStreamTimeout,
	}
	inflight := limits.Inflight.withDefaults()
	r.memory.ordinary.maxInflight = inflight.OrdinaryBytes
	r.memory.reserved.maxInflight = inflight.ReservedBytes
	r.memory.maxOrdinaryPending = limits.MaxBufferedIncomingBytes - limits.ReservedIncomingBytes
	if limits.StreamTotalTimeout > 0 {
		r.ordinaryTimeout, r.reservedTimeout = limits.StreamTotalTimeout, limits.StreamTotalTimeout
	}
	if limits.ReservedIncomingBytes > 0 {
		r.ordinary = newStreamAdmission(0, limits.MaxBufferedIncomingBytes-limits.ReservedIncomingBytes)
		r.reserved = newStreamAdmission(0, limits.ReservedIncomingBytes)
	}
	return r
}

// One connection scope is shared by peer-initiated streams and query replies.
// The budget class is sampled for each lease, never cached on the connection.
type receiveConnection struct {
	admission  *receiveAdmission
	connection *streamAdmission
	buffer     *inboundBuffer
	peer       [32]byte
	idle       *inboundIdle
	// Guarded by the shared egress admission lock.
	sending          int64
	pooled           bool
	egressClosed     bool
	egressOrder      uint64
	closeForPressure func()
}

func newReceiveConnection(limits Limits, admission *receiveAdmission, peer [32]byte) *receiveConnection {
	return &receiveConnection{
		admission:  admission,
		connection: newStreamAdmission(limits.MaxConcurrentIncomingStreamsPerConnection, limits.MaxBufferedIncomingBytesPerConnection),
		peer:       peer,
	}
}

func (c *receiveConnection) requestLimit(maximum int64) int64 {
	if classify := c.admission.peerMTU.Load(); classify != nil {
		return min(maximum, (*classify)(c.peer))
	}
	return maximum
}

func (c *receiveConnection) lease(slots *streamAdmission) *streamAdmissionLease {
	// nil slots identifies a locally dialed path or a locally opened query answer.
	reserved := false
	if classify := c.admission.classifier.Load(); classify != nil && (slots != nil || c.admission.reserved != nil) {
		reserved = (*classify)(c.peer) == ReceiveReserved
	}
	deadline := c.admission.reservedTimeout
	if slots != nil && !reserved {
		deadline = c.admission.ordinaryTimeout
	}
	bytes := slots
	if c.admission.reserved != nil {
		bytes = c.admission.ordinary
		if reserved {
			bytes = c.admission.reserved
		}
	}
	// Ordinary peers can hold every slot of their pool until the pending
	// deadline, so reserved peers never wait in the same queue.
	if slots != nil && reserved {
		slots = c.admission.reservedSlots
	}
	if b := c.buffer; b != nil {
		b.mu.Lock()
		b.setClassLocked(reserved)
		b.mu.Unlock()
	}
	return &streamAdmissionLease{
		buffer: c.buffer, peer: c, admission: slots, byteAdmission: bytes, connection: c.connection, pendingUntil: time.Now().Add(deadline),
	}
}

var (
	errPayloadAdmissionFull    = errors.New("quic: buffered payload byte admission limit reached")
	errStreamAdmissionReleased = errors.New("quic: stream admission already released")
)

// One accounting scope for inbound stream processing: a stream-slot semaphore and
// a buffered-payload byte budget.
//
//   - Slots are a buffered channel, not a mutex plus sync.Cond: channels hand the
//     slot to the longest waiter, cond.Signal to an arbitrary one.
//   - Initial payload chunks are charged as they arrive. Once staging reaches
//     payloadCommitThreshold, the parser charges and allocates the remaining
//     declared payload. An incomplete committed object holds that charge until
//     its stream completes or is canceled; a header alone cannot reserve it.
type streamAdmission struct {
	slots chan struct{}

	maxPayloadBytes int64
	payloadBytes    atomic.Int64
}

func newStreamAdmission(maxStreams int, maxPayloadBytes int64) *streamAdmission {
	return &streamAdmission{
		slots:           make(chan struct{}, maxStreams),
		maxPayloadBytes: maxPayloadBytes,
	}
}

// tryAcquireSlot takes a slot without blocking.
func (a *streamAdmission) tryAcquireSlot() bool {
	select {
	case a.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// Admission time counts toward the same deadline as payload reassembly.
// The uncontended case avoids allocating a timer for each stream.
func (a *streamAdmission) acquireSlot(done <-chan struct{}, deadline time.Time) bool {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return false
	}
	select {
	case <-done:
		return false
	case a.slots <- struct{}{}:
		return true
	default:
	}

	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case a.slots <- struct{}{}:
		return true
	case <-done:
		return false
	case <-timer.C:
		return false
	}
}

func (a *streamAdmission) releaseSlot() {
	select {
	case <-a.slots:
	default:
	}
}

func (a *streamAdmission) activeStreams() int {
	return len(a.slots)
}

func (a *streamAdmission) tryChargeBytes(n int64) bool {
	if a.payloadBytes.Add(n) > a.maxPayloadBytes {
		a.payloadBytes.Add(-n)
		return false
	}
	return true
}

func (a *streamAdmission) releaseBytes(n int64) {
	if n != 0 {
		a.payloadBytes.Add(-n)
	}
}

func (a *streamAdmission) reservedPayloadBytes() int64 {
	return a.payloadBytes.Load()
}

// Owns one received payload's byte charges, plus a shared stream slot when one
// was taken; the per-connection stream slot stays with the accept loop. Byte
// and stream scopes differ for reserved classes and outbound connections.
type streamAdmissionLease struct {
	buffer        *inboundBuffer
	workClass     *inboundMemoryClass
	peer          *receiveConnection
	admission     *streamAdmission
	byteAdmission *streamAdmission
	connection    *streamAdmission

	pendingUntil time.Time
	globalSlot   bool
	charged      int64
	// Atomic so a lease shared between the accept loop's error path and the stream
	// goroutine is released from either exactly once. chargeBytes needs no atomic:
	// it is only called by the reading goroutine.
	released atomic.Bool
}

// Charges arriving chunks or the remaining payload before its allocation.
// The stream retains these charges until release, including while stalled.
func (l *streamAdmissionLease) chargeBytes(n int64) error {
	if l.released.Load() {
		return errStreamAdmissionReleased
	}
	if n <= 0 {
		return nil
	}
	if l.byteAdmission != nil && !l.byteAdmission.tryChargeBytes(n) {
		return errPayloadAdmissionFull
	}
	if l.connection != nil && !l.connection.tryChargeBytes(n) {
		if l.byteAdmission != nil {
			l.byteAdmission.releaseBytes(n)
		}
		return errPayloadAdmissionFull
	}
	if l.buffer != nil && !l.buffer.add(n) {
		if l.byteAdmission != nil {
			l.byteAdmission.releaseBytes(n)
		}
		l.connection.releaseBytes(n)
		return ErrPeerClosed
	}
	l.charged += n
	return nil
}

// release returns everything the lease owns. Only the first call takes effect.
func (l *streamAdmissionLease) release() {
	if !l.released.CompareAndSwap(false, true) {
		return
	}

	if b := l.buffer; b != nil {
		b.mu.Lock()
		b.subtractLocked(l.charged)
		b.mu.Unlock()
	}
	l.finishWork()
	if l.byteAdmission != nil {
		l.byteAdmission.releaseBytes(l.charged)
	}
	if l.admission != nil {
		if l.globalSlot {
			l.admission.releaseSlot()
		}
	}
	if l.connection != nil {
		l.connection.releaseBytes(l.charged)
	}
}
