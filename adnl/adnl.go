package adnl

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/xssnick/tonutils-go/adnl/keys"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/xssnick/tonutils-go/adnl/address"
	"github.com/xssnick/tonutils-go/tl"
)

const (
	_FlagFrom                uint32 = 0x1
	_FlagFromShort           uint32 = 0x2
	_FlagOneMessage          uint32 = 0x4
	_FlagMultipleMessages    uint32 = 0x8
	_FlagAddress             uint32 = 0x10
	_FlagPriorityAddress     uint32 = 0x20
	_FlagSeqno               uint32 = 0x40
	_FlagConfirmSeqno        uint32 = 0x80
	_FlagRecvAddrListVer     uint32 = 0x100
	_FlagRecvPriorityAddrVer uint32 = 0x200
	_FlagReinitDate          uint32 = 0x400
	_FlagSignature           uint32 = 0x800
	_FlagPriority            uint32 = 0x1000
	_FlagAll                 uint32 = 0x1fff
)

const BasePayloadMTU = 1024
const HugePacketMaxSz = 1024*8 + 128
const packetReplayWindowSize = 1024
const respondWithNopDelay = 1500 * time.Millisecond
const idleReinitTimeout = 120 * time.Second
const idleReinitSilence = 5 * time.Second
const idleReinitScheduleDelay = 10 * time.Second
const idleReinitRetryMinDelay = 500 * time.Millisecond
const idleReinitRetryJitter = time.Second
const staleAddressListSilence = 9 * time.Minute
const staleAddressListDropDelay = time.Minute

type CustomMessageHandler func(msg *MessageCustom) error
type QueryHandler func(msg *MessageQuery) error
type DisconnectHandler func(addr string, key ed25519.PublicKey)

type channelLifecycleHandler func(ch *Channel)

type inboundPacketState struct {
	localReinit      int32
	lifecycleVersion uint64
	channel          *Channel
}

type packetPreparation struct {
	state         inboundPacketState
	respondReinit bool
	stop          bool
}

type lifecycleMessageResult struct {
	notify func()
	stale  bool
}

type PacketWriter interface {
	Write(b []byte, deadline time.Time) (n int, err error)
	Close() error
}

type ADNL struct {
	writer             PacketWriter
	ourKey             ed25519.PrivateKey
	addr               string
	prevPacketHeaderSz uint32

	closerCtx context.Context
	closeFn   context.CancelFunc

	channelPtr unsafe.Pointer

	multipart *multipartReceiver

	reinitTime                   int32
	seqno                        int64
	confirmSeqno                 int64
	dstReinit                    int32
	recvAddrVer                  int32
	recvPriorityAddrVer          int32
	ourAddrVerOnPeerSide         int32
	ourPriorityAddrVerOnPeerSide int32
	respondWithNopAfter          int64
	lastReceivedPacket           int64
	tryReinitAt                  int64
	dropAddrListAt               int64

	peerID        []byte
	peerKey       ed25519.PublicKey
	peerKeyX25519 []byte
	ourAddresses  unsafe.Pointer

	activeQueries map[queryID]chan tl.Serializable
	activePings   map[int64]chan MessagePong

	queryMx sync.Mutex
	pingMx  sync.RWMutex

	customMessageHandler atomic.Pointer[customMessageHandlers]
	queryHandler         unsafe.Pointer // QueryHandler
	onDisconnect         unsafe.Pointer // DisconnectHandler
	onChannel            func(ch *Channel)
	channelReady         channelLifecycleHandler
	channelClosed        channelLifecycleHandler

	lifecycleMx      sync.RWMutex
	lifecycleVersion uint64
	recvMx           sync.Mutex
	recvSeqnoWindow  [packetReplayWindowSize / 64]uint64
	mx               sync.RWMutex

	stats *peerStats
}

var Logger func(v ...any)

var errStaleChannel = errors.New("stale ADNL channel")
var errStaleInboundPacket = errors.New("stale ADNL inbound packet")

func (g *Gateway) initADNL() *ADNL {
	now := time.Now()
	tm := int32(now.Unix())
	closerCtx, closeFn := context.WithCancel(context.Background())
	return &ADNL{
		ourAddresses: unsafe.Pointer(&address.List{
			Version:    tm,
			ReinitDate: tm,
		}),
		reinitTime:    tm,
		ourKey:        g.key,
		closerCtx:     closerCtx,
		closeFn:       closeFn,
		multipart:     &g.multipart,
		activePings:   make(map[int64]chan MessagePong),
		activeQueries: map[queryID]chan tl.Serializable{},
		stats:         newPeerStats(now),
	}
}

func (a *ADNL) Close() {
	trigger := false

	a.mx.Lock()
	select {
	case <-a.closerCtx.Done():
	default:
		a.closeFn()
		a.multipart.drop(a)

		con := a.writer
		if con != nil {
			_ = con.Close()
		}

		trigger = true
	}
	a.mx.Unlock()

	if d := a.GetDisconnectHandler(); trigger && d != nil {
		d(a.addr, a.peerKey)
	}
}

func (a *ADNL) GetCloserCtx() context.Context {
	return a.closerCtx
}

func (c *Channel) process(buf []byte) error {
	if !c.adnl.isCurrentChannel(c) {
		return nil
	}

	data, err := c.decodePacket(buf)
	if err != nil {
		c.adnl.noteInboundError(time.Now())
		return fmt.Errorf("failed to decode packet: %w", err)
	}

	packet := getPacketContent()
	defer putPacketContent(packet)
	if err = parsePacketWithHandlers(packet, data, c.adnl.customMessageHandler.Load()); err != nil {
		c.adnl.noteInboundError(time.Now())
		return fmt.Errorf("failed to parse packet: %w", err)
	}

	err = c.adnl.processChannelPacket(c, packet, len(buf)+32)
	if err != nil {
		if errors.Is(err, errStaleChannel) {
			return nil
		}
		c.adnl.noteInboundError(time.Now())
		return fmt.Errorf("failed to process packet: %w", err)
	}
	return nil
}

func (a *ADNL) isCurrentChannel(ch *Channel) bool {
	a.lifecycleMx.RLock()
	current := (*Channel)(atomic.LoadPointer(&a.channelPtr))
	valid := current == ch && ch.ready.Load()
	a.lifecycleMx.RUnlock()

	return valid
}

func (a *ADNL) processPacket(packet *PacketContent, fromChannel bool) error {
	return a.processInboundPacket(packet, fromChannel, nil, 0)
}

func (a *ADNL) processChannelPacket(ch *Channel, packet *PacketContent, packetSize int) error {
	return a.processInboundPacket(packet, true, ch, packetSize)
}

