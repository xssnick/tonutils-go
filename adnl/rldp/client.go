package rldp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/xssnick/tonutils-go/adnl/rldp/roundrobin"
	"math"
	"net/netip"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xssnick/raptorq"
	"github.com/xssnick/tonutils-go/adnl"
	"github.com/xssnick/tonutils-go/tl"
)

type ADNL interface {
	RemoteAddr() string
	GetID() []byte
	SetCustomMessageHandler(handler func(msg *adnl.MessageCustom) error)
	SetDisconnectHandler(handler func(addr string, key ed25519.PublicKey))
	GetDisconnectHandler() func(addr string, key ed25519.PublicKey)
	SendCustomMessage(ctx context.Context, req tl.Serializable) error
	GetCloserCtx() context.Context
	Close()
}

var Logger = func(a ...any) {}

// C++ rldp2 peers use a fixed 2,000,000 byte part size and reject
// non-final inbound parts with a different FEC data size.
var PartSize = uint32(2_000_000)

const maxInitialFastSymbols = 32

var MultiFECMode = false // TODO: activate after some versions
var RoundRobinFECLimit = 50 * DefaultSymbolSize

type activeTransferPart struct {
	payload   []byte // immutable, owned by the serialized outbound transfer
	encoderMx sync.Mutex
	encoder   repairEncoder // created for the first repair
	// roundRobin replaces payload and encoder in a round-robin part.
	roundRobin *roundrobin.Encoder
	seqno      uint32
	index      uint32

	fec             FEC
	fecSymbolSize   uint32
	fecSymbolsCount uint32

	lastConfirmRecvProcessed  uint32
	lastConfirmSeqnoProcessed uint32
	lastConfirmAt             int64
	lastRecoverAt             int64

	nextRecoverDelay int64
	fastSeqnoTill    uint32
	startedAt        time.Time
	recoveryReady    atomic.Bool

	sendClock *SendClock
	delivery  partDelivery

	transfer *activeTransfer
}

type activeTransfer struct {
	id        []byte
	data      []byte
	totalSize uint64
	timeoutAt int64

	nextPartIndex uint32
	currentPart   atomic.Pointer[activeTransferPart]
	rldp          *RLDP
	terminal      atomic.Bool

	mx sync.Mutex
}

type activeRequest struct {
	id                 string
	transferID         []byte
	expectedTransferID [32]byte
	deadline           int64
	maxAnswerSize      uint64
	result             chan<- AsyncQueryResult
	done               <-chan struct{}
	answered           bool
}

// cancelledTransfer remembers an inbound transfer id whose consumer is gone:
// the query was answered, cancelled or timed out, so nothing will ever read the
// remaining parts. The remote sender keeps streaming symbols until its own
// query timeout, and without this record every such symbol would fail the
// unexpected-transfer size check and surface as a transport error. Parts of a
// remembered transfer are dropped silently and answered with rldp.complete
// (throttled), which stops a live sender within one round trip — mirroring how
// finished stream parts re-acknowledge stray symbols.
type cancelledTransfer struct {
	expireAtMS     int64
	lastCompleteMS atomic.Int64
}

// A completed transfer only needs to suppress duplicate deliveries and
// re-acknowledge a straggler if the sender missed our Complete.
type completedTransfer struct {
	admissionIP    netip.Addr
	expiresAt      time.Time
	lastCompleteMS atomic.Int64
}

type RLDP struct {
	adnl  ADNL
	useV2 atomic.Bool

	activateRecoverySender chan bool
	activateRequestCleanup chan struct{}
	activateStreamCleanup  chan struct{}
	activeRequests         map[string]*activeRequest
	activeTransfers        map[string]*activeTransfer
	expectedTransfers      map[[32]byte]*activeRequest
	cancelledTransfers     map[[32]byte]*cancelledTransfer
	// cancelledSweepAtMS is the earliest time the next expiry sweep may run.
	cancelledSweepAtMS int64

	recvStreams        map[[32]byte]*decoderStream
	completedTransfers map[[32]byte]*completedTransfer

	onQuery   atomic.Pointer[queryHandler]
	onMessage atomic.Pointer[messageHandler]

	maxUnexpectedTransferSize atomic.Uint64

	mx     sync.RWMutex
	closed bool // guarded by mx

	rateLimit *TokenBucket
	rateCtrl  *BBRv2Controller

	lastReport time.Time
	stats      *clientStats
}

type queryHandler func(transferId []byte, query *Query) error
type messageHandler func(id []byte, data []byte) error

type fecDecoder interface {
	AddSymbol(id uint32, data []byte) (bool, error)
	Decode() (bool, []byte, error)
}

type decoderStreamPart struct {
	decoder    fecDecoder
	dataOffset uint64 // position in the assembled transfer

	fecDataSize     uint32
	fecSymbolSize   uint32
	fecSymbolsCount uint32

	maxSeqno             uint32
	receivedMask         uint32
	receivedNum          uint32
	receivedFastNum      uint32
	receivedRepairNum    uint32
	receivedNumConfirmed uint32
	receivedBytes        uint64

	lastConfirmAt time.Time
	startedAt     time.Time
}

type decoderStream struct {
	lastMessageAt time.Time
	startedAt     time.Time

	// active (not yet decoded) parts, like InboundTransfer in reference C++ rldp2;
	// parts are created strictly in order, but decoded in any order
	activeParts    map[uint32]*decoderStreamPart
	nextPartIndex  uint32
	partsOffset    uint64 // sum of fec data sizes of all created parts
	lastCompleteAt time.Time

	/// messages chan *MessagePart
	msgBuf *Queue

	totalSize uint64

	assembly  []byte   // optional contiguous destination for all parts
	dataParts [][]byte // decoded parts when assembling on completion
	partsSize uint64
	retired   bool // guarded by mx

	pending    atomic.Bool
	processing atomic.Bool
	mx         sync.Mutex

	// Valid while this stream holds a shared per-IP decoder slot.
	admissionIP netip.Addr
}

var MaxUnexpectedTransferSize uint64 = 64 << 10 // 64 KB
var MaxFECDataSize uint32 = 2 << 20             // 2 MB
var DefaultSymbolSize uint32 = 768
var MaxSymbolSize uint32 = 1 << 11 // same limit as in reference C++ fec validation

// reference C++ rldp2 InboundTransfer decodes at most 20 parts of a transfer concurrently
const maxActiveStreamParts = 20

const (
	_recvStreamIdleTimeout     = 30 * time.Second
	_recvStreamFinishedTimeout = 15 * time.Second
)

var streamDrainEmptyHook func()

const (
	recvStreamCleanupInterval = time.Second
	requestCleanupInterval    = time.Millisecond
	defaultMessageTimeout     = 10 * time.Second
)

const (
	// cancelledTransferGrace extends a cancelled transfer record past the
	// query deadline: the sender stops at that deadline on its own, the grace
	// only covers clock skew and the in-flight tail.
	cancelledTransferGrace = 5 * time.Second
	// cancelledTransferSweepMin delays expiry sweeps until the map is worth
	// scanning; sweeps run on insert, so the map stays this small on idle.
	cancelledTransferSweepMin = 64
	// cancelledTransferSweepInterval rate-limits the O(n) sweep so a busy
	// client does not rescan the whole map on every completed query.
	cancelledTransferSweepInterval = time.Second
	// cancelledTransferHardLimit caps the map even if nothing expires
	// (defensive; reaching it needs thousands of cancels within the grace).
	cancelledTransferHardLimit = 8192
	// cancelledTransferCompleteThrottle limits complete replies per transfer,
	// same pacing as finished stream parts re-acknowledging stray symbols.
	cancelledTransferCompleteThrottle = 10 * time.Millisecond
)

const _MTU = 1 << 37

var MinRateBytesSec = int64(256 << 10)
var InitialRateBytesSec = int64(1 << 20)
var MaxRateBytesSec = int64(512 << 20)

func NewClient(a ADNL) *RLDP {
	return newClient(a, false)
}

func NewClientV2(a ADNL) *RLDP {
	return newClient(a, true)
}

func newClient(a ADNL, v2 bool) *RLDP {
	now := time.Now()
	r := &RLDP{
		adnl:                   a,
		activeRequests:         map[string]*activeRequest{},
		activeTransfers:        map[string]*activeTransfer{},
		recvStreams:            map[[32]byte]*decoderStream{},
		expectedTransfers:      map[[32]byte]*activeRequest{},
		cancelledTransfers:     map[[32]byte]*cancelledTransfer{},
		activateRecoverySender: make(chan bool, 1),
		activateRequestCleanup: make(chan struct{}, 1),
		activateStreamCleanup:  make(chan struct{}, 1),
		rateLimit:              NewTokenBucket(InitialRateBytesSec, a.RemoteAddr()),
		stats:                  &clientStats{createdAt: now.UnixNano()},
	}

	r.rateCtrl = NewBBRv2Controller(r.rateLimit, BBRv2Options{
		Name:               r.adnl.RemoteAddr(),
		MinRate:            MinRateBytesSec,
		InitialRate:        InitialRateBytesSec,
		MaxRate:            MaxRateBytesSec,
		HighLoss:           0.20, // high because of compatibility with old clients, lower values may highly degrade their speed
		Beta:               0.85,
		DefaultRTTMs:       50,
		BtlBwWindowSec:     10,
		ProbeBwCycleMs:     200,
		ProbeRTTDurationMs: 200,
		MinRTTExpiryMs:     20_000,
		MinSampleMs:        50,
	})

	// Only v2 confirmations feed the delivery-rate controller.
	r.rateCtrl.fastStart = true
	if v2 {
		r.useV2.Store(true)
		// Sibling senders can share a recent delivery estimate for the same
		// peer. Keep the default first burst and measure RTT independently.
		if peer, ok := a.(interface{ RLDPInitialRateBytesPerSecond() int64 }); ok {
			r.rateCtrl.seedPacing(peer.RLDPInitialRateBytesPerSecond())
		}
	}

	a.SetCustomMessageHandler(r.handleMessage)
	go r.recoverySender()
	go r.stateCleaner()

	return r
}