func (a *ADNL) processInboundPacket(packet *PacketContent, fromChannel bool, ch *Channel, packetSize int) error {
	preparation, err := a.prepareInboundPacket(packet, fromChannel, ch, packetSize)
	if err != nil {
		return err
	}

	if preparation.respondReinit {
		a.lifecycleMx.RLock()
		seqno := atomic.AddInt64(&a.seqno, 1)
		buf, buildErr := a.createPacketWithOptions(seqno, rootPacketOptions{
			forceAddress:          true,
			resetPeerAddrVersions: true,
		}, MessageNop{})
		a.lifecycleMx.RUnlock()
		if buildErr != nil {
			return fmt.Errorf("failed to create packet: %w", buildErr)
		}
		if err = a.send(buf); err != nil {
			return fmt.Errorf("failed to send ping reinit: %w", err)
		}
	}
	if preparation.stop {
		return nil
	}

	for i, message := range packet.Messages {
		if isLifecycleMessage(message) {
			result, msgErr := a.processLifecycleMessage(&preparation.state, message)
			if result.notify != nil {
				result.notify()
			}
			if result.stale {
				return nil
			}
			if msgErr != nil {
				return fmt.Errorf("failed to process message %d %s: %v", i, reflect.TypeOf(message), msgErr)
			}
			continue
		}

		if !a.inboundStateCurrent(&preparation.state) {
			return nil
		}
		if err = a.processMessageWithState(&preparation.state, message); errors.Is(err, errStaleInboundPacket) {
			return nil
		} else if err != nil {
			return fmt.Errorf("failed to process message %d %s: %v", i, reflect.TypeOf(message), err)
		}
	}

	return nil
}

func (a *ADNL) prepareInboundPacket(packet *PacketContent, fromChannel bool, ch *Channel, packetSize int) (packetPreparation, error) {
	preparation := packetPreparation{}

	if ch != nil && packet.ReinitDate == nil && packet.DstReinitDate == nil {
		// Pin the channel and epoch while allowing concurrent sends.
		// recvMx serializes replay window updates between readers. Root
		// packets and reinitializations take the exclusive lock instead.
		a.lifecycleMx.RLock()
		defer a.lifecycleMx.RUnlock()
		a.recvMx.Lock()
		defer a.recvMx.Unlock()
	} else {
		a.lifecycleMx.Lock()
		defer a.lifecycleMx.Unlock()
	}

	if ch != nil {
		current := (*Channel)(atomic.LoadPointer(&a.channelPtr))
		if current != ch || !ch.ready.Load() {
			return preparation, errStaleChannel
		}

		ch.wantConfirm.Store(false)
		a.noteInboundPacket(packetSize)
	}
	a.noteReceivedPacket()

	if !fromChannel && packet.From != nil {
		if err := a.learnPeerSource(packet.From.Key); err != nil {
			return preparation, err
		}
	}

	ourReinit := atomic.LoadInt32(&a.reinitTime)
	if packet.DstReinitDate != nil && *packet.DstReinitDate > ourReinit {
		if Logger != nil {
			Logger(
				"[ADNL DEBUG] drop packet with too new dst reinit",
				"packet_reinit", packet.ReinitDateValue(),
				"packet_dst_reinit", packet.DstReinitDateValue(),
				"our_reinit", ourReinit,
			)
		}
		preparation.stop = true
		return preparation, nil
	}
	if packet.ReinitDate != nil && *packet.ReinitDate > int32(time.Now().Unix()+60) {
		if Logger != nil {
			Logger(
				"[ADNL DEBUG] drop packet with too new peer reinit",
				"packet_reinit", packet.ReinitDateValue(),
				"packet_dst_reinit", packet.DstReinitDateValue(),
			)
		}
		preparation.stop = true
		return preparation, nil
	}
	if packet.ReinitDate != nil && *packet.ReinitDate > atomic.LoadInt32(&a.dstReinit) {
		a.applyPeerReinitLocked(*packet.ReinitDate)
	}
	if packet.ReinitDate != nil && *packet.ReinitDate > 0 && *packet.ReinitDate < atomic.LoadInt32(&a.dstReinit) {
		if Logger != nil {
			Logger(
				"[ADNL DEBUG] drop packet with old peer reinit",
				"packet_reinit", packet.ReinitDateValue(),
				"peer_reinit", atomic.LoadInt32(&a.dstReinit),
			)
		}
		preparation.stop = true
		return preparation, nil
	}

	if packet.DstReinitDate != nil && *packet.DstReinitDate > 0 && *packet.DstReinitDate < atomic.LoadInt32(&a.reinitTime) {
		if Logger != nil {
			Logger(
				"[ADNL DEBUG] early reinit path",
				"packet_reinit", packet.ReinitDateValue(),
				"packet_dst_reinit", packet.DstReinitDateValue(),
				"our_reinit", atomic.LoadInt32(&a.reinitTime),
			)
		}
		if packet.ReinitDate != nil && atomic.LoadInt32(&a.dstReinit) != *packet.ReinitDate {
			atomic.StoreInt32(&a.dstReinit, *packet.ReinitDate)
			a.lifecycleVersion++
		}
		a.notePeerAddressList(packet)

		preparation.respondReinit = true
		preparation.stop = true
		return preparation, nil
	}

	if packet.ConfirmSeqno != nil {
		atomicMaxInt64(&a.stats.peerConfirmSeqno, *packet.ConfirmSeqno)
	}

	if packet.Seqno != nil && !a.acceptPacketSeqnoLocked(*packet.Seqno) {
		preparation.stop = true
		return preparation, nil
	}

	a.noteAddressListVersions(packet)
	a.notePeerAddressList(packet)

	preparation.state = inboundPacketState{
		localReinit:      atomic.LoadInt32(&a.reinitTime),
		lifecycleVersion: a.lifecycleVersion,
	}
	if ch != nil {
		preparation.state.channel = (*Channel)(atomic.LoadPointer(&a.channelPtr))
	}

	return preparation, nil
}

func (a *ADNL) acceptPacketSeqnoLocked(seqno int64) bool {
	if seqno <= 0 {
		return false
	}

	highest := atomic.LoadInt64(&a.confirmSeqno)
	if seqno > highest {
		delta := seqno - highest
		if delta >= packetReplayWindowSize {
			clear(a.recvSeqnoWindow[:])
		} else {
			// Only clear slots reused by the advancing circular window.
			// Sequential packets clear one bit; gaps clear at most 17 words.
			slot := int((highest + 1) % packetReplayWindowSize)
			for remaining := int(delta); remaining > 0; {
				bits := min(64-slot%64, remaining)
				mask := (^uint64(0) >> uint(64-bits)) << uint(slot%64)
				a.recvSeqnoWindow[slot/64] &^= mask
				remaining -= bits
				slot = (slot + bits) % packetReplayWindowSize
			}
		}
		atomic.StoreInt64(&a.confirmSeqno, seqno)
		highest = seqno
	}

	delta := highest - seqno
	if delta >= packetReplayWindowSize {
		return false
	}
	index, bit := int(seqno%packetReplayWindowSize)/64, uint64(1)<<uint(seqno%64)
	if a.recvSeqnoWindow[index]&bit != 0 {
		return false
	}
	a.recvSeqnoWindow[index] |= bit
	return true
}

func (a *ADNL) inboundStateCurrent(state *inboundPacketState) bool {
	a.lifecycleMx.RLock()
	current := a.inboundStateCurrentLocked(state)
	a.lifecycleMx.RUnlock()

	return current
}

func (a *ADNL) inboundStateCurrentLocked(state *inboundPacketState) bool {
	if atomic.LoadInt32(&a.reinitTime) != state.localReinit || a.lifecycleVersion != state.lifecycleVersion {
		return false
	}
	if state.channel != nil && (*Channel)(atomic.LoadPointer(&a.channelPtr)) != state.channel {
		return false
	}

	return true
}

func (a *ADNL) processLifecycleMessage(state *inboundPacketState, message any) (lifecycleMessageResult, error) {
	result := lifecycleMessageResult{}

	a.lifecycleMx.Lock()
	if state != nil && !a.inboundStateCurrentLocked(state) {
		result.stale = true
		a.lifecycleMx.Unlock()
		return result, nil
	}

	var err error
	switch ms := message.(type) {
	case MessageCreateChannel:
		result.notify, err = a.processCreateChannelLocked(ms)
	case MessageConfirmChannel:
		result.notify, err = a.processConfirmChannelLocked(ms)
	case MessageReinit:
		a.applyPeerReinitLocked(ms.Date)
	}

	if err == nil && state != nil {
		state.localReinit = atomic.LoadInt32(&a.reinitTime)
		state.lifecycleVersion = a.lifecycleVersion
		if state.channel != nil {
			state.channel = (*Channel)(atomic.LoadPointer(&a.channelPtr))
		}
	}
	a.lifecycleMx.Unlock()

	return result, err
}

func (a *ADNL) processCreateChannelLocked(ms MessageCreateChannel) (func(), error) {
	a.mx.Lock()
	ch := (*Channel)(atomic.LoadPointer(&a.channelPtr))

	var err error
	var key ed25519.PrivateKey
	initDate := int32(time.Now().Unix())
	if ch != nil {
		if bytes.Equal(ch.peerKey, ms.Key) {
			a.mx.Unlock()
			return nil, nil
		}
		if ch.peerDate > 0 && ms.Date <= ch.peerDate {
			a.mx.Unlock()
			return nil, nil
		}
		key = ch.key
		initDate = ch.initDate
	} else {
		_, key, err = ed25519.GenerateKey(nil)
		if err != nil {
			a.mx.Unlock()
			return nil, err
		}
	}

	newChan := &Channel{
		adnl:     a,
		key:      key,
		initDate: initDate,
		peerDate: ms.Date,
	}
	newChan.wantConfirm.Store(true)
	if err = newChan.setup(ms.Key); err != nil {
		a.mx.Unlock()
		return nil, fmt.Errorf("failed to setup channel: %w", err)
	}

	atomic.StorePointer(&a.channelPtr, unsafe.Pointer(newChan))
	a.lifecycleVersion++
	onChannel := a.onChannel
	a.mx.Unlock()

	return a.channelPublishedLocked(ch, newChan, onChannel), nil
}

func (a *ADNL) processConfirmChannelLocked(ms MessageConfirmChannel) (func(), error) {
	a.mx.Lock()
	ch := (*Channel)(atomic.LoadPointer(&a.channelPtr))

	if ch == nil || !bytes.Equal(ch.key.Public().(ed25519.PublicKey), ms.PeerKey) {
		a.mx.Unlock()
		return nil, fmt.Errorf("confirmation for unknown channel %s", hex.EncodeToString(ms.PeerKey))
	}
	if bytes.Equal(ch.peerKey, ms.Key) && ch.ready.Load() {
		// When both sides create the channel at once, each has it before the
		// confirmation comes. Waiting for a channel packet instead would keep
		// both of them on root packets forever.
		if ch.wantConfirm.CompareAndSwap(true, false) {
			atomic.StoreInt64(&a.respondWithNopAfter, 0)
		}
		a.mx.Unlock()
		return nil, nil
	}
	if !bytes.Equal(ch.peerKey, ms.Key) && ch.peerDate > 0 && ms.Date <= ch.peerDate {
		a.mx.Unlock()
		return nil, nil
	}

	newChan := &Channel{
		adnl:     a,
		key:      ch.key,
		initDate: ch.initDate,
		peerDate: ms.Date,
	}
	if err := newChan.setup(ms.Key); err != nil {
		a.mx.Unlock()
		return nil, fmt.Errorf("failed to setup channel: %w", err)
	}

	atomic.StorePointer(&a.channelPtr, unsafe.Pointer(newChan))
	a.lifecycleVersion++
	// Until the peer gets a channel packet it sends only root packets, and those
	// are rate limited. Let the next message be answered without the usual delay.
	atomic.StoreInt64(&a.respondWithNopAfter, 0)
	onChannel := a.onChannel
	a.mx.Unlock()

	return a.channelPublishedLocked(ch, newChan, onChannel), nil
}

func (a *ADNL) channelPublishedLocked(old, current *Channel, onChannel func(ch *Channel)) func() {
	if old != nil && old.ready.Load() && a.channelClosed != nil {
		a.channelClosed(old)
	}
	if a.channelReady != nil {
		a.channelReady(current)
	}
	if onChannel == nil {
		return nil
	}

	return func() {
		if a.isCurrentChannel(current) {
			onChannel(current)
		}
	}
}

func isLifecycleMessage(message any) bool {
	switch message.(type) {
	case MessageCreateChannel, MessageConfirmChannel, MessageReinit:
		return true
	default:
		return false
	}
}

func (a *ADNL) processMessage(message any) error {
	return a.processMessageWithState(nil, message)
}