func (r *RLDP) GetADNL() ADNL {
	return r.adnl
}

func (r *RLDP) SetOnQuery(handler func(transferId []byte, query *Query) error) {
	if handler == nil {
		r.onQuery.Store(nil)
		return
	}

	h := queryHandler(handler)
	r.onQuery.Store(&h)
}

func (r *RLDP) SetOnMessage(handler func(id []byte, data []byte) error) {
	if handler == nil {
		r.onMessage.Store(nil)
		return
	}

	h := messageHandler(handler)
	r.onMessage.Store(&h)
}

func (r *RLDP) queryHandler() func(transferId []byte, query *Query) error {
	handler := r.onQuery.Load()
	if handler == nil {
		return nil
	}
	return *handler
}

func (r *RLDP) messageHandler() func(id []byte, data []byte) error {
	handler := r.onMessage.Load()
	if handler == nil {
		return nil
	}
	return *handler
}

func (r *RLDP) SetMaxUnexpectedTransferSize(size uint64) {
	r.maxUnexpectedTransferSize.Store(size)
}

func (r *RLDP) unexpectedTransferSizeLimit() uint64 {
	if size := r.maxUnexpectedTransferSize.Load(); size > 0 {
		return size
	}
	return MaxUnexpectedTransferSize
}

// Deprecated: use GetADNL().SetDisconnectHandler
// WARNING: it overrides underlying adnl disconnect handler
func (r *RLDP) SetOnDisconnect(handler func()) {
	r.adnl.SetDisconnectHandler(func(addr string, key ed25519.PublicKey) {
		handler()
	})
}

func (r *RLDP) Close() {
	r.closeState()
	r.adnl.Close()
}

func (r *RLDP) activateRecoveryLoop() {
	select {
	case r.activateRecoverySender <- true:
	default:
	}
}

// activateStreamCleanupLoop arms the inbound-stream cleanup ticker. Without it
// the ticker has to run unconditionally on every client, which on a node
// holding thousands of pooled transports means thousands of wakeups a second
// spent confirming there is nothing to clean.
func (r *RLDP) activateStreamCleanupLoop() {
	select {
	case r.activateStreamCleanup <- struct{}{}:
	default:
	}
}

func (r *RLDP) activateRequestCleanupLoop() {
	select {
	case r.activateRequestCleanup <- struct{}{}:
	default:
	}
}

type outboundTransferOutcome uint8

const (
	outboundTransferCompleted outboundTransferOutcome = iota
	outboundTransferTimedOut
	outboundTransferFailed
	outboundTransferCanceled
)

func (r *RLDP) finishOutboundTransfer(transfer *activeTransfer, outcome outboundTransferOutcome) {
	if !transfer.terminal.CompareAndSwap(false, true) {
		return
	}

	if part := transfer.getCurrentPart(); part != nil {
		part.releaseEncoder()
	}

	switch outcome {
	case outboundTransferCompleted:
		r.stats.outboundTransfersCompleted.Add(1)
	case outboundTransferTimedOut:
		r.stats.outboundTransfersTimedOut.Add(1)
	case outboundTransferFailed:
		r.stats.outboundTransfersFailed.Add(1)
	case outboundTransferCanceled:
		r.stats.outboundTransfersCanceled.Add(1)
	}
}

type inboundStreamOutcome uint8

const (
	inboundStreamExpired inboundStreamOutcome = iota
	inboundStreamCanceled
)

// retireInboundStreamLocked finalizes deferred per-symbol counters. stream.mx must be held.
func (r *RLDP) retireInboundStreamLocked(stream *decoderStream, outcome inboundStreamOutcome) {
	if stream.retired {
		return
	}

	r.accountInboundStreamParts(stream)
	switch outcome {
	case inboundStreamExpired:
		r.stats.inboundTransfersExpired.Add(1)
	case inboundStreamCanceled:
		r.stats.inboundTransfersCanceled.Add(1)
	}

	clear(stream.activeParts)
	stream.releaseAssembly()
	if stream.admissionIP.IsValid() {
		releaseInboundTransfer(stream.admissionIP, false)
		stream.admissionIP = netip.Addr{}
	}
	stream.retired = true
}

// finishInboundStreamLocked runs after dispatch with stream.mx held. Keep the
// stream registered throughout the callback, then replace it atomically so
// even concurrent copies of the first symbol cannot re-open the transfer.
func (r *RLDP) finishInboundStreamLocked(id [32]byte, stream *decoderStream) {
	stream.releaseAssembly()
	r.mx.Lock()
	defer r.mx.Unlock()

	// Close or request cancellation may already have detached this stream.
	// Its pending retirement will see stream.retired when it gets stream.mx.
	registered := r.recvStreams[id] == stream
	if registered {
		delete(r.recvStreams, id)
	}
	if registered && stream.admissionIP.IsValid() {
		if r.completedTransfers == nil {
			r.completedTransfers = make(map[[32]byte]*completedTransfer)
		}
		receipt := &completedTransfer{
			admissionIP: stream.admissionIP,
			expiresAt:   time.Now().Add(_recvStreamFinishedTimeout),
		}
		receipt.lastCompleteMS.Store(stream.lastCompleteAt.UnixMilli())
		r.completedTransfers[id] = receipt
	}

	if stream.admissionIP.IsValid() {
		releaseInboundTransfer(stream.admissionIP, registered)
		stream.admissionIP = netip.Addr{}
	}
	stream.retired = true
}

func (r *RLDP) retireInboundStream(stream *decoderStream, outcome inboundStreamOutcome) {
	stream.mx.Lock()
	r.retireInboundStreamLocked(stream, outcome)
	stream.mx.Unlock()
}

func (r *RLDP) tryRetireInboundStream(stream *decoderStream, outcome inboundStreamOutcome) bool {
	if !stream.mx.TryLock() {
		return false
	}

	r.retireInboundStreamLocked(stream, outcome)
	stream.mx.Unlock()
	return true
}

func (r *RLDP) cleanupRecvStreams(now time.Time) {
	r.mx.Lock()
	defer r.mx.Unlock()

	for id, stream := range r.recvStreams {
		if stream.pending.Load() || stream.processing.Load() {
			continue
		}
		if !stream.mx.TryLock() {
			continue
		}
		expired := stream.lastMessageAt.Add(_recvStreamIdleTimeout).Before(now)
		if expired {
			r.retireInboundStreamLocked(stream, inboundStreamExpired)
		}
		stream.mx.Unlock()

		if expired {
			delete(r.recvStreams, id)
		}
	}

	for id, receipt := range r.completedTransfers {
		if !now.Before(receipt.expiresAt) {
			delete(r.completedTransfers, id)
			releaseInboundReceipt(receipt.admissionIP)
		}
	}
	if len(r.completedTransfers) == 0 {
		r.completedTransfers = nil
	}
}

func (r *RLDP) accountInboundStreamParts(stream *decoderStream) {
	for _, part := range stream.activeParts {
		r.stats.noteInboundPart(
			uint64(part.receivedNum),
			part.receivedBytes,
			uint64(part.receivedRepairNum),
			stream.lastMessageAt,
		)
	}
}

func setQueryResult(dst tl.Serializable, src any) error {
	target := reflect.ValueOf(dst).Elem()
	if !target.CanSet() {
		return errors.New("result should be settable")
	}

	value := reflect.ValueOf(src)
	if !value.Type().AssignableTo(target.Type()) {
		return fmt.Errorf("unexpected response type %s, want %s", value.Type(), target.Type())
	}

	target.Set(value)
	return nil
}

// EnableBorrowedParts routes single RLDP2 symbols on the underlying native
// channel directly to r. Enable it only when wrappers do not intercept symbols.
// Other custom messages, including confirmations, still use the usual handlers.
func (r *RLDP) EnableBorrowedParts(peer adnl.Peer) {
	adnl.SetTypedBorrowedCustomMessageHandler(peer, messagePartV2ID, r.handleBorrowedPart)
}

func (r *RLDP) handleBorrowedPart(part *MessagePartV2) error {
	if !r.useV2.Load() {
		r.useV2.Store(true)
	}
	return r.receivePart((*MessagePart)(part), true, true)
}

func (r *RLDP) handleMessagePart(m *MessagePart, isV2 bool) error {
	return r.receivePart(m, isV2, false)
}