func (a *ADNL) processMessageWithState(state *inboundPacketState, message any) error {
	if isLifecycleMessage(message) {
		result, err := a.processLifecycleMessage(state, message)
		if result.notify != nil {
			result.notify()
		}
		if result.stale {
			return errStaleInboundPacket
		}
		return err
	}

	switch ms := message.(type) {
	case MessagePong:
		a.pingMx.RLock()
		ch := a.activePings[ms.Value]
		a.pingMx.RUnlock()

		if ch != nil {
			select {
			case ch <- ms:
			default:
			}
		}
	case MessagePing:
		buf, err := a.buildRequest(MessagePong{Value: ms.Value})
		if err != nil {
			return fmt.Errorf("failed to build pong request: %w", err)
		}

		if err = a.send(buf); err != nil {
			return fmt.Errorf("failed to send pong: %w", err)
		}
	case MessageQuery:
		a.tryRespondWithNop()
		qh := atomic.LoadPointer(&a.queryHandler)
		if qh != nil {
			h := *(*QueryHandler)(qh)
			if err := h(&ms); err != nil {
				return fmt.Errorf("failed to handle query: %w", err)
			}
		} else if Logger != nil {
			Logger("[ADNL DEBUG] query handler is nil", hex.EncodeToString(ms.ID))
		}
	case MessageAnswer:
		a.tryRespondWithNop()
		a.processAnswer(ms.ID, ms.Data)
	case MessagePart:
		a.tryRespondWithNop()
		p, err := a.multipart.add(a, ms, time.Now())
		if errors.Is(err, errMultipartIncomplete) {
			return nil
		}
		if err != nil {
			return err
		}
		data, err := p.Build(ms.Hash)
		if err != nil {
			return fmt.Errorf("failed to build final message from parts: %w", err)
		}
		msg, rest, err := parseMessageNoCopy(data)
		if err != nil {
			return fmt.Errorf("failed to parse message from parts: %w", err)
		}
		if len(rest) != 0 {
			return fmt.Errorf("trailing data after multipart message")
		}
		if _, nested := msg.(MessagePart); nested {
			return fmt.Errorf("message part cannot be inside another part")
		}
		if err = a.processMessageWithState(state, msg); err != nil {
			return fmt.Errorf("failed to process message built from parts: %w", err)
		}
	case *borrowedCustomMessage:
		a.tryRespondWithNop()
		if err := ms.handle(ms.value); err != nil {
			return fmt.Errorf("failed to handle custom message: %w", err)
		}
	case MessageCustom:
		a.tryRespondWithNop()
		if h := a.customMessageHandler.Load(); h != nil {
			if err := h.owned(&ms); err != nil {
				return fmt.Errorf("failed to handle custom message: %w", err)
			}
		}
	case MessageNop:
	default:
		return fmt.Errorf("skipped unprocessable message of type %s", reflect.TypeOf(message).String())
	}

	return nil
}

func (a *ADNL) learnPeerSource(key ed25519.PublicKey) error {
	a.mx.Lock()
	defer a.mx.Unlock()

	if a.peerKey != nil {
		return nil
	}

	peerID, err := tl.Hash(keys.PublicKeyED25519{Key: key})
	if err != nil {
		return err
	}
	peerKeyX25519, err := keys.Ed25519PubToX25519(key)
	if err != nil {
		return err
	}

	a.peerID = peerID
	a.peerKey = key
	a.peerKeyX25519 = peerKeyX25519
	return nil
}

func (a *ADNL) applyPeerReinitLocked(date int32) {
	if date <= 0 {
		return
	}

	if atomic.LoadInt32(&a.dstReinit) >= date {
		return
	}
	atomic.StoreInt32(&a.dstReinit, date)

	a.mx.Lock()
	ch := (*Channel)(atomic.LoadPointer(&a.channelPtr))
	if ch != nil {
		pending := &Channel{
			adnl:     a,
			key:      ch.key,
			initDate: ch.initDate,
		}
		atomic.StorePointer(&a.channelPtr, unsafe.Pointer(pending))
	}
	a.mx.Unlock()

	a.lifecycleVersion++
	atomic.StoreInt64(&a.confirmSeqno, 0)
	clear(a.recvSeqnoWindow[:])
	a.stats.peerConfirmSeqno.Store(0)
	atomic.StoreInt32(&a.ourAddrVerOnPeerSide, 0)
	atomic.StoreInt32(&a.ourPriorityAddrVerOnPeerSide, 0)
	a.stats.notePeerReinit(time.Now())

	if ch != nil && ch.ready.Load() && a.channelClosed != nil {
		a.channelClosed(ch)
	}
}

func (a *ADNL) noteAddressListVersions(packet *PacketContent) {
	if packet.RecvAddrListVersion != nil {
		atomicMaxInt32(&a.ourAddrVerOnPeerSide, *packet.RecvAddrListVersion)
	}
	if packet.RecvPriorityAddrListVersion != nil {
		atomicMaxInt32(&a.ourPriorityAddrVerOnPeerSide, *packet.RecvPriorityAddrListVersion)
	}
}

func (a *ADNL) notePeerAddressList(packet *PacketContent) {
	if packet.Address != nil {
		atomicMaxInt32(&a.recvAddrVer, packet.Address.Version)
	}
	if packet.PriorityAddress != nil {
		atomicMaxInt32(&a.recvPriorityAddrVer, packet.PriorityAddress.Version)
	}
}

func atomicMaxInt32(ptr *int32, value int32) {
	for {
		current := atomic.LoadInt32(ptr)
		if value <= current {
			return
		}
		if atomic.CompareAndSwapInt32(ptr, current, value) {
			return
		}
	}
}

func atomicMaxInt64(ptr *atomic.Int64, value int64) {
	for {
		current := ptr.Load()
		if value <= current {
			return
		}
		if ptr.CompareAndSwap(current, value) {
			return
		}
	}
}

func (a *ADNL) SetCustomMessageHandler(handler func(msg *MessageCustom) error) {
	if handler == nil {
		a.customMessageHandler.Store(nil)
		return
	}
	a.customMessageHandler.Store(&customMessageHandlers{owned: handler})
}

func (a *ADNL) SetQueryHandler(handler func(msg *MessageQuery) error) {
	atomic.StorePointer(&a.queryHandler, unsafe.Pointer(&handler))
}

func (a *ADNL) GetQueryHandler() func(msg *MessageQuery) error {
	h := atomic.LoadPointer(&a.queryHandler)
	if h == nil {
		return nil
	}
	return *(*QueryHandler)(h)
}

func (a *ADNL) SetDisconnectHandler(handler func(addr string, key ed25519.PublicKey)) {
	atomic.StorePointer(&a.onDisconnect, unsafe.Pointer(&handler))
}

func (a *ADNL) GetDisconnectHandler() func(addr string, key ed25519.PublicKey) {
	d := (*DisconnectHandler)(atomic.LoadPointer(&a.onDisconnect))
	if d == nil {
		return nil
	}
	return *d
}

func (a *ADNL) SetChannelReadyHandler(handler func(ch *Channel)) {
	a.mx.Lock()
	a.onChannel = handler
	a.mx.Unlock()
}

func (a *ADNL) RemoteAddr() string {
	return a.addr
}

func (a *ADNL) processAnswer(id []byte, query any) {
	queryID, okID := encodeQueryID(id)
	if !okID {
		return
	}

	a.queryMx.Lock()
	res, ok := a.activeQueries[queryID]
	if ok {
		delete(a.activeQueries, queryID)
	}
	a.queryMx.Unlock()

	if ok {
		if res != nil { // nil means - we did query, but dont want response
			res <- query
		}
	} else {
		// Logger("unknown response with id", id, a.addr, reflect.TypeOf(query).String())
	}
}

func (a *ADNL) SendCustomMessage(ctx context.Context, req tl.Serializable) error {
	// Frame the outer constructor directly, just as PrepareCustomMessageParts
	// does. The inner value still uses the registered TL serializer.
	body := getMessageBuild()
	if err := appendCustomMessage(body, req); err != nil {
		putMessageBuild(body)
		return fmt.Errorf("failed to send custom message: %w", err)
	}
	err := a.sendCustomMessage(ctx, body.Bytes())
	putMessageBuild(body)
	return err
}

// PreparedCustomMessage is an adnl.message.custom serialized to its wire form
// once, for delivery to any number of peers through SendPreparedCustomMessage.
// A broadcast part relayed to five peers used to be serialized five times; the
// prepared form is built once and only the per-peer packet (seqno, random
// padding, channel encryption) is produced per send. It is immutable after
// creation and safe to share between goroutines.
type PreparedCustomMessage struct {
	wire []byte
}

// PrepareCustomMessage serializes data exactly as SendCustomMessage does.
func PrepareCustomMessage(data tl.Serializable) (*PreparedCustomMessage, error) {
	wire, err := tl.Serialize(&MessageCustom{Data: data}, true)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare custom message: %w", err)
	}
	return &PreparedCustomMessage{wire: wire}, nil
}

// PrepareCustomMessageParts frames the concatenation of parts, each already a
// boxed TL object, as an adnl.message.custom. It yields the bytes
// SendCustomMessage would build for a []tl.Serializable of those objects, with
// no serialization pass over them.
func PrepareCustomMessageParts(parts ...[]byte) *PreparedCustomMessage {
	size := 4 + 8 // constructor plus the widest bytes header
	for _, part := range parts {
		size += len(part)
	}
	wire := make([]byte, 0, size+3) // plus alignment padding

	wire = binary.LittleEndian.AppendUint32(wire, _MessageCustomID)
	from := len(wire)
	wire = append(wire, 0, 0, 0, 0)
	for _, part := range parts {
		wire = append(wire, part...)
	}
	wire = tl.RemapSliceAsTLBytes(wire, from)
	return &PreparedCustomMessage{wire: wire}
}

// Wire returns the serialized adnl.message.custom. It must not be modified.
func (m *PreparedCustomMessage) Wire() []byte {
	return m.wire
}

// PreparedCustomMessageSender is implemented by transports that deliver a
// PreparedCustomMessage without serializing it again.
type PreparedCustomMessageSender interface {
	SendPreparedCustomMessage(ctx context.Context, msg *PreparedCustomMessage) error
}

var ErrPreparedCustomMessageUnsupported = errors.New("transport does not support prepared custom messages")

// SendPreparedCustomMessage sends a message prepared by PrepareCustomMessage
// or PrepareCustomMessageParts. It splits, packs and encrypts
// exactly as SendCustomMessage does; only the serialization is skipped.
func (a *ADNL) SendPreparedCustomMessage(ctx context.Context, msg *PreparedCustomMessage) error {
	if msg == nil || len(msg.wire) == 0 {
		return fmt.Errorf("failed to send custom message: empty prepared message")
	}
	return a.sendCustomMessage(ctx, msg.wire)
}

func (a *ADNL) sendCustomMessage(ctx context.Context, wire []byte) error {
	var p syncPacket
	var queued *syncPacket
	if w, ok := a.writer.(*clientConn); ok && w.queue != nil {
		queued = &p
		if w.queue.batch != nil && ctx != nil {
			p.more, _ = ctx.Value(morePacketsKey{}).(bool)
		}
	}

	packet, packets, err := a.buildRequestMaySplitWire(wire, false, queued)
	if err != nil {
		return fmt.Errorf("failed to send custom message: %w", err)
	}

	if packet != nil {
		p.buf = packet
		if err = a.sendPacket(p); err != nil {
			return fmt.Errorf("failed to send custom packet: %w", err)
		}
	} else {
		for _, packet := range packets {
			if err = a.send(packet); err != nil {
				return fmt.Errorf("failed to send custom packet: %w", err)
			}
		}
	}
	return nil
}

func (a *ADNL) SendNop(_ context.Context) error {
	packet, err := a.buildRequest(MessageNop{})
	if err != nil {
		return fmt.Errorf("failed to build nop packet: %w", err)
	}
	if err = a.send(packet); err != nil {
		return fmt.Errorf("failed to send nop packet: %w", err)
	}
	return nil
}

func (a *ADNL) tryRespondWithNop() {
	if err := a.respondWithNop(); err != nil && Logger != nil {
		Logger("failed to send nop response:", err.Error())
	}
}

func (a *ADNL) respondWithNop() error {
	now := time.Now()
	until := atomic.LoadInt64(&a.respondWithNopAfter)
	if until > now.UnixNano() {
		return nil
	}
	if !atomic.CompareAndSwapInt64(&a.respondWithNopAfter, until, now.Add(respondWithNopDelay).UnixNano()) {
		return nil
	}

	packet, err := a.buildRequest(MessageNop{})
	if err != nil {
		return fmt.Errorf("failed to build nop response packet: %w", err)
	}
	return a.send(packet)
}

func (a *ADNL) Ping(ctx context.Context) (time.Duration, error) {
	val := time.Now().UnixNano()
	ch := make(chan MessagePong, 1)
	a.pingMx.Lock()
	a.activePings[val] = ch
	a.pingMx.Unlock()

	defer func() {
		a.pingMx.Lock()
		delete(a.activePings, val)
		a.pingMx.Unlock()
	}()

	for {
		req, err := a.buildRequest(MessagePing{
			Value: val,
		})
		if err != nil {
			return 0, err
		}

		try, cancel := context.WithTimeout(ctx, 1*time.Second)

		if err = a.send(req); err != nil {
			cancel()
			return 0, fmt.Errorf("failed to send ping packet: %w", err)
		}

		select {
		case <-ctx.Done():
			cancel()
			return 0, ctx.Err()
		case <-ch:
			cancel()
			return time.Since(time.Unix(0, val)), nil
		case <-try.Done():
			cancel()
			if err := ctx.Err(); err != nil {
				return 0, err
			}
			continue
		}
	}
}