func (r *RLDP) receivePart(m *MessagePart, isV2, borrowed bool) error {
	if len(m.TransferID) != 32 {
		return errors.New("invalid transfer id")
	}

	tm := time.Now()
	id := [32]byte(m.TransferID)
	r.mx.RLock()
	stream := r.recvStreams[id]
	if stream == nil {
		var lastComplete *atomic.Int64
		closed := r.closed
		expected := r.expectedTransfers[id]
		if receipt := r.completedTransfers[id]; receipt != nil {
			lastComplete = &receipt.lastCompleteMS
		} else if expected == nil {
			if cancelled := r.cancelledTransfers[id]; cancelled != nil && cancelled.expireAtMS > tm.UnixMilli() {
				lastComplete = &cancelled.lastCompleteMS
			}
		}
		r.mx.RUnlock()

		if lastComplete != nil {
			// No size validation is needed since this path never opens a stream.
			r.replyTransferComplete(lastComplete, m, isV2, tm)
			return nil
		}

		// Later parts can arrive before part zero over UDP. They cannot start a
		// transfer and will be retransmitted once its first part is accepted.
		if closed || m.Part != 0 {
			return nil
		}

		if m.TotalSize > _MTU || m.TotalSize <= 0 {
			return fmt.Errorf("bad rldp packet total size %d", m.TotalSize)
		}

		// unexpected transfers limited to this size, for protection
		maxTransferSize := r.unexpectedTransferSizeLimit()
		if expected != nil {
			maxTransferSize = expected.maxAnswerSize
		}

		if m.TotalSize > maxTransferSize {
			return fmt.Errorf("too big transfer size %d, max allowed %d", m.TotalSize, maxTransferSize)
		}

		ip, err := r.validateFirstTransferPart(m)
		if err != nil {
			return err
		}

		qsz := int(m.FecType.GetSymbolsCount()) + 32
		if qsz > 1024 {
			qsz = 1024
		}

		startStreamCleaner := false
		r.mx.Lock()
		// check again because of possible concurrency
		if r.closed {
			r.mx.Unlock()
			return nil
		} else if r.recvStreams[id] != nil {
			stream = r.recvStreams[id]
		} else if r.completedTransfers[id] != nil || (expected != nil && r.expectedTransfers[id] != expected) {
			r.mx.Unlock()
			return nil
		} else {
			// A client may migrate addresses, so bound its own maps too.
			if len(r.recvStreams) >= maxInboundTransfersPerIP || len(r.recvStreams)+len(r.completedTransfers) >= maxRetainedTransferIDs {
				r.mx.Unlock()
				return fmt.Errorf("%w: %s", ErrTooManyInboundTransfers, ip)
			}
			if err = acquireInboundTransfer(ip); err != nil {
				r.mx.Unlock()
				return err
			}
			stream = &decoderStream{
				lastMessageAt: tm,
				startedAt:     tm,
				msgBuf:        NewQueue(qsz),
				activeParts:   map[uint32]*decoderStreamPart{},
				totalSize:     m.TotalSize,
				admissionIP:   ip,
			}

			r.recvStreams[id] = stream
			r.stats.inboundTransfersStarted.Add(1)
			startStreamCleaner = true
		}
		r.mx.Unlock()
		if startStreamCleaner {
			// Signalled after the unlock: the cleaner takes the same mutex.
			r.activateStreamCleanupLoop()
		}
		// The cleaner may have retired the newly registered stream.
		r.mx.RLock()
		if r.recvStreams[id] != stream {
			r.mx.RUnlock()
			return nil
		}
	}

	// Keep the stream registered until the message is visible to cleanup.
	// Both FEC decoders consume the symbol during AddSymbol. Keep it on
	// this goroutine if we can claim an empty queue. A contended symbol
	// must own its bytes before the ADNL reader can recycle its datagram.
	var first *MessagePart
	if borrowed && !stream.pending.Load() && stream.processing.CompareAndSwap(false, true) {
		first = m
	} else {
		if borrowed {
			owned := *m
			owned.TransferID = bytes.Clone(m.TransferID)
			owned.Data = bytes.Clone(m.Data)
			m = &owned
		}
		stream.msgBuf.Enqueue(m)
		stream.pending.Store(true)
	}
	r.mx.RUnlock()

	if first == nil && !stream.processing.CompareAndSwap(false, true) {
		return nil
	}
	stream.mx.Lock()
	defer stream.mx.Unlock()
	if stream.retired {
		stream.pending.Store(false)
		stream.processing.Store(false)
		return nil
	}

	for {
		stream.pending.Store(false)

		for {
			part := first
			if part != nil {
				first = nil
			} else {
				var ok bool
				part, ok = stream.msgBuf.Dequeue()
				if !ok {
					break
				}
			}

			if err := r.processStreamMessagePart(stream, part, tm, isV2); err != nil {
				r.stats.inboundProcessingErrors.Add(1)
				Logger("[RLDP] transfer", hex.EncodeToString(part.TransferID), "process msg part:", part.Part, "error:", err.Error())
				if stream.nextPartIndex == 0 {
					// Decoder initialization can still reject codec-specific
					// parameters. Do not retain a transfer that never started.
					r.mx.Lock()
					if r.recvStreams[id] == stream {
						delete(r.recvStreams, id)
					}
					r.mx.Unlock()
					r.retireInboundStreamLocked(stream, inboundStreamCanceled)
					stream.pending.Store(false)
					stream.processing.Store(false)
					return err
				}
			}
			if stream.retired {
				// No queued symbols are needed after the final Complete.
				stream.pending.Store(false)
				stream.processing.Store(false)
				return nil
			}
		}

		if hook := streamDrainEmptyHook; hook != nil {
			hook()
		}

		if stream.pending.Load() {
			continue
		}

		stream.processing.Store(false)
		if !stream.pending.Load() {
			return nil
		}
		if !stream.processing.CompareAndSwap(false, true) {
			return nil
		}
	}
}

func (r *RLDP) handleMessage(msg *adnl.MessageCustom) error {
	isV2 := true
	var messagePart *MessagePart
	switch m := msg.Data.(type) {
	case MessagePartV2:
		// The layouts are identical; keep the conversion typed instead of reboxing msg.Data.
		messagePart = (*MessagePart)(&m)
	case MessagePart:
		messagePart = &m
		isV2 = false
	case CompleteV2:
		msg.Data = Complete(m)
	case ConfirmV2:
	case Confirm:
		msg.Data = ConfirmV2{
			TransferID:    m.TransferID,
			Part:          m.Part,
			MaxSeqno:      m.Seqno,
			ReceivedMask:  0,
			ReceivedCount: 0,
		}
		isV2 = false
	default:
		isV2 = false
	}

	prevUseV2 := r.useV2.Load()
	if isV2 && !prevUseV2 {
		r.useV2.Store(true)
	} else if !isV2 && prevUseV2 {
		r.useV2.Store(false)
	}

	if messagePart != nil {
		return r.handleMessagePart(messagePart, isV2)
	}

	switch m := msg.Data.(type) {
	case Complete: // receiver has fully received transfer part, send new part or close our stream if done
		r.mx.RLock()
		t := r.activeTransfers[string(m.TransferID)]
		r.mx.RUnlock()

		if t != nil {
			t.mx.Lock()
			p := t.getCurrentPart()
			if t.terminal.Load() || p == nil || p.index != m.Part {
				// completion not for current part
				t.mx.Unlock()
				break
			}

			hadRemainingData := len(t.data) > 0
			more, err := t.prepareNextPart()
			next := t.getCurrentPart()
			t.mx.Unlock()

			if err != nil {
				r.mx.Lock()
				if r.activeTransfers[string(t.id)] == t {
					delete(r.activeTransfers, string(t.id))
				}
				r.mx.Unlock()
				r.finishOutboundTransfer(t, outboundTransferFailed)

				Logger("[RLDP] failed to prepare next part for transfer", hex.EncodeToString(m.TransferID), err.Error())
				break
			}

			if !more {
				r.mx.Lock()
				if r.activeTransfers[string(t.id)] == t {
					delete(r.activeTransfers, string(t.id))
				}
				r.mx.Unlock()
				if hadRemainingData {
					r.finishOutboundTransfer(t, outboundTransferTimedOut)
				} else {
					r.finishOutboundTransfer(t, outboundTransferCompleted)
				}

				break
			}
			Logger("[RLDP] next part", m.Part+1, "prepared for transfer", hex.EncodeToString(m.TransferID), "sending fast symbols")

			if err = r.sendFastSymbols(r.adnl.GetCloserCtx(), next); err != nil {
				r.mx.Lock()
				if r.activeTransfers[string(t.id)] == t {
					delete(r.activeTransfers, string(t.id))
				}
				r.mx.Unlock()
				r.finishOutboundTransfer(t, outboundTransferFailed)

				Logger("[RLDP] failed to send fast symbols", hex.EncodeToString(m.TransferID), err.Error())
			}
		}
	case ConfirmV2: // receiver has received some parts
		id := string(m.TransferID)
		r.mx.RLock()
		t := r.activeTransfers[id]
		r.mx.RUnlock()

		if t == nil {
			break
		}

		t.mx.Lock()
		part := t.getCurrentPart()
		if t.terminal.Load() || part == nil || part.index != m.Part {
			t.mx.Unlock()
			break
		}

		confirmationAt := time.Now()
		var confirmedSymbols uint64
		if isV2 {
			prevSeq := atomic.LoadUint32(&part.lastConfirmSeqnoProcessed)
			prevRecv := atomic.LoadUint32(&part.lastConfirmRecvProcessed)

			var seqDelta int64
			if m.MaxSeqno > prevSeq {
				atomic.StoreUint32(&part.lastConfirmSeqnoProcessed, m.MaxSeqno)
				seqDelta = int64(m.MaxSeqno - prevSeq)
			}

			var recvDelta int64
			if m.ReceivedCount > prevRecv {
				atomic.StoreUint32(&part.lastConfirmRecvProcessed, m.ReceivedCount)
				recvDelta = int64(m.ReceivedCount - prevRecv)
				confirmedSymbols = uint64(recvDelta)
			}

			// The receive workers can process symbols out of order. A later
			// ACK filling a gap must not count that symbol as sent again.
			totalDelta := max(int64(prevSeq)+seqDelta, int64(prevRecv)+recvDelta) - int64(max(prevSeq, prevRecv))
			if totalDelta > 0 || recvDelta > 0 {
				if m.MaxSeqno > 0 {
					if tms, ok := part.sendClock.SentAt(m.MaxSeqno - 1); ok {
						now := confirmationAt.UnixMilli()
						r.rateCtrl.ObserveRTT(now - tms)
						if seqDelta > 0 && recvDelta > 0 && m.MaxSeqno <= part.fecSymbolsCount {
							part.delivery.observe(r.rateCtrl, now, tms, m.MaxSeqno, m.ReceivedCount, part.fecSymbolSize)
						}
					}
				}

				r.rateCtrl.ObserveDelta(totalDelta*int64(part.fecSymbolSize), recvDelta*int64(part.fecSymbolSize))

				/*loss := 1.0
				if totalDelta > 0 {
					loss = 1.0 - float64(recvDelta)/float64(totalDelta)
					if loss < 0 {
						loss = 0
					}
					if loss > 1 {
						loss = 1
					}
				}

				const alpha = 0.2
				prev := math.Float64frombits(part.lossEWMA.Load())
				if prev == 0 {
					prev = loss
				}
				ew := prev*(1-alpha) + loss*alpha
				part.lossEWMA.Store(math.Float64bits(ew))

				// (3% base + 1.5 * loss), limit 20%
				k := float64(part.fecSymbolsCount)
				overhead := 0.03 + 1.5*ew
				if overhead < 0.01 {
					overhead = 0.01
				}

				if overhead > 0.20 {
					overhead = 0.20
				}

				target := uint32(k + math.Ceil(k*overhead))

				cur := atomic.LoadUint32(&part.fastSeqnoTill)
				if target > cur {
					atomic.StoreUint32(&part.fastSeqnoTill, target)
				}*/

			}
		}

		r.stats.noteOutboundConfirmation(confirmedSymbols, confirmationAt)
		atomic.StoreInt64(&part.lastConfirmAt, confirmationAt.UnixMilli())
		t.mx.Unlock()
	default:
		return fmt.Errorf("unexpected message type %s", reflect.TypeOf(m).String())
	}

	return nil
}

// processStreamMessagePart consumes a single message part of an inbound transfer, stream.mx must be held.
// A direct symbol may borrow its transfer ID. Copy it only for outgoing
// control messages, which the transport can retain beyond the callback.
// Parts are created strictly in order, but up to maxActiveStreamParts of them are decoded
// concurrently and may complete in any order, same as InboundTransfer in reference C++ rldp2.
func (r *RLDP) processStreamMessagePart(stream *decoderStream, part *MessagePart, tm time.Time, isV2 bool) error {
	if part.Part < stream.nextPartIndex && stream.activeParts[part.Part] == nil {
		if stream.lastCompleteAt.Add(10 * time.Millisecond).Before(tm) { // to not send completions too often
			var complete tl.Serializable = Complete{
				TransferID: bytes.Clone(part.TransferID),
				Part:       part.Part,
			}

			if isV2 {
				complete = CompleteV2(complete.(Complete))
			}

			// got packet for a finished part, let them know that it is completed, again
			err := r.adnl.SendCustomMessage(context.Background(), complete)
			if err != nil {
				return fmt.Errorf("failed to send rldp complete message: %w", err)
			}
			stream.lastCompleteAt = tm
		}
		return nil
	}

	if part.TotalSize != stream.totalSize {
		return fmt.Errorf("received part with bad total size %d, expected %d", part.TotalSize, stream.totalSize)
	}

	cur := stream.activeParts[part.Part]
	if cur == nil {
		// parts are created strictly in order, symbols of further parts are
		// ignored, sender will retransmit them when its parts window moves
		if part.Part != stream.nextPartIndex || len(stream.activeParts) >= maxActiveStreamParts {
			return nil
		}

		dec, err := stream.createFECDecoder(part.FecType)
		if err != nil {
			return fmt.Errorf("failed to create decoder for part %d: %w", part.Part, err)
		}

		cur = &decoderStreamPart{
			decoder:         dec,
			dataOffset:      stream.partsOffset,
			fecDataSize:     part.FecType.GetDataSize(),
			fecSymbolSize:   part.FecType.GetSymbolSize(),
			fecSymbolsCount: part.FecType.GetSymbolsCount(),
			startedAt:       tm,
		}

		stream.activeParts[part.Part] = cur
		if stream.assembly == nil {
			stream.dataParts = append(stream.dataParts, nil)
		}
		stream.partsOffset += uint64(cur.fecDataSize)
		stream.nextPartIndex++

		Logger("[ID]", hex.EncodeToString(part.TransferID), "[RLDP] created decoder for part:", part.Part, "data size:", cur.fecDataSize, "symbol size:", cur.fecSymbolSize, "symbols:", cur.fecSymbolsCount)
	}

	processSymbol := true
	if part.Seqno <= cur.maxSeqno {
		offset := cur.maxSeqno - part.Seqno
		if offset < 32 {
			// Only the receive window can prove that an older symbol is a duplicate.
			processSymbol = cur.receivedMask&(uint32(1)<<offset) == 0
		}
	}

	if !processSymbol {
		// Duplicates still refresh activity and may trigger an ACK resend.
		stream.lastMessageAt = tm
		r.sendStreamConfirmation(cur, part, tm, isV2)
		return nil
	}

	canTryDecode, err := cur.decoder.AddSymbol(part.Seqno, part.Data)
	if err != nil {
		return fmt.Errorf("failed to add raptorq symbol %d: %w", part.Seqno, err)
	}

	stream.lastMessageAt = tm
	cur.receivedNum++
	cur.receivedBytes += uint64(len(part.Data))
	if part.Seqno < cur.fecSymbolsCount {
		cur.receivedFastNum++
	} else {
		cur.receivedRepairNum++
	}

	if part.Seqno > cur.maxSeqno {
		diff := part.Seqno - cur.maxSeqno
		if diff >= 32 {
			cur.receivedMask = 0
		} else {
			cur.receivedMask <<= diff
		}
		cur.maxSeqno = part.Seqno
	}

	if offset := cur.maxSeqno - part.Seqno; offset < 32 {
		cur.receivedMask |= uint32(1) << offset
	}

	if canTryDecode {
		tmd := time.Now()
		var decoded bool
		var data []byte
		// Successful decoders are retired below and never reset. Their
		// output can safely outlive the stream, including slices held by TL.
		if dec, ok := cur.decoder.(interface{ DecodeView() (bool, []byte, error) }); ok {
			decoded, data, err = dec.DecodeView()
		} else {
			decoded, data, err = cur.decoder.Decode()
		}
		if err != nil {
			return fmt.Errorf("failed to decode raptorq packet: %w", err)
		}

		// it may not be decoded due to an unsolvable math system, it means we need more symbols
		if decoded {
			Logger("[RLDP] v2:", isV2, "part", part.Part, "part sz", cur.fecDataSize, "decoded on seqno", part.Seqno, "symbols:", cur.fecSymbolsCount, "received:", cur.receivedNum, "fast", cur.receivedFastNum,
				"decode took", time.Since(tmd).String(), "took", tmd.Sub(cur.startedAt).String())

			r.stats.noteInboundPart(
				uint64(cur.receivedNum),
				cur.receivedBytes,
				uint64(cur.receivedRepairNum),
				tmd,
			)
			delete(stream.activeParts, part.Part)
			if stream.assembly == nil {
				stream.dataParts[part.Part] = data
			} else if &data[0] != &stream.assembly[cur.dataOffset] {
				// A transfer may switch to round robin for a short final part.
				copy(stream.assembly[cur.dataOffset:], data)
			}
			stream.partsSize += uint64(len(data))

			var complete tl.Serializable = Complete{
				TransferID: bytes.Clone(part.TransferID),
				Part:       part.Part,
			}

			if isV2 {
				complete = CompleteV2(complete.(Complete))
			}
			_ = r.adnl.SendCustomMessage(context.Background(), complete)
			stream.lastCompleteAt = tmd

			if stream.partsSize < stream.totalSize {
				return nil
			}

			defer r.finishInboundStreamLocked([32]byte(part.TransferID), stream)
			r.stats.noteInboundComplete(stream.totalSize, tmd)

			if stream.partsSize > stream.totalSize {
				return fmt.Errorf("received more data than expected, expected %d, got %d", stream.totalSize, stream.partsSize)
			}

			// TL can retain slices of the message after the stream retires.
			// Both a single part and a contiguous assembly are already final.
			buf := stream.assembly
			if buf == nil && len(stream.dataParts) == 1 {
				buf = data
			}
			if buf == nil {
				buf = make([]byte, stream.totalSize)
				off := 0
				for _, p := range stream.dataParts {
					off += copy(buf[off:], p)
				}
			}
			stream.dataParts = nil
			stream.partsSize = 0

			var res any
			rest, err := tl.ParseNoCopy(&res, buf, true)
			if err != nil {
				return fmt.Errorf("failed to parse custom message: %w", err)
			}
			if len(rest) != 0 {
				return fmt.Errorf("failed to parse custom message: %d trailing bytes", len(rest))
			}

			Logger("[RLDP] stream finished and parsed, processing transfer data", hex.EncodeToString(part.TransferID))

			switch rVal := res.(type) {
			case Query:
				handler := r.queryHandler()
				if handler != nil {
					transferId := make([]byte, 32)
					copy(transferId, part.TransferID)

					if err = handler(transferId, &rVal); err != nil {
						Logger("failed to handle query: ", err)
					}
				}
			case Answer:
				qid := string(rVal.ID)
				answerTransferID := [32]byte(part.TransferID)

				var queryTransfer *activeTransfer
				r.mx.Lock()
				req := r.activeRequests[qid]
				if req != nil && req.expectedTransferID != answerTransferID {
					r.mx.Unlock()
					return fmt.Errorf("answer transfer id does not match query %s", hex.EncodeToString(rVal.ID))
				}
				if req != nil {
					req.answered = true
					queryTransfer = r.deleteActiveRequestLocked(req)
				}
				r.mx.Unlock()
				if queryTransfer != nil {
					r.finishOutboundTransfer(queryTransfer, outboundTransferCompleted)
				}

				if req != nil {
					queryId := make([]byte, 32)
					copy(queryId, rVal.ID)

					response := AsyncQueryResult{
						QueryID:     queryId,
						ResultBytes: rVal.Data,
					}
					select {
					case req.result <- response:
					default:
						// A slow consumer must not block the shared ADNL receive loop.
						go r.waitQueryResult(req, response)
					}
				}
			case Message:
				handler := r.messageHandler()
				if handler != nil {
					if err = handler(rVal.ID, rVal.Data); err != nil {
						Logger("failed to handle message: ", err)
					}
					break
				}

				Logger("[RLDP] skipping unwanted rldp message of type", reflect.TypeOf(res).String())
			default:
				Logger("[RLDP] skipping unwanted rldp message of type", reflect.TypeOf(res).String())
			}
			return nil
		}

		Logger("[RLDP] part ", part.Part, "decode attempt failure on seqno", part.Seqno, "symbols:", cur.fecSymbolsCount, "decode took", time.Since(tmd).String())
	}

	r.sendStreamConfirmation(cur, part, tm, isV2)
	return nil
}