func (a *ADNL) Query(ctx context.Context, req, result tl.Serializable) error {
	q, err := createQueryMessage(req)
	if err != nil {
		return fmt.Errorf("failed to create query message: %w", err)
	}

	res := make(chan tl.Serializable, 1)
	reqID, okID := encodeQueryID(q.ID)
	if !okID {
		return fmt.Errorf("invalid query id size")
	}

	a.queryMx.Lock()
	a.activeQueries[reqID] = res
	a.queryMx.Unlock()

	defer func() {
		a.queryMx.Lock()
		delete(a.activeQueries, reqID)
		a.queryMx.Unlock()
	}()

	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()

	for {
		packet, packets, err := a.buildRequestMaySplit(q, false)
		if err != nil {
			return fmt.Errorf("request failed: %w", err)
		}

		if packet != nil {
			if err = a.send(packet); err != nil {
				return fmt.Errorf("failed to send query packet 0: %w", err)
			}
		} else {
			for i, packet := range packets {
				if err = a.send(packet); err != nil {
					return fmt.Errorf("failed to send query packet %d: %w", i, err)
				}
			}
		}

		select {
		case resp := <-res:
			if err, ok := resp.(error); ok {
				return err
			}
			dst, src := reflect.ValueOf(result).Elem(), reflect.ValueOf(resp)
			if !src.IsValid() || !src.Type().AssignableTo(dst.Type()) {
				return fmt.Errorf("unexpected query response type %T, want %s", resp, dst.Type())
			}
			dst.Set(src)
			return nil
		case <-ctx.Done():
			return fmt.Errorf("deadline exceeded, addr %s %s, err: %w", a.addr, hex.EncodeToString(a.peerKey), ctx.Err())
		case <-timer.C:
			timer.Reset(250 * time.Millisecond)
		}
	}
}

func (a *ADNL) Answer(ctx context.Context, queryID []byte, result tl.Serializable) error {
	packet, packets, err := a.buildRequestMaySplit(&MessageAnswer{
		ID:   queryID,
		Data: result,
	}, false)
	if err != nil {
		return fmt.Errorf("send answer  failed: %w", err)
	}

	if packet != nil {
		if err = a.send(packet); err != nil {
			return fmt.Errorf("failed to send answer: %w", err)
		}
	} else {
		for _, packet := range packets {
			if err = a.send(packet); err != nil {
				return fmt.Errorf("failed to send answer: %w", err)
			}
		}
	}
	return nil
}

const MaxMTU = 1500 - 40 - 8 // max is for ipv6 over ethernet

func (a *ADNL) buildRequestMaySplit(req tl.Serializable, useBase bool) (packet []byte, packets [][]byte, err error) {
	// The body is only read to be copied into the packets built below, and
	// every one of those is copied out of its own staging buffer, so nothing
	// outlives this call and the buffer can go back to the pool.
	body := getMessageBuild()
	defer putMessageBuild(body)

	msg, err := tl.Serialize(req, true, body)
	if err != nil {
		return nil, nil, err
	}

	return a.buildRequestMaySplitWire(msg, useBase, nil)
}

// buildRequestMaySplitWire builds the packet, or the multipart packets, for a
// message already in boxed wire form. msg is only read: the split parts alias
// it and every packet copies it, so a shared PreparedCustomMessage may be
// passed straight in. If queued is supplied, a single channel datagram can
// transfer ownership of the staging buffer to the native UDP writer.
func (a *ADNL) buildRequestMaySplitWire(msg []byte, useBase bool, queued *syncPacket) (packet []byte, packets [][]byte, err error) {
	mtu := BasePayloadMTU
	var headerSz uint32
	if !useBase { // useBase is true when packet is oversize, and we rebuild it with lower MTU
		headerSz = atomic.LoadUint32(&a.prevPacketHeaderSz)
		if headerSz > 0 {
			// trying to extend mtu to send use all possible mtu
			mtu = (MaxMTU - 32 - 64) - int(headerSz)
		}
	}
	if mtu <= 0 {
		return nil, nil, ErrPacketBiggerThanMTU
	}

	if len(msg) > mtu {
		if len(msg) > HugePacketMaxSz {
			return nil, nil, fmt.Errorf("too big message payload")
		}
		if headerSz > 0 {
			const channelPrefixSize = 32 + 32         // channel id and checksum
			const partHeaderSize = 4 + 32 + 4 + 4 + 4 // constructor, hash, size, offset, TL bytes header
			const randomPaddingGrowth = 2 * (15 - 7)  // rand1 and rand2 can each grow by 8 bytes

			// Account for MessagePart framing and the largest next packet header.
			// Align the payload so TL's final-part padding also fits the budget.
			mtu = (MaxMTU - channelPrefixSize - int(headerSz) - partHeaderSize - randomPaddingGrowth) &^ 3
			if mtu <= 0 {
				return nil, nil, ErrPacketBiggerThanMTU
			}
		}

		parts := splitMessage(msg, mtu)
		packets = make([][]byte, 0, len(parts))
		for i, part := range parts {
			buf, err := a.buildRequest(part)
			if err != nil {
				return nil, nil, fmt.Errorf("filed to build message part %d, err: %w", i, err)
			}
			if len(buf) > MaxMTU {
				if !useBase {
					// Rebuild before any part is sent so every packet uses the same split.
					return a.buildRequestMaySplitWire(msg, true, queued)
				}
				return nil, nil, ErrPacketBiggerThanMTU
			}
			packets = append(packets, buf)
		}
		return nil, packets, nil
	}

	buf, err := a.buildRequestMessage(nil, msg, queued)
	if err != nil {
		return nil, nil, fmt.Errorf("filed to build message, err: %w", err)
	}
	if len(buf) > MaxMTU {
		if !useBase {
			return a.buildRequestMaySplitWire(msg, true, queued)
		}
		return nil, nil, ErrPacketBiggerThanMTU
	}
	return buf, nil, nil
}

func (a *ADNL) buildRequest(req tl.Serializable) (buf []byte, err error) {
	return a.buildRequestMessage(req, nil, nil)
}

func (a *ADNL) buildRequestMessage(req tl.Serializable, wire []byte, queued *syncPacket) (buf []byte, err error) {
	a.lifecycleMx.RLock()
	defer a.lifecycleMx.RUnlock()

	seqno := atomic.AddInt64(&a.seqno, 1)

	ch := (*Channel)(atomic.LoadPointer(&a.channelPtr))
	channelReady := ch != nil && ch.ready.Load()
	forceRoot := false
	rootOpts := rootPacketOptions{}
	if channelReady {
		forceRoot, rootOpts = a.rootReinitOptions(time.Now())
	}

	if channelReady && !forceRoot && !ch.wantConfirm.Load() {
		// channel is active
		if wire != nil {
			buf, err = ch.createPacketRaw(seqno, wire, queued)
		} else {
			buf, err = ch.createPacket(seqno, req)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to create packet: %w", err)
		}
		return buf, nil
	}

	if wire != nil {
		req = tl.Raw(wire)
	}

	if channelReady && !forceRoot {
		// if client not yet received confirmation - we will send it till his first packet in channel
		chMsg := &MessageConfirmChannel{
			Key:     ch.key.Public().(ed25519.PublicKey),
			PeerKey: ch.peerKey,
			Date:    ch.initDate,
		}

		buf, err = a.createPacket(seqno, chMsg, req)
		if err != nil {
			return nil, fmt.Errorf("failed to create packet: %w", err)
		}
		return buf, nil
	}
	if channelReady && forceRoot {
		buf, err = a.createPacketWithOptions(seqno, rootOpts, req)
		if err != nil {
			return nil, fmt.Errorf("failed to create reinit packet: %w", err)
		}
		return buf, nil
	}

	// if it is not exists, we will create it,
	if ch == nil {
		a.mx.Lock()
		ch = (*Channel)(atomic.LoadPointer(&a.channelPtr))
		if ch == nil {
			_, key, keyErr := ed25519.GenerateKey(nil)
			if keyErr != nil {
				a.mx.Unlock()
				return nil, keyErr
			}

			ch = &Channel{
				adnl:     a,
				key:      key,
				initDate: int32(time.Now().Unix()),
			}
			atomic.StorePointer(&a.channelPtr, unsafe.Pointer(ch))
		}
		a.mx.Unlock()
	}

	// if it is pending, we will send creation (can be sent multiple times, it is ok)
	chMsg := &MessageCreateChannel{
		Key:  ch.key.Public().(ed25519.PublicKey),
		Date: ch.initDate,
	}

	buf, err = a.createPacket(seqno, chMsg, req)
	if err != nil {
		return nil, fmt.Errorf("failed to create packet: %w", err)
	}

	return buf, nil
}