func (r *RLDP) sendStreamConfirmation(cur *decoderStreamPart, part *MessagePart, tm time.Time, isV2 bool) {
	if cur.receivedNum-cur.receivedNumConfirmed >= 10 ||
		cur.lastConfirmAt.Add(20*time.Millisecond).Before(tm) {
		var confirm tl.Serializable
		if isV2 {
			// RLDP2 ACKs use 1-based seqno, while messagePart.seqno is 0-based.
			confirm = ConfirmV2{
				TransferID:    bytes.Clone(part.TransferID),
				Part:          part.Part,
				MaxSeqno:      cur.maxSeqno + 1,
				ReceivedMask:  cur.receivedMask,
				ReceivedCount: cur.receivedNum,
			}
		} else {
			confirm = Confirm{
				TransferID: bytes.Clone(part.TransferID),
				Part:       part.Part,
				Seqno:      cur.maxSeqno,
			}
		}
		// we don't care in case of error, not so critical
		err := r.adnl.SendCustomMessage(context.Background(), confirm)
		r.stats.noteInboundConfirmation(err, tm)
		if err == nil {
			cur.receivedNumConfirmed = cur.receivedNum
			cur.lastConfirmAt = tm
		}
	}
}

// Validate the first symbol and determine its admission IP before allocation.
// Keep address parsing outside the hot path that handles established transfers.
func (r *RLDP) validateFirstTransferPart(m *MessagePart) (netip.Addr, error) {
	if err := validateFEC(m.FecType, m.TotalSize); err != nil {
		r.stats.inboundProcessingErrors.Add(1)
		return netip.Addr{}, fmt.Errorf("invalid first transfer part: %w", err)
	}
	if len(m.Data) != int(m.FecType.GetSymbolSize()) {
		r.stats.inboundProcessingErrors.Add(1)
		return netip.Addr{}, fmt.Errorf("invalid first transfer symbol size %d, expected %d", len(m.Data), m.FecType.GetSymbolSize())
	}

	remote, err := netip.ParseAddrPort(r.adnl.RemoteAddr())
	if err != nil {
		return netip.Addr{}, fmt.Errorf("invalid RLDP remote address: %w", err)
	}
	return remote.Addr().Unmap().WithZone(""), nil
}

// validateFEC checks inbound part parameters before reserving transfer state,
// matching the reference C++ fec::FecType::create validation.
// maxDataSize is the space not yet occupied by previous parts of the transfer.
func validateFEC(fec FEC, maxDataSize uint64) error {
	dataSize, symbolSize, symbolsCount := fec.GetDataSize(), fec.GetSymbolSize(), fec.GetSymbolsCount()

	if symbolSize == 0 || symbolSize > MaxSymbolSize {
		return fmt.Errorf("invalid fec symbol size %d", symbolSize)
	}

	if dataSize == 0 || dataSize > MaxFECDataSize || uint64(dataSize) > maxDataSize {
		return fmt.Errorf("invalid fec data size %d", dataSize)
	}

	if uint64(dataSize) > uint64(symbolSize)<<24 {
		return fmt.Errorf("too many fec symbols")
	}

	// symbols count must correspond to data and symbol sizes; older tonutils-go
	// senders report ceil+1 when data size is a multiple of symbol size, allow it too
	minSymbols := (uint64(dataSize) + uint64(symbolSize) - 1) / uint64(symbolSize)
	if c := uint64(symbolsCount); c < minSymbols || c > minSymbols+1 {
		return fmt.Errorf("invalid fec symbols count %d, data size %d, symbol size %d", symbolsCount, dataSize, symbolSize)
	}

	switch fec.(type) {
	case FECRaptorQ, FECRoundRobin:
		return nil
	default:
		return fmt.Errorf("not supported fec type")
	}
}

func (s *decoderStream) createFECDecoder(fec FEC) (fecDecoder, error) {
	if err := validateFEC(fec, s.totalSize-s.partsOffset); err != nil {
		return nil, err
	}

	dataSize, symbolSize := fec.GetDataSize(), fec.GetSymbolSize()

	switch fec.(type) {
	case FECRaptorQ:
		rq := raptorq.NewRaptorQ(symbolSize)
		if s.partsOffset == 0 && uint64(dataSize) < s.totalSize {
			s.reserveAssembly(dataSize, symbolSize)
		}
		if s.assembly != nil {
			end := s.partsOffset + uint64(dataSize)
			return rq.CreateDecoderInto(s.assembly[s.partsOffset:end:end])
		}

		// A single part or a transfer outside the budget uses
		// decoder-owned storage.
		dec, err := rq.CreateDecoder(dataSize)
		if err != nil {
			return nil, fmt.Errorf("failed to init raptorq decoder: %w", err)
		}
		return dec, nil
	case FECRoundRobin:
		dec, err := roundrobin.NewDecoder(symbolSize, dataSize)
		if err != nil {
			return nil, fmt.Errorf("failed to init round robin decoder: %w", err)
		}
		return dec, nil
	default:
		return nil, fmt.Errorf("not supported fec type")
	}
}

func (r *RLDP) GetRateInfo() (left int64, total int64) {
	return r.rateLimit.GetTokensLeft(), r.rateLimit.GetRate()
}

func (r *RLDP) recoverySender() {
	transfersToProcess := make([]*activeTransferPart, 0, 128)
	timedOut := make([]*activeTransfer, 0, 32)
	closerCtx := r.adnl.GetCloserCtx()
	var ticker *time.Ticker
	var tickerC <-chan time.Time
	stopTicker := func() {
		if ticker == nil {
			return
		}

		ticker.Stop()
		ticker = nil
		tickerC = nil
	}
	defer stopTicker()

	// round-robin head for fair recovery
	var rrHead uint32

	active := false
	for {
		select {
		case <-closerCtx.Done():
			r.closeState()
			return
		case <-r.activateRecoverySender:
			active = true
			if ticker == nil {
				ticker = time.NewTicker(1 * time.Millisecond)
				tickerC = ticker.C
			}
		case <-tickerC:
			if !active {
				stopTicker()
				continue
			}

			if r.lastReport.Before(time.Now().Add(-5 * time.Second)) {
				r.lastReport = time.Now()
				r.mx.RLock()
				Logger("[RLDP] recovery sender stats",
					"peer", hex.EncodeToString(r.adnl.GetID()),
					"active transfers", len(r.activeTransfers),
					"active requests", len(r.activeRequests),
					"expected transfers", len(r.expectedTransfers),
					"transfers to process", len(transfersToProcess),
					"timed out", len(timedOut),
				)
				r.mx.RUnlock()
			}

			ms := time.Now().UnixMilli()

			r.mx.RLock()
			for _, transfer := range r.activeTransfers {
				if ms > transfer.timeoutAt {
					timedOut = append(timedOut, transfer)
					continue
				}

				part := transfer.getCurrentPart()
				if part == nil || !part.recoveryReady.Load() {
					// no parts or fast symbols not yet sent
					continue
				}

				if ms-part.lastRecoverAt > part.nextRecoverDelay {
					transfersToProcess = append(transfersToProcess, part)
				}
			}

			if len(r.activeTransfers) == 0 {
				// stop active ticks to not consume resources
				active = false
				stopTicker()
			}
			r.mx.RUnlock()

			if len(timedOut) > 0 {
				r.mx.Lock()
				for _, transfer := range timedOut {
					id := string(transfer.id)
					if r.activeTransfers[id] != transfer {
						continue
					}

					delete(r.activeTransfers, id)
					r.finishOutboundTransfer(transfer, outboundTransferTimedOut)
				}
				r.mx.Unlock()
			}

			isV2 := r.useV2.Load()
			n := len(transfersToProcess)
			if n > 0 {
				sort.Slice(transfersToProcess, func(i, j int) bool {
					// recently confirmed transfers are prioritized
					return atomic.LoadInt64(&transfersToProcess[i].lastConfirmAt) >
						atomic.LoadInt64(&transfersToProcess[j].lastConfirmAt)
				})

				start := int(rrHead % uint32(n))
				drained := false
				lastServedIdx := -1

			sendLoop:
				for i := 0; i < n; i++ {
					idx := (start + i) % n
					part := transfersToProcess[idx]
					ms = time.Now().UnixMilli()

					seqno := atomic.LoadUint32(&part.seqno)

					// can be -1 when unknown
					rtt := r.rateCtrl.CurrentMinRTT()
					if rtt >= 0 && rtt < 8 {
						rtt = 8
					}

					var delay = int64(5)
					if rtt > 0 {
						delay = rtt / 4
					}

					quantum := int64(1)

					if seqno < part.fastSeqnoTill {
						fastDiff := int64(part.fastSeqnoTill - seqno)
						if fastDiff > quantum {
							quantum = fastDiff
						}
					} else if rtt > 0 {
						perFrame := int64(part.fecSymbolsCount / 4)
						if perFrame < 2 {
							perFrame = 2
						}

						prevTm := int64(0)
						if part.lastRecoverAt > 0 {
							prevTm = part.lastRecoverAt - part.startedAt.UnixMilli()
						}

						tmOfFrame := ms - part.startedAt.UnixMilli()
						amt := float64(perFrame) * (float64(tmOfFrame-prevTm) / float64(rtt))
						quantum = int64(amt)
						if quantum > perFrame/2 {
							quantum = perFrame / 2
						}

						// smooth recovery to decrease bursts
						delay = 0
					} else if sc := part.fecSymbolsCount / 100; sc > 1 {
						quantum = int64(sc)
					}

					if isV2 {
						if quantum == 0 {
							// This part is not due yet. Other parts may still
							// use this tick's pacing budget.
							continue
						}
						if seqno < part.fastSeqnoTill {
							// Tokens already pace the initial flight. After a
							// partial grant retry on the next sender tick.
							delay = 0
						} else if part.fecSymbolsCount >= adaptiveRepairMinSymbols {
							quantum = part.repairBudget(seqno, quantum, ms, max(rtt, r.rateCtrl.CurrentRTT()))
							delay = max(4, rtt/4)
						}
					}

					requested := int(quantum)
					consumed := r.rateLimit.ConsumePackets(requested, int(part.fecSymbolSize))
					if consumed == 0 {
						drained = true
						break
					}

					prevSeqno := seqno
					sent, err := r.sendSymbols(closerCtx, part, seqno, consumed, ms, isV2)
					seqno += sent

					if seqno > prevSeqno {
						if isV2 && part.fecSymbolsCount >= adaptiveRepairMinSymbols &&
							prevSeqno < part.fastSeqnoTill && seqno >= part.fastSeqnoTill {
							delay = part.repairDelay(seqno, max(rtt, r.rateCtrl.CurrentRTT()))
						}
						part.nextRecoverDelay = delay
						part.lastRecoverAt = ms
						lastServedIdx = idx
						atomic.StoreUint32(&part.seqno, seqno)
					}

					// A batch may accept a prefix before failing. Resume after
					// that prefix on the next tick instead of resending it.
					if err != nil {
						Logger("failed to send recovery message part", seqno, err.Error())
						drained = true
						break sendLoop
					}
					if consumed < requested {
						drained = true
						break
					}
				}

				if lastServedIdx >= 0 {
					rrHead = uint32((lastServedIdx + 1) % n)
				}
				if drained && lastServedIdx < 0 {
					rrHead = uint32(start)
				}
			} else {
				rrHead = 0
			}

			// app-limited only with no transfer at all: an active one waiting on its recovery timer
			// or on acks is limited by the path, and flagging it would block the bandwidth estimate
			r.rateCtrl.SetAppLimited(!active)

			for i := range transfersToProcess {
				transfersToProcess[i] = nil
			}
			transfersToProcess = transfersToProcess[:0]

			for i := range timedOut {
				timedOut[i] = nil
			}
			timedOut = timedOut[:0]
		}
	}
}