var ErrPacketBiggerThanMTU = fmt.Errorf("packet bigger than MTU")

func (a *ADNL) send(buf []byte) error {
	return a.sendPacket(syncPacket{buf: buf})
}

func (a *ADNL) sendPacket(p syncPacket) error {
	size := len(p.buf)
	if size > MaxMTU {
		p.release()
		return ErrPacketBiggerThanMTU
	}

	var n int
	var err error
	if p.owner != nil {
		n, err = a.writer.(*clientConn).writePacket(p)
		if err != nil {
			// A failed enqueue did not pass ownership to the UDP writer.
			p.release()
		}
	} else {
		n, err = a.writer.Write(p.buf, time.Time{})
	}

	if err != nil {
		return a.packetWriteError(err)
	} else if n != size {
		a.stats.noteOutboundError(time.Now())
		return fmt.Errorf("not full packet was written")
	}

	now := time.Now()
	a.stats.noteOutboundPacket(size, now)
	atomic.StoreInt64(&a.respondWithNopAfter, now.Add(respondWithNopDelay).UnixNano())
	return nil
}

func (a *ADNL) packetWriteError(err error) error {
	if errors.Is(err, ErrNetworkDisabled) {
		// A local policy change is not a peer failure. The same identity
		// may still have a working QUIC path while UDP is paused.
		return err
	}
	a.stats.noteOutboundError(time.Now())
	// A missing UDP endpoint can later be learned for a QUIC-only identity.
	// Similarly, a write timeout can be transient during network overload.
	if !errors.Is(err, ErrNoUDPAddress) && !strings.Contains(err.Error(), "i/o timeout") {
		// it should trigger disconnect handler in read routine
		a.Close()
	}
	return err
}

func decodePacket(key ed25519.PrivateKey, packet []byte) ([]byte, error) {
	if len(packet) < 64 {
		return nil, ErrTooShortData
	}

	pub := packet[0:32]
	checksum := packet[32:64]
	data := packet[64:]

	key, err := keys.SharedKey(key, pub)
	if err != nil {
		return nil, err
	}

	if err = keys.XORSharedStream(data, data, key, checksum); err != nil {
		return nil, err
	}

	hash := sha256.Sum256(data)
	if !bytes.Equal(hash[:], checksum) {
		return nil, errors.New("invalid checksum of packet")
	}

	return data, nil
}

func (a *ADNL) SetAddresses(list address.List) {
	listCopy := address.CloneList(&list)

	for {
		current := (*address.List)(atomic.LoadPointer(&a.ourAddresses))
		// Reinit publishes the refreshed list before the packet epoch. Keep
		// that epoch when an address update races with the publication.
		listCopy.ReinitDate = max(atomic.LoadInt32(&a.reinitTime), current.ReinitDate)
		listCopy.Version = max(list.Version, listCopy.ReinitDate)
		if list.ReinitDate < current.ReinitDate && listCopy.Version <= current.Version {
			// An update from the gateway's older epoch must invalidate a peer's
			// acknowledgement of the list already refreshed by Reinit.
			listCopy.Version = current.Version + 1
		}
		if atomic.CompareAndSwapPointer(&a.ourAddresses, unsafe.Pointer(current), unsafe.Pointer(listCopy)) {
			return
		}
	}
}

func (a *ADNL) GetAddressList() address.List {
	ourAddr := (*address.List)(atomic.LoadPointer(&a.ourAddresses))
	if ourAddr == nil {
		return address.List{}
	}
	return *address.CloneList(ourAddr)
}

func (a *ADNL) GetID() []byte {
	return append([]byte{}, a.peerID...)
}

func (a *ADNL) GetPubKey() ed25519.PublicKey {
	return append(ed25519.PublicKey{}, a.peerKey...)
}

func (a *ADNL) Reinit() {
	a.lifecycleMx.Lock()
	tm := int32(time.Now().Unix())
	if current := atomic.LoadInt32(&a.reinitTime); tm <= current {
		// Resetting seqnos without advancing the epoch makes the peer reject
		// the new low seqnos as duplicates.
		tm = current + 1
	}

	// The advertised address list must carry the same reinit epoch as the
	// packets: C++ overwrites the list's reinit date with the local epoch on
	// every local list update (AdnlLocalId), and its update_addr_list drops
	// any received list whose reinit date is older than the epoch it already
	// learned from packet headers. Without this refresh a peer that saw our
	// new packet epoch would reject every address list we send afterwards.
	for {
		current := (*address.List)(atomic.LoadPointer(&a.ourAddresses))
		refreshed := address.CloneList(current)
		if refreshed == nil {
			refreshed = &address.List{}
		}
		refreshed.ReinitDate = tm
		if refreshed.Version < tm {
			refreshed.Version = tm
		}
		if atomic.CompareAndSwapPointer(&a.ourAddresses, unsafe.Pointer(current), unsafe.Pointer(refreshed)) {
			break
		}
	}

	a.mx.Lock()
	ch := (*Channel)(atomic.LoadPointer(&a.channelPtr))
	atomic.StorePointer(&a.channelPtr, nil)
	a.mx.Unlock()

	a.lifecycleVersion++
	atomic.StoreInt32(&a.reinitTime, tm)
	atomic.StoreInt32(&a.dstReinit, 0)
	atomic.StoreInt64(&a.seqno, 0)
	atomic.StoreInt64(&a.confirmSeqno, 0)
	clear(a.recvSeqnoWindow[:])
	a.stats.peerConfirmSeqno.Store(0)
	atomic.StoreInt64(&a.lastReceivedPacket, 0)
	atomic.StoreInt64(&a.tryReinitAt, 0)
	atomic.StoreInt64(&a.dropAddrListAt, 0)
	atomic.StoreInt32(&a.ourAddrVerOnPeerSide, 0)
	atomic.StoreInt32(&a.ourPriorityAddrVerOnPeerSide, 0)

	if ch != nil && ch.ready.Load() && a.channelClosed != nil {
		a.channelClosed(ch)
	}
	a.lifecycleMx.Unlock()
}