func (r *RLDP) stateCleaner() {
	// Armed only while inbound streams exist. A client with nothing to clean —
	// the overwhelming majority on a node that pools thousands of transports —
	// then costs no timer at all.
	var streamTicker *time.Ticker
	var streamTickerC <-chan time.Time
	stopStreamTicker := func() {
		if streamTicker == nil {
			return
		}

		streamTicker.Stop()
		streamTicker = nil
		streamTickerC = nil
	}
	defer stopStreamTicker()

	type requestCleanup struct {
		request  *activeRequest
		timedOut bool
	}
	type transferCleanup struct {
		transfer *activeTransfer
		outcome  outboundTransferOutcome
	}
	type streamCleanup struct {
		stream  *decoderStream
		outcome inboundStreamOutcome
	}
	requestsToClean := make([]requestCleanup, 0, 32)
	transfersToClean := make([]transferCleanup, 0, 32)
	streamsToClean := make([]streamCleanup, 0, 32)
	var requestTicker *time.Ticker
	var requestTickerC <-chan time.Time
	stopRequestTicker := func() {
		if requestTicker == nil {
			return
		}

		requestTicker.Stop()
		requestTickerC = nil
	}
	defer stopRequestTicker()

	closerCtx := r.adnl.GetCloserCtx()
	for {
		select {
		case <-closerCtx.Done():
			r.closeState()
			return
		case <-r.activateRequestCleanup:
			if requestTickerC == nil {
				if requestTicker == nil {
					requestTicker = time.NewTicker(requestCleanupInterval)
				} else {
					requestTicker.Reset(requestCleanupInterval)
				}
				requestTickerC = requestTicker.C
			}
		case now := <-requestTickerC:
			ms := now.UnixMilli()

			r.mx.RLock()
			for _, request := range r.activeRequests {
				if request.deadline <= ms {
					requestsToClean = append(requestsToClean, requestCleanup{request: request, timedOut: true})
					continue
				}

				select {
				case <-request.done:
					requestsToClean = append(requestsToClean, requestCleanup{request: request})
				default:
				}
			}
			hasRequests := len(r.activeRequests) > 0
			r.mx.RUnlock()

			if len(requestsToClean) > 0 {
				r.mx.Lock()
				for _, cleanup := range requestsToClean {
					request := cleanup.request
					if r.activeRequests[request.id] != request {
						continue
					}

					if transfer := r.deleteActiveRequestLocked(request); transfer != nil {
						outcome := outboundTransferCanceled
						if cleanup.timedOut {
							outcome = outboundTransferTimedOut
						}
						transfersToClean = append(transfersToClean, transferCleanup{transfer: transfer, outcome: outcome})
					}
					if stream := r.recvStreams[request.expectedTransferID]; stream != nil {
						delete(r.recvStreams, request.expectedTransferID)
						outcome := inboundStreamCanceled
						if cleanup.timedOut {
							outcome = inboundStreamExpired
						}
						streamsToClean = append(streamsToClean, streamCleanup{stream: stream, outcome: outcome})
					}
				}
				hasRequests = len(r.activeRequests) > 0
				r.mx.Unlock()

				for _, cleanup := range transfersToClean {
					r.finishOutboundTransfer(cleanup.transfer, cleanup.outcome)
				}
				for _, cleanup := range streamsToClean {
					r.retireInboundStream(cleanup.stream, cleanup.outcome)
				}

				for i := range requestsToClean {
					requestsToClean[i] = requestCleanup{}
				}
				requestsToClean = requestsToClean[:0]
				for i := range transfersToClean {
					transfersToClean[i] = transferCleanup{}
				}
				transfersToClean = transfersToClean[:0]
				for i := range streamsToClean {
					streamsToClean[i] = streamCleanup{}
				}
				streamsToClean = streamsToClean[:0]
			}

			if !hasRequests {
				stopRequestTicker()
			}
		case <-r.activateStreamCleanup:
			if streamTicker == nil {
				streamTicker = time.NewTicker(recvStreamCleanupInterval)
				streamTickerC = streamTicker.C
			}
		case <-streamTickerC:
			r.mx.RLock()
			hasStreams := len(r.recvStreams) > 0 || len(r.completedTransfers) > 0
			r.mx.RUnlock()
			if !hasStreams {
				// Disarm until the next inbound stream arrives. A stream created
				// between this check and the stop re-arms the ticker through the
				// activation channel, so no cleanup can be stranded.
				stopStreamTicker()
				continue
			}

			r.cleanupRecvStreams(time.Now())
		}
	}
}

func (r *RLDP) startTransfer(ctx context.Context, transferId, data []byte, recoverTimeoutAtMS int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	closerCtx := r.adnl.GetCloserCtx()
	if closerCtx.Err() != nil {
		return adnl.ErrPeerConnClosed
	}
	if len(data) == 0 {
		return nil
	}

	at := &activeTransfer{
		id:        transferId,
		timeoutAt: recoverTimeoutAtMS,
		data:      data,
		totalSize: uint64(len(data)),
		rldp:      r,
	}

	send, err := at.prepareNextPart()
	if err != nil {
		return fmt.Errorf("failed to prepare first part: %w", err)
	}

	if !send {
		if err := ctx.Err(); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}

	r.mx.Lock()
	if err := ctx.Err(); err != nil {
		r.mx.Unlock()
		return err
	}
	if r.closed || closerCtx.Err() != nil {
		r.mx.Unlock()
		return adnl.ErrPeerConnClosed
	}
	first := at.getCurrentPart()
	r.activeTransfers[string(at.id)] = at
	r.stats.outboundTransfersStarted.Add(1)
	r.mx.Unlock()

	if err := r.sendFastSymbols(ctx, first); err != nil {
		r.mx.Lock()
		if r.activeTransfers[string(at.id)] == at {
			delete(r.activeTransfers, string(at.id))
		}
		r.mx.Unlock()
		r.finishOutboundTransfer(at, outboundTransferFailed)

		return fmt.Errorf("failed to send fast symbols: %w", err)
	}

	return nil
}

func (t *activeTransfer) getCurrentPart() *activeTransferPart {
	return t.currentPart.Load()
}

func (t *activeTransfer) prepareNextPart() (bool, error) {
	if t.timeoutAt <= time.Now().UnixMilli() {
		return false, nil // fmt.Errorf("transfer timed out")
	}

	if len(t.data) == 0 {
		return false, nil
	}

	partIndex := t.nextPartIndex

	payload := t.data
	if len(payload) > int(PartSize) {
		payload = payload[:PartSize]
	}

	if len(payload) == 0 {
		return false, nil
	}
	remaining := t.data[len(payload):]

	// ceil, reference C++ nodes drop parts with symbols count not matching data and symbol sizes
	if DefaultSymbolSize == 0 || DefaultSymbolSize > MaxSymbolSize {
		return false, fmt.Errorf("invalid outbound symbol size %d", DefaultSymbolSize)
	}
	cnt := uint32((uint64(len(payload)) + uint64(DefaultSymbolSize) - 1) / uint64(DefaultSymbolSize))

	var err error
	var rr *roundrobin.Encoder
	var source []byte
	var fec FEC

	//goland:noinspection GoBoolExpressions
	if MultiFECMode && len(payload) < int(RoundRobinFECLimit) {
		rr, err = roundrobin.NewEncoder(payload, DefaultSymbolSize)
		if err != nil {
			return false, fmt.Errorf("failed to create rr object encoder: %w", err)
		}

		fec = FECRoundRobin{
			DataSize:     uint32(len(payload)),
			SymbolSize:   DefaultSymbolSize,
			SymbolsCount: cnt,
		}
	} else {
		// Reject unsupported block sizes before sending any source symbols.
		if cnt > raptorq.ParamsTable[len(raptorq.ParamsTable)-1].KPadded {
			return false, fmt.Errorf("too many RaptorQ source symbols: %d", cnt)
		}
		source = payload[:len(payload):len(payload)]
		if partIndex != 0 && len(remaining) == 0 {
			// Do not pin the whole multipart transfer through its last part.
			source = bytes.Clone(source)
		}

		fec = FECRaptorQ{
			DataSize:     uint32(len(payload)),
			SymbolSize:   DefaultSymbolSize,
			SymbolsCount: cnt,
		}
	}

	part := activeTransferPart{
		payload:          source,
		roundRobin:       rr,
		seqno:            0,
		index:            partIndex,
		fec:              fec,
		fecSymbolsCount:  fec.GetSymbolsCount(),
		fecSymbolSize:    fec.GetSymbolSize(),
		nextRecoverDelay: 4,
		fastSeqnoTill:    cnt + cnt/33 + 1, // +3%
		transfer:         t,
	}

	pt := uint32(1) << uint32(math.Ceil(math.Log2(float64(part.fecSymbolsCount)*3+50)))
	if pt > 16<<10 {
		pt = 16 << 10
	}
	part.sendClock = NewSendClock(int(pt))

	if len(remaining) == 0 {
		t.data = nil
	} else {
		t.data = remaining
	}

	t.nextPartIndex++
	if prev := t.currentPart.Swap(&part); prev != nil {
		prev.releaseEncoder()
	}
	return true, nil
}

// Keep the TL structs addressable through serialization. Passing values to
// an interface boxes them, then TL needs a second copy for pointer methods.
// The pool is per handoff, never per transfer: a synchronous callback may
// retire a part while the sender still holds its messages.
type symbolMessages struct {
	parts [32]MessagePartV2
	msgs  [32]tl.Serializable
}

var symbolMessagesPool = sync.Pool{New: func() any { return new(symbolMessages) }}

func (b *symbolMessages) release(n int) {
	clear(b.parts[:n])
	clear(b.msgs[:n])
	symbolMessagesPool.Put(b)
}

// The initial burst and recovery share the same symbol generation and
// ownership rules. Never hold the encoder lock across an ADNL callback.
func (r *RLDP) sendSymbols(ctx context.Context, part *activeTransferPart, start uint32, count int, ms int64, isV2 bool) (uint32, error) {
	t := part.transfer
	p := MessagePart{
		TransferID: t.id,
		FecType:    part.fec,
		Part:       part.index,
		TotalSize:  t.totalSize,
	}

	var sender adnl.CustomMessageBatchSender
	var pending []tl.Serializable
	var borrowed *symbolMessages
	moreCtx := ctx
	if count > 1 {
		if isV2 {
			sender, _ = r.adnl.(adnl.CustomMessageBatchSender)
		}
		if sender != nil {
			// Some wrappers type-assert message values. Only use pointers
			// when the whole path has explicitly opted in.
			n := min(count, 32)
			if s, ok := sender.(interface{ SupportsBatchMessagePointers() bool }); ok && s.SupportsBatchMessagePointers() {
				borrowed = symbolMessagesPool.Get().(*symbolMessages)
				defer borrowed.release(n)
				pending = borrowed.msgs[:0:n]
			} else {
				pending = make([]tl.Serializable, 0, n)
			}
		} else {
			moreCtx = adnl.WithMorePackets(ctx)
		}
	}

	batch := symbolBatch{end: start + uint32(count)}
	var sent uint32
	var err error
	for i := range count {
		seq := start + uint32(i)
		p.Seqno = seq
		p.Data, err = part.symbol(seq, &batch)
		if err == errPartRetired || t.terminal.Load() || t.getCurrentPart() != part {
			// A completion can also arrive while generating the first repair.
			err = nil
			break
		}
		if err != nil {
			// A failed solve is permanent. Do not keep retrying on every tick.
			r.mx.Lock()
			if r.activeTransfers[string(t.id)] == t && t.getCurrentPart() == part {
				delete(r.activeTransfers, string(t.id))
				r.finishOutboundTransfer(t, outboundTransferFailed)
			}
			r.mx.Unlock()
			err = fmt.Errorf("failed to generate symbol %d: %w", seq, err)
			break
		}
		// Submit all sources before starting a potentially expensive solve.
		flush := seq+1 == batch.end || seq+1 == part.fecSymbolsCount
		if sender != nil {
			if borrowed != nil {
				slot := &borrowed.parts[len(pending)]
				*slot = MessagePartV2(p)
				pending = append(pending, slot)
			} else {
				pending = append(pending, MessagePartV2(p))
			}
			if !flush && len(pending) < cap(pending) {
				continue
			}
			// Timestamp at handoff, before a synchronous peer could ACK.
			now := time.Now().UnixMilli()
			for i := range pending {
				part.sendClock.OnSend(start+sent+uint32(i), now)
			}
			var n int
			n, err = sender.SendCustomMessages(ctx, pending)
			if n < 0 || n > len(pending) {
				err = fmt.Errorf("invalid ADNL batch count %d of %d", n, len(pending))
				break
			}
			sent += uint32(n)
			if err != nil {
				err = fmt.Errorf("failed to send message part %d: %w", start+sent, err)
				break
			}
			if n != len(pending) {
				err = fmt.Errorf("short ADNL batch write: %d of %d", n, len(pending))
				break
			}
			pending = pending[:0]
			continue
		}

		var msg tl.Serializable
		if isV2 {
			msg = MessagePartV2(p)
		} else {
			msg = p
		}
		sendCtx := moreCtx
		if flush {
			sendCtx = ctx
		}
		part.sendClock.OnSend(seq, ms)
		if err = r.adnl.SendCustomMessage(sendCtx, msg); err != nil {
			err = fmt.Errorf("failed to send message part %d: %w", seq, err)
			break
		}
		sent++
	}
	if int(sent) < count {
		r.rateLimit.AddTokens(int64(count-int(sent)) * int64(part.fecSymbolSize))
	}
	r.stats.noteOutboundSymbols(uint64(sent), part.fecSymbolSize, time.UnixMilli(ms))
	return sent, err
}

func (r *RLDP) sendFastSymbols(ctx context.Context, part *activeTransferPart) error {
	r.rateCtrl.OnNewSendBurst()

	isV2 := r.useV2.Load()

	batchLimit := r.initialFlightLimit(part, isV2)
	batch := r.rateLimit.ConsumePackets(batchLimit, int(part.fecSymbolSize))
	sent, err := r.sendSymbols(ctx, part, 0, batch, time.Now().UnixMilli(), isV2)
	if err != nil {
		return err
	}

	atomic.StoreUint32(&part.seqno, sent)
	part.startedAt = time.Now()
	part.recoveryReady.Store(true)

	r.activateRecoveryLoop()

	return nil
}

// SendMessage starts a fire-and-forget RLDP transfer. Without a caller
// deadline, the transfer uses the 10-second timeout of the reference client.
func (r *RLDP) SendMessage(ctx context.Context, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	timeout, ok := ctx.Deadline()
	if !ok {
		timeout = time.Now().Add(defaultMessageTimeout)
	}

	messageID := make([]byte, 32)
	if _, err := rand.Read(messageID); err != nil {
		return fmt.Errorf("failed to generate message id: %w", err)
	}

	data, err := tl.Serialize(Message{
		ID:   messageID,
		Data: payload,
	}, true)
	if err != nil {
		return fmt.Errorf("failed to serialize message: %w", err)
	}

	transferID := make([]byte, 32)
	if _, err = rand.Read(transferID); err != nil {
		return fmt.Errorf("failed to generate transfer id: %w", err)
	}

	if err = r.startTransfer(ctx, transferID, data, timeout.UnixMilli()); err != nil {
		return fmt.Errorf("failed to send message: %w", err)
	}

	return nil
}

func (r *RLDP) DoQuery(ctx context.Context, maxAnswerSize uint64, query, result tl.Serializable) error {
	qid := make([]byte, 32)
	_, err := rand.Read(qid)
	if err != nil {
		return err
	}

	res := make(chan AsyncQueryResult, 1)

	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}

	if err = r.DoQueryAsync(ctx, maxAnswerSize, qid, query, res); err != nil {
		return fmt.Errorf("failed to do query: %w", err)
	}

	select {
	case resp := <-res:
		var ans any
		if _, err = tl.ParseNoCopy(&ans, resp.ResultBytes, true); err != nil {
			return fmt.Errorf("failed to parse query response: %w", err)
		}

		if err = setQueryResult(result, ans); err != nil {
			return fmt.Errorf("failed to decode query response: %w", err)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("response deadline exceeded, err: %w", ctx.Err())
	}
}

type AsyncQueryResult struct {
	QueryID     []byte
	ResultBytes []byte
}