type rootPacketOptions struct {
	forceAddress          bool
	resetPeerAddrVersions bool
}

func (a *ADNL) createPacket(seqno int64, msgs ...any) ([]byte, error) {
	return a.createPacketWithOptions(seqno, rootPacketOptions{}, msgs...)
}

func (a *ADNL) createPacketWithOptions(seqno int64, opts rootPacketOptions, msgs ...any) ([]byte, error) {
	if a.peerKey == nil {
		return nil, fmt.Errorf("unknown peer")
	}

	confSeq := atomic.LoadInt64(&a.confirmSeqno)
	reinit := atomic.LoadInt32(&a.reinitTime)
	dstReinit := atomic.LoadInt32(&a.dstReinit)
	addrVer := atomic.LoadInt32(&a.recvAddrVer)
	priorityAddrVer := atomic.LoadInt32(&a.recvPriorityAddrVer)
	var randData [32]byte
	_, err := rand.Read(randData[:])
	if err != nil {
		return nil, err
	}

	rand1, err := resizeRandForPacket(randData[:16])
	if err != nil {
		return nil, err
	}

	rand2, err := resizeRandForPacket(randData[16:])
	if err != nil {
		return nil, err
	}

	packet := &PacketContent{
		Rand1:         rand1,
		Messages:      msgs,
		Seqno:         &seqno,
		ConfirmSeqno:  &confSeq,
		ReinitDate:    &reinit,
		DstReinitDate: &dstReinit,
		Rand2:         rand2,
	}

	packet.From = &keys.PublicKeyED25519{Key: a.ourKey.Public().(ed25519.PublicKey)}
	if addrVer > 0 && !opts.resetPeerAddrVersions {
		packet.RecvAddrListVersion = &addrVer
	}
	if priorityAddrVer > 0 && !opts.resetPeerAddrVersions {
		packet.RecvPriorityAddrListVersion = &priorityAddrVer
	}

	ourAddr := (*address.List)(atomic.LoadPointer(&a.ourAddresses))
	if opts.forceAddress || atomic.LoadInt32(&a.ourAddrVerOnPeerSide) != ourAddr.Version {
		packet.Address = ourAddr
	}

	buf := getPacketBuild(96)
	defer putPacketBuild(buf)

	if _, err = packet.Serialize(buf); err != nil {
		return nil, err
	}

	packet.Signature = ed25519.Sign(a.ourKey, buf.Bytes()[96:])
	buf.Truncate(96)

	_, err = packet.Serialize(buf)
	if err != nil {
		return nil, err
	}
	bufData := buf.Bytes()
	packetData := bufData[96:]

	hash := sha256.Sum256(packetData)
	checksum := hash[:]

	_, outerPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}

	sharedKey, err := keys.SharedKeyWithPeerX25519(outerPriv, a.peerKeyX25519)
	if err != nil {
		return nil, err
	}

	if err = keys.XORSharedStream(packetData, packetData, sharedKey, checksum); err != nil {
		return nil, err
	}

	copy(bufData, a.peerID)
	copy(bufData[32:], outerPriv.Public().(ed25519.PublicKey))
	copy(bufData[64:], checksum)

	out := make([]byte, len(bufData))
	copy(out, bufData)
	return out, nil
}

func (a *ADNL) noteReceivedPacket() {
	now := time.Now()
	atomic.StoreInt64(&a.lastReceivedPacket, now.UnixNano())
	atomic.StoreInt64(&a.tryReinitAt, now.Add(idleReinitTimeout).UnixNano())
	atomic.StoreInt64(&a.dropAddrListAt, 0)
}

func (a *ADNL) rootReinitOptions(now time.Time) (bool, rootPacketOptions) {
	last := atomic.LoadInt64(&a.lastReceivedPacket)
	if last <= 0 {
		return false, rootPacketOptions{}
	}

	lastAt := time.Unix(0, last)
	if now.Sub(lastAt) < idleReinitSilence {
		return false, rootPacketOptions{}
	}

	// A channel packet may have ended the idle period. Serialize recovery
	// and address expiry with that packet's receive timestamp and versions.
	a.recvMx.Lock()
	defer a.recvMx.Unlock()
	if atomic.LoadInt64(&a.lastReceivedPacket) != last {
		return false, rootPacketOptions{}
	}

	a.scheduleIdleReinit(now)
	a.scheduleStaleAddressListDrop(now, lastAt)

	tryAt := atomic.LoadInt64(&a.tryReinitAt)
	if tryAt <= 0 || now.UnixNano() < tryAt {
		return false, rootPacketOptions{}
	}

	next := now.Add(nextIdleReinitRetryDelay()).UnixNano()
	if !atomic.CompareAndSwapInt64(&a.tryReinitAt, tryAt, next) {
		return false, rootPacketOptions{}
	}
	a.stats.noteRootRecovery(now)

	return true, rootPacketOptions{
		forceAddress:          true,
		resetPeerAddrVersions: true,
	}
}

func (a *ADNL) scheduleIdleReinit(now time.Time) {
	candidate := now.Add(idleReinitScheduleDelay).UnixNano()
	for {
		current := atomic.LoadInt64(&a.tryReinitAt)
		if current > 0 && current <= candidate {
			return
		}
		if atomic.CompareAndSwapInt64(&a.tryReinitAt, current, candidate) {
			return
		}
	}
}

func (a *ADNL) scheduleStaleAddressListDrop(now time.Time, lastAt time.Time) {
	if now.Sub(lastAt) < staleAddressListSilence {
		return
	}

	dropAt := atomic.LoadInt64(&a.dropAddrListAt)
	if dropAt == 0 {
		atomic.CompareAndSwapInt64(&a.dropAddrListAt, 0, now.Add(staleAddressListDropDelay).UnixNano())
		return
	}
	if now.UnixNano() < dropAt {
		return
	}

	atomic.StoreInt64(&a.dropAddrListAt, 0)
	atomic.StoreInt32(&a.recvAddrVer, 0)
	atomic.StoreInt32(&a.recvPriorityAddrVer, 0)
}

func nextIdleReinitRetryDelay() time.Duration {
	return idleReinitRetryMinDelay + time.Duration(time.Now().UnixNano()%int64(idleReinitRetryJitter))
}

func createQueryMessage(query any) (*MessageQuery, error) {
	qid := make([]byte, 32)
	_, err := rand.Read(qid)
	if err != nil {
		return nil, err
	}

	return &MessageQuery{
		ID:   qid,
		Data: query,
	}, nil
}

type queryID [32]byte

func encodeQueryID(id []byte) (queryID, bool) {
	var qid queryID
	if len(id) != len(qid) {
		return qid, false
	}
	copy(qid[:], id)
	return qid, true
}