func (r *RLDP) DoQueryAsync(ctx context.Context, maxAnswerSize uint64, id []byte, query tl.Serializable, result chan<- AsyncQueryResult) error {
	if len(id) != 32 {
		return errors.New("invalid id")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	closerCtx := r.adnl.GetCloserCtx()
	if closerCtx.Err() != nil {
		return adnl.ErrPeerConnClosed
	}

	now := time.Now()
	timeout, ok := ctx.Deadline()
	if !ok {
		timeout = now.Add(15 * time.Second)
	}

	q := &Query{
		ID:            id,
		MaxAnswerSize: maxAnswerSize,
		Timeout:       uint32(timeout.Unix()),
		Data:          query,
	}

	if uxMin := now.Unix() + 2; int64(q.Timeout) < uxMin {
		// because timeout in seconds, we should add some to avoid an early drop
		q.Timeout = uint32(uxMin)
	}

	data, err := tl.Serialize(q, true)
	if err != nil {
		return fmt.Errorf("failed to serialize query: %w", err)
	}

	transferId := make([]byte, 32)
	_, err = rand.Read(transferId)
	if err != nil {
		return err
	}
	reverseId := reverseTransferId(transferId)

	deadlineMS := timeout.UnixMilli()
	request := &activeRequest{
		id:                 string(q.ID),
		transferID:         transferId,
		expectedTransferID: [32]byte(reverseId),
		deadline:           deadlineMS,
		maxAnswerSize:      maxAnswerSize,
		result:             result,
		done:               ctx.Done(),
	}

	r.mx.Lock()
	if r.closed || closerCtx.Err() != nil {
		r.mx.Unlock()
		return adnl.ErrPeerConnClosed
	}
	if _, ok := r.activeRequests[request.id]; ok {
		r.mx.Unlock()
		return fmt.Errorf("query %s is already active", hex.EncodeToString(id))
	}
	startRequestCleaner := len(r.activeRequests) == 0
	r.activeRequests[request.id] = request
	r.expectedTransfers[request.expectedTransferID] = request
	r.mx.Unlock()
	if startRequestCleaner {
		r.activateRequestCleanupLoop()
	}

	if err = r.startTransfer(ctx, transferId, data, int64(q.Timeout)*1000); err != nil {
		if answered := r.cancelActiveRequest(request); answered {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}

		return fmt.Errorf("failed to send query parts: %w", err)
	}

	r.mx.RLock()
	active := r.activeRequests[request.id] == request
	answered := request.answered
	r.mx.RUnlock()
	if !active {
		r.mx.Lock()
		transfer := r.activeTransfers[string(request.transferID)]
		if transfer != nil {
			delete(r.activeTransfers, string(request.transferID))
		}
		r.mx.Unlock()
		if transfer != nil {
			r.finishOutboundTransfer(transfer, outboundTransferCanceled)
		}
	}
	if answered {
		return nil
	}
	if err := ctx.Err(); err != nil {
		if answered := r.cancelActiveRequest(request); answered {
			return nil
		}
		return err
	}
	if !active {
		if time.Now().UnixMilli() >= deadlineMS {
			return context.DeadlineExceeded
		}
		return context.Canceled
	}

	return nil
}

func (r *RLDP) deleteActiveRequestLocked(request *activeRequest) *activeTransfer {
	transfer := r.activeTransfers[string(request.transferID)]
	delete(r.activeRequests, request.id)
	delete(r.activeTransfers, string(request.transferID))
	delete(r.expectedTransfers, request.expectedTransferID)
	r.rememberCancelledTransferLocked(request.expectedTransferID, request.deadline)
	return transfer
}

// rememberCancelledTransferLocked records the answer transfer id of a request
// that no longer has a consumer, so late parts are absorbed instead of failing
// as oversized unexpected transfers. Called with r.mx held for writing.
func (r *RLDP) rememberCancelledTransferLocked(id [32]byte, deadlineMS int64) {
	nowMS := time.Now().UnixMilli()

	// The sweep is O(len(map)) and this runs under the write lock that the
	// per-symbol receive path also needs, so it must not run on every insert:
	// deleteActiveRequestLocked is called for every ANSWERED query too, not
	// only cancelled ones, so at a few hundred queries a second the map holds
	// thousands of entries for a whole query deadline and a per-insert sweep
	// would rescan all of them each time. Records expire on a timer, so
	// sweeping at most once per grace period loses nothing but the memory of
	// entries that are already being ignored by the expiry check on lookup.
	if len(r.cancelledTransfers) >= cancelledTransferSweepMin && nowMS >= r.cancelledSweepAtMS {
		for key, record := range r.cancelledTransfers {
			if record.expireAtMS <= nowMS {
				delete(r.cancelledTransfers, key)
			}
		}
		r.cancelledSweepAtMS = nowMS + cancelledTransferSweepInterval.Milliseconds()
	}
	if len(r.cancelledTransfers) >= cancelledTransferHardLimit {
		return
	}

	expireAtMS := deadlineMS
	if expireAtMS < nowMS {
		expireAtMS = nowMS
	}
	r.cancelledTransfers[id] = &cancelledTransfer{
		expireAtMS: expireAtMS + cancelledTransferGrace.Milliseconds(),
	}
}

// Throttle duplicate Complete replies per completed or cancelled transfer.
func (r *RLDP) replyTransferComplete(lastComplete *atomic.Int64, part *MessagePart, isV2 bool, tm time.Time) {
	nowMS := tm.UnixMilli()
	lastMS := lastComplete.Load()
	if lastMS+cancelledTransferCompleteThrottle.Milliseconds() > nowMS {
		return
	}
	if !lastComplete.CompareAndSwap(lastMS, nowMS) {
		return
	}

	var complete tl.Serializable = Complete{
		TransferID: bytes.Clone(part.TransferID),
		Part:       part.Part,
	}
	if isV2 {
		complete = CompleteV2(complete.(Complete))
	}
	_ = r.adnl.SendCustomMessage(context.Background(), complete)
}

func (r *RLDP) cancelActiveRequest(request *activeRequest) bool {
	timedOut := time.Now().UnixMilli() >= request.deadline

	r.mx.Lock()
	if r.activeRequests[request.id] != request {
		answered := request.answered
		r.mx.Unlock()
		return answered
	}

	transfer := r.deleteActiveRequestLocked(request)
	stream := r.recvStreams[request.expectedTransferID]
	if stream != nil {
		delete(r.recvStreams, request.expectedTransferID)
	}
	r.mx.Unlock()
	if transfer != nil {
		outcome := outboundTransferCanceled
		if timedOut {
			outcome = outboundTransferTimedOut
		}
		r.finishOutboundTransfer(transfer, outcome)
	}
	if stream != nil {
		outcome := inboundStreamCanceled
		if timedOut {
			outcome = inboundStreamExpired
		}
		r.retireInboundStream(stream, outcome)
	}
	return false
}

func (r *RLDP) closeState() {
	r.mx.Lock()
	if r.closed {
		r.mx.Unlock()
		return
	}

	r.closed = true
	transfers := make([]*activeTransfer, 0, len(r.activeTransfers))
	for _, transfer := range r.activeTransfers {
		transfers = append(transfers, transfer)
	}
	streams := make([]*decoderStream, 0, len(r.recvStreams))
	for _, stream := range r.recvStreams {
		streams = append(streams, stream)
	}
	clear(r.activeRequests)
	clear(r.activeTransfers)
	clear(r.expectedTransfers)
	clear(r.cancelledTransfers)
	clear(r.recvStreams)
	completed := r.completedTransfers
	r.completedTransfers = nil
	r.mx.Unlock()

	for _, receipt := range completed {
		releaseInboundReceipt(receipt.admissionIP)
	}

	for _, transfer := range transfers {
		r.finishOutboundTransfer(transfer, outboundTransferCanceled)
	}
	busyStreams := make([]*decoderStream, 0, len(streams))
	for _, stream := range streams {
		if !r.tryRetireInboundStream(stream, inboundStreamCanceled) {
			busyStreams = append(busyStreams, stream)
		}
	}
	if len(busyStreams) > 0 {
		go func() {
			for _, stream := range busyStreams {
				r.retireInboundStream(stream, inboundStreamCanceled)
			}
		}()
	}
}

func (r *RLDP) waitQueryResult(request *activeRequest, result AsyncQueryResult) {
	wait := time.Until(time.UnixMilli(request.deadline))
	if wait <= 0 {
		return
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()

	select {
	case request.result <- result:
	case <-request.done:
	case <-r.adnl.GetCloserCtx().Done():
	case <-timer.C:
	}
}

func (r *RLDP) SendAnswer(ctx context.Context, maxAnswerSize uint64, timeoutAt uint32, queryId, toTransferId []byte, answer tl.Serializable) error {
	data, err := serializeAnswer(queryId, answer)
	if err != nil {
		return fmt.Errorf("failed to serialize answer: %w", err)
	}

	if uint64(len(data)) > maxAnswerSize {
		return fmt.Errorf("too big answer for that client, client wants no more than %d bytes", maxAnswerSize)
	}

	timeout, ok := ctx.Deadline()
	if !ok {
		timeout = time.Now().Add(15 * time.Second)
	}
	tm := timeout.Unix()

	if int64(timeoutAt) < tm {
		tm = int64(timeoutAt)
	}

	if minT := time.Now().Unix() + 1; tm < minT {
		// give at least 1 sec in case of a clock problem
		tm = minT
	}

	if err = r.startTransfer(ctx, reverseTransferId(toTransferId), data, tm*1000); err != nil {
		return fmt.Errorf("failed to send partitioned answer: %w", err)
	}

	return nil
}

func reverseTransferId(id []byte) []byte {
	rev := make([]byte, 32)
	copy(rev, id)
	for i := range rev {
		rev[i] ^= 0xFF
	}
	return rev
}
