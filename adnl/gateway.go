package adnl

import (
	"bytes"
	"container/list"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/xssnick/tonutils-go/adnl/address"
	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/tl"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

type Peer interface {
	SetCustomMessageHandler(handler func(msg *MessageCustom) error)
	SetQueryHandler(handler func(msg *MessageQuery) error)
	GetDisconnectHandler() func(addr string, key ed25519.PublicKey)
	SetDisconnectHandler(handler func(addr string, key ed25519.PublicKey))
	SendCustomMessage(ctx context.Context, req tl.Serializable) error
	SendNop(ctx context.Context) error
	Query(ctx context.Context, req, result tl.Serializable) error
	Answer(ctx context.Context, queryID []byte, result tl.Serializable) error
	Ping(ctx context.Context) (time.Duration, error)
	GetQueryHandler() func(msg *MessageQuery) error
	GetCloserCtx() context.Context
	SetAddresses(addresses address.List)
	RemoteAddr() string
	GetID() []byte
	GetPubKey() ed25519.PublicKey
	Stats() PeerStats
	Reinit()
	Close()
}

type adnlClient interface {
	Peer
	processPacket(packet *PacketContent, fromChannel bool) (err error)
	noteInboundPacket(size int)
	noteInboundError(now time.Time)
}

type peerConn struct {
	addr         unsafe.Pointer
	channelId    string
	initialized  chan struct{}
	channel      *Channel
	clientId     string
	lastPacketAt int64
	pendingElem  *list.Element
	server       *Gateway
	client       adnlClient
}

func (p *peerConn) GetDisconnectHandler() func(addr string, key ed25519.PublicKey) {
	return p.client.GetDisconnectHandler()
}

func (p *peerConn) GetCloserCtx() context.Context {
	return p.client.GetCloserCtx()
}

func (p *peerConn) SetAddresses(addresses address.List) {
	p.client.SetAddresses(addresses)
}

func (p *peerConn) Ping(ctx context.Context) (time.Duration, error) {
	return p.client.Ping(ctx)
}

func (p *peerConn) SendNop(ctx context.Context) error {
	return p.client.SendNop(ctx)
}

type srvProcessor struct {
	channel   *Channel
	processor func(buf []byte) error
	closer    func()
}

type UDPPacket struct {
	from net.Addr
	data []byte
	n    int

	// Only native channel queues link packets from one UDP GRO message.
	next    *UDPPacket
	groMore bool
}

type Gateway struct {
	addrList     unsafe.Pointer
	id           []byte
	key          ed25519.PrivateKey
	processors   map[string]*srvProcessor
	peers        map[string]*peerConn
	pendingPeers *list.List
	multipart    multipartReceiver
	roots        rootLimiter

	connHandler unsafe.Pointer // func(client Peer) error

	globalCtx       context.Context
	globalCtxCancel func()

	started      bool
	networkPause atomic.Pointer[gatewayPause]
	mx           sync.RWMutex

	reader         NetManager
	onChannelOpen  func(ch *Channel)
	onChannelClose func(id string)

	maxPendingPeers int
	pendingPeerTTL  time.Duration
}

func NewGateway(key ed25519.PrivateKey) *Gateway {
	return NewGatewayWithNetManager(key, NewSingleNetReader(DefaultListener))
}

func NewGatewayWithNetManager(key ed25519.PrivateKey, reader NetManager) *Gateway {
	if key == nil {
		panic("key is nil")
	}

	id, err := tl.Hash(&keys.PublicKeyED25519{Key: key.Public().(ed25519.PublicKey)})
	if err != nil {
		panic(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	return &Gateway{
		id:              id,
		key:             key,
		processors:      map[string]*srvProcessor{},
		peers:           map[string]*peerConn{},
		pendingPeers:    list.New(),
		globalCtx:       ctx,
		globalCtxCancel: cancel,
		reader:          reader,
		maxPendingPeers: DefaultMaxPendingPeers,
		pendingPeerTTL:  DefaultPendingPeerTTL,
	}
}

var PacketsBufferSize = 128 * 1024
var DefaultUDPBufferSize = 32 << 20
var DefaultMaxPendingPeers = 8192
var DefaultPendingPeerTTL = 30 * time.Second

var DefaultListener = func(addr string) (net.PacketConn, error) {
	lp, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}

	if conn, ok := lp.(*net.UDPConn); ok {
		if err := conn.SetReadBuffer(DefaultUDPBufferSize); err != nil {
			if Logger != nil {
				Logger("[ADNL] failed to set read buffer:", err)
			}
		}
		if err := conn.SetWriteBuffer(DefaultUDPBufferSize); err != nil {
			if Logger != nil {
				Logger("[ADNL] failed to set write buffer:", err)
			}
		}
	}

	return NewSyncConn(lp, PacketsBufferSize), nil
}

type gatewayPause struct {
	resumed chan struct{}
}

// SetNetworkEnabled pauses or resumes UDP traffic without discarding the
// gateway's addresses, registered peers or channel state. This also covers the
// native asynchronous writer of a single-gateway socket.
func (g *Gateway) SetNetworkEnabled(enabled bool) {
	g.mx.Lock()
	defer g.mx.Unlock()

	if g.NetworkEnabled() == enabled {
		return
	}

	if !enabled {
		g.networkPause.Store(&gatewayPause{resumed: make(chan struct{})})
	}
	if manager, ok := g.reader.(*SingleNetManager); ok {
		if conn, ok := manager.conn.(*SyncConn); ok {
			conn.disabled.Store(!enabled)
		}
	}
	if enabled {
		close(g.networkPause.Swap(nil).resumed)
	}
}

func (g *Gateway) NetworkEnabled() bool {
	return g.networkPause.Load() == nil
}

// WaitNetworkEnabled lets overdue maintenance resume immediately when UDP
// becomes available again. The caller's context owns the wait.
func (g *Gateway) WaitNetworkEnabled(ctx context.Context) error {
	for {
		pause := g.networkPause.Load()
		if pause == nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-pause.resumed:
		}
	}
}

func (g *Gateway) GetAddressList() address.List {
	ptr := (*address.List)(atomic.LoadPointer(&g.addrList))
	if ptr == nil {
		return address.List{}
	}
	return *address.CloneList(ptr)
}

func (g *Gateway) GetPublicKey() ed25519.PublicKey {
	return append(ed25519.PublicKey(nil), g.key.Public().(ed25519.PublicKey)...)
}

func (g *Gateway) setupChannelCallbacks(onOpen func(ch *Channel), onClose func(id string)) {
	g.onChannelOpen = onOpen
	g.onChannelClose = onClose
}

func (g *Gateway) SetAddressList(addresses []address.Address) {
	g.mx.Lock()
	defer g.mx.Unlock()

	tm := int32(time.Now().Unix())
	list := address.List{
		Addresses:  append([]address.Address(nil), addresses...),
		Version:    tm,
		ReinitDate: tm,
		Priority:   0,
		ExpireAt:   0,
	}
	list = *address.CloneList(&list)
	atomic.StorePointer(&g.addrList, unsafe.Pointer(&list))

	for _, conn := range g.peers {
		// update addr for all peers
		conn.client.SetAddresses(list)
	}
}

func (g *Gateway) StartServer(listenAddr string, listenThreads ...int) (err error) {
	g.mx.Lock()
	defer g.mx.Unlock()

	if g.started {
		return errors.New("gateway is already started")
	}

	threads := 1
	if len(listenThreads) > 0 && listenThreads[0] > 0 {
		threads = listenThreads[0]
	}

	host, portStr, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return fmt.Errorf("invalid listen address")
	}

	if g.addrList == nil {
		tm := int32(time.Now().Unix())
		ip := net.ParseIP(host)

		if ip != nil && !ip.IsUnspecified() {
			port, err := strconv.ParseUint(portStr, 10, 16)
			if err != nil {
				return fmt.Errorf("invalid listen port")
			}

			addr, err := address.NewAddress(ip, int32(port))
			if err != nil {
				return err
			}

			g.addrList = unsafe.Pointer(&address.List{
				Addresses:  []address.Address{addr},
				Version:    tm,
				ReinitDate: tm,
				Priority:   0,
				ExpireAt:   0,
			})
		} else {
			// We may listen on 0.0.0.0/[::] or an ephemeral port before a public
			// address is known, but peer/client initialization still requires a
			// non-nil address list.
			g.addrList = unsafe.Pointer(&address.List{
				Addresses:  []address.Address{},
				Version:    tm,
				ReinitDate: tm,
				Priority:   0,
				ExpireAt:   0,
			})
		}
	}

	return g.startReceiving(listenAddr, threads)
}

func (g *Gateway) StartClient(listenThreads ...int) (err error) {
	g.mx.Lock()
	defer g.mx.Unlock()

	if g.started {
		return errors.New("gateway is already started")
	}

	threads := 1
	if len(listenThreads) > 0 && listenThreads[0] > 0 {
		threads = listenThreads[0]
	}

	if g.addrList == nil {
		tm := int32(time.Now().Unix())
		g.addrList = unsafe.Pointer(&address.List{
			Addresses:  []address.Address{}, // no specified addresses, we are acting as a client
			Version:    tm,
			ReinitDate: tm,
			Priority:   0,
			ExpireAt:   0,
		})
	}

	// listen all addresses, port will be auto-chosen
	return g.startReceiving(":", threads)
}

func (g *Gateway) startReceiving(addr string, threads int) error {
	var roots chan *UDPPacket
	var err error
	if reader, ok := g.reader.(rootPacketManager); ok && threads > 1 {
		roots = make(chan *UDPPacket, min(PacketsBufferSize, pendingRootPacketsPerPeer*threads))
		err = reader.initWithRootPackets(g, addr, roots)
	} else {
		err = g.reader.InitConnection(g, addr)
	}
	if err != nil {
		return err
	}
	g.started = true

	go g.startOldPeersChecker()
	go func() {
		input := g.reader.GetReaderChan(g)
		for range threads {
			go g.listenPackets(input, roots != nil)
		}
		if roots != nil {
			g.listenRoots(roots, threads, pendingRootPacketsPerPeer)
		}
	}()
	return nil
}

// A legacy NetManager supplies one shared stream. Preserve its independent
// readers and wait only for a root identity's handlers to finish registering.
// Native managers demultiplex root traffic at UDP receipt.
func (g *Gateway) listenPackets(input <-chan *UDPPacket, channelsOnly bool) {
	done := g.globalCtx.Done()
	for {
		select {
		case <-done:
			return
		case p, ok := <-input:
			if !ok {
				return
			}
			// Each segment retains its own packet checks and buffer ownership.
			// A handler may close the gateway while processing the group.
			for p != nil {
				next := p.next
				p.next = nil
				if p.n >= 32 && g.NetworkEnabled() && g.globalCtx.Err() == nil {
					if !channelsOnly && bytes.Equal(g.id, p.data[:32]) {
						g.processRootPacket(p)
					} else {
						g.processChannelPacket(p)
					}
				}
				g.reader.Free(p)
				p = next
			}
		}
	}
}

// Publish jobs in UDP receipt order and verify their signatures in parallel.
func (g *Gateway) listenRoots(input <-chan *UDPPacket, workers, perPeerLimit int) {
	ordered := make(chan *rootWork, workers*2)
	decrypt := make(chan *rootWork, workers)
	go g.deliverOrderedRoots(ordered, workers, perPeerLimit)
	for range workers {
		go func() {
			for job := range decrypt {
				job.decoded = g.decryptRoot(job.wire)
				close(job.ready)
			}
		}()
	}
	defer close(ordered)
	defer close(decrypt)

	done := g.globalCtx.Done()
	for {
		select {
		case <-done:
			return
		case packet, ok := <-input:
			if !ok {
				return
			}
			if !g.NetworkEnabled() {
				g.reader.Free(packet)
				continue
			}
			if !g.roots.takePacket(packet.from, time.Now()) {
				g.reader.Free(packet)
				continue
			}
			job := &rootWork{wire: packet, ready: make(chan struct{})}
			decrypt <- job
			ordered <- job
		}
	}
}

type decodedRoot struct {
	packet *PacketContent
	peerID []byte
	signer ed25519.PublicKey
}

type rootWork struct {
	wire    *UDPPacket
	decoded decodedRoot
	ready   chan struct{}
	next    *rootWork
}

// The outer encryption key changes on every datagram. Only the decrypted
// signing identity is stable across packets and UDP endpoint changes.
const pendingRootPacketsPerPeer = 256

type rootQueue struct {
	last   *rootWork
	size   int
	signer [ed25519.PublicKeySize]byte
}

func (g *Gateway) deliverOrderedRoots(ordered <-chan *rootWork, workers, perPeerLimit int) {
	limit := perPeerLimit * workers
	ready := make(chan *rootWork, limit)
	finished := make(chan *rootWork, workers)
	for range workers {
		go func() {
			for job := range ready {
				if g.NetworkEnabled() && g.globalCtx.Err() == nil {
					g.deliverRoot(job.wire, job.decoded)
				}
				finished <- job
			}
		}()
	}

	// Only this goroutine owns the queues. Keep at most one job for each
	// signing identity on the worker pool, so a slow callback blocks neither
	// unrelated identities nor the workers reading established channels.
	peers := make(map[[32]byte]rootQueue)
	pending := 0
	for ordered != nil || pending > 0 {
		select {
		case job, open := <-ordered:
			if !open {
				ordered = nil
				continue
			}
			<-job.ready
			if job.decoded.packet == nil {
				g.reader.Free(job.wire)
				continue
			}
			id := [32]byte(job.decoded.peerID)
			queue := peers[id]
			if queue.size == perPeerLimit || pending == limit {
				// UDP is best effort. Drop the newest root when its backlog is
				// full so established traffic can keep using the shared reader.
				putPacketContent(job.decoded.packet)
				g.reader.Free(job.wire)
				continue
			}
			signer := job.decoded.signer
			if signer == nil {
				// Decryption can finish before the earlier full-ID packet
				// installs its peer. Its verified key is already in the FIFO.
				if queue.size != 0 {
					signer = queue.signer[:]
				} else if peer := g.rootPeer(id[:]); peer != nil {
					signer = peer.GetPubKey()
				}
				if job.decoded.packet.verifySignature(signer) != nil {
					putPacketContent(job.decoded.packet)
					g.reader.Free(job.wire)
					continue
				}
			}
			if queue.last == nil {
				queue.signer = [ed25519.PublicKeySize]byte(signer)
				ready <- job
			} else {
				queue.last.next = job
			}
			queue.last = job
			queue.size++
			peers[id] = queue
			pending++
		case job := <-finished:
			id := [32]byte(job.decoded.peerID)
			if job.next == nil {
				delete(peers, id)
			} else {
				queue := peers[id]
				queue.size--
				peers[id] = queue
				ready <- job.next
			}
			pending--
			putPacketContent(job.decoded.packet)
			g.reader.Free(job.wire)
		}
	}
	close(ready)
}

func (g *Gateway) processRootPacket(pk *UDPPacket) {
	if !g.roots.takePacket(pk.from, time.Now()) {
		return
	}

	if decoded := g.decryptRoot(pk); decoded.packet != nil {
		if decoded.signer != nil {
			g.deliverRoot(pk, decoded)
		}
		putPacketContent(decoded.packet)
	}
}

func (g *Gateway) decryptRoot(pk *UDPPacket) decodedRoot {
	buf := pk.data[32:pk.n]
	if len(buf) < 64 {
		// too small packet
		return decodedRoot{}
	}

	if Logger != nil {
		Logger("[ADNL DEBUG] gateway root packet", "len", len(buf), "from", pk.from.String())
	}

	data, err := decodePacket(g.key, buf)
	if err != nil {
		if Logger != nil {
			Logger("failed to decode packet:", err.Error())
		}
		return decodedRoot{}
	}

	packet := getPacketContent()
	if err = parsePacketInto(packet, data); err != nil {
		if Logger != nil {
			Logger("failed to parse packet:", err.Error())
		}
		putPacketContent(packet)
		return decodedRoot{}
	}
	if Logger != nil {
		Logger(
			"[ADNL DEBUG] gateway parsed root packet",
			"from_full", packet.From != nil,
			"from_short", packet.FromIDShort != nil,
			"msgs", len(packet.Messages),
			"seqno", packet.SeqnoValue(),
			"confirm_seqno", packet.ConfirmSeqnoValue(),
			"reinit", packet.ReinitDateValue(),
			"dst_reinit", packet.DstReinitDateValue(),
		)
	}

	var id []byte
	var signer ed25519.PublicKey
	switch {
	case packet.From != nil:
		id, err = tl.Hash(packet.From)
		signer = packet.From.Key
	case len(packet.FromIDShort) == 32:
		id = packet.FromIDShort
		if peer := g.rootPeer(id); peer != nil {
			signer = peer.GetPubKey()
		}
	default:
		putPacketContent(packet)
		return decodedRoot{}
	}
	if err == nil && !g.roots.admitPeer(pk.from, [32]byte(id), time.Now()) {
		err = errTooManyRootPeers
	}
	if err == nil && signer != nil {
		err = packet.verifySignature(signer)
	}
	if err != nil {
		if Logger != nil {
			Logger("invalid root packet identity:", err.Error())
		}
		putPacketContent(packet)
		return decodedRoot{}
	}
	return decodedRoot{packet: packet, peerID: id, signer: signer}
}

func (g *Gateway) rootPeer(id []byte) *peerConn {
	g.mx.RLock()
	defer g.mx.RUnlock()
	return g.peers[string(id)]
}

func (g *Gateway) deliverRoot(pk *UDPPacket, root decodedRoot) {
	packet, peerId := root.packet, root.peerID
	var cli *peerConn
	if packet.From == nil {
		cli = g.rootPeer(peerId)
		if cli == nil {
			return
		}
		atomic.StoreInt64(&cli.lastPacketAt, time.Now().UnixNano())
		cli.checkUpdateAddr(pk.from)
	} else {
		var err error
		cli, err = g.registerClient(pk.from, packet.From.Key, string(peerId))
		if err != nil {
			if Logger != nil {
				Logger("failed to register client:", err.Error())
			}
			return
		}
	}
	if cli.initialized != nil {
		select {
		case <-cli.initialized:
		case <-cli.GetCloserCtx().Done():
			return
		}
		if cli.GetCloserCtx().Err() != nil {
			return
		}
	}
	cli.client.noteInboundPacket(pk.n)
	if err := cli.client.processPacket(packet, false); err != nil {
		cli.client.noteInboundError(time.Now())
		if Logger != nil {
			Logger("failed to process ADNL packet", "peer", hex.EncodeToString(peerId), "from", pk.from.String(), "error", err.Error())
		}
	}
}

func (g *Gateway) processChannelPacket(pk *UDPPacket) {
	id, buf := pk.data[:32], pk.data[32:pk.n]
	g.mx.RLock()
	proc := g.processors[*(*string)(unsafe.Pointer(&id))]
	g.mx.RUnlock()

	if proc == nil {
		if Logger != nil {
			Logger(
				"failed to find ADNL channel processor",
				"id", hex.EncodeToString(id),
				"from", pk.from.String(),
			)
		}
		return
	}

	if err := proc.processor(buf); err != nil {
		if Logger != nil {
			Logger(
				"failed to process ADNL channel packet",
				"id", hex.EncodeToString(id),
				"from", pk.from.String(),
				"error", err.Error(),
			)
		}
	}
}

func (p *peerConn) checkUpdateAddr(addr net.Addr) {
	// we use atomic to safely swap address without lock, in case of change
	currentAddr := *(*net.Addr)(atomic.LoadPointer(&p.addr))
	if addr != nil && (currentAddr == nil || currentAddr.String() != addr.String()) {
		atomic.StorePointer(&p.addr, unsafe.Pointer(&addr))
	}
}

func (g *Gateway) touchPendingPeerLocked(peer *peerConn, now int64) {
	atomic.StoreInt64(&peer.lastPacketAt, now)
	if peer.pendingElem != nil {
		g.pendingPeers.MoveToBack(peer.pendingElem)
	}
}

func (g *Gateway) removePendingPeerLocked(peer *peerConn) {
	if peer.pendingElem == nil {
		return
	}

	g.pendingPeers.Remove(peer.pendingElem)
	peer.pendingElem = nil
}

func (g *Gateway) dropPeerLocked(peer *peerConn) bool {
	g.removePendingPeerLocked(peer)
	if g.peers[peer.clientId] != peer {
		return false
	}

	delete(g.peers, peer.clientId)
	return true
}

func (g *Gateway) evictPendingPeersLocked() []*peerConn {
	if g.maxPendingPeers <= 0 {
		return nil
	}

	var evicted []*peerConn
	for g.pendingPeers.Len() > g.maxPendingPeers {
		peer := g.pendingPeers.Front().Value.(*peerConn)
		if g.dropPeerLocked(peer) {
			evicted = append(evicted, peer)
		}
	}
	return evicted
}

func (g *Gateway) collectIdlePendingPeersLocked(now int64) []*peerConn {
	if g.pendingPeerTTL <= 0 {
		return nil
	}

	var idle []*peerConn
	ttl := g.pendingPeerTTL.Nanoseconds()
	for e := g.pendingPeers.Front(); e != nil; {
		next := e.Next()
		peer := e.Value.(*peerConn)
		if now-atomic.LoadInt64(&peer.lastPacketAt) > ttl && g.dropPeerLocked(peer) {
			idle = append(idle, peer)
		}
		e = next
	}
	return idle
}

func closePeers(peers []*peerConn) {
	for _, peer := range peers {
		peer.client.Close()
	}
}

// MaxIdlePeerPairs bounds how many idle peer pairs the gateway keeps alive,
// mirroring the C++ reference (MAX_IDLE_PEER_PAIRS). Idle pairs above the
// bound are closed oldest-first; pairs with recent traffic are never touched.
// It is read unsynchronized by the idle checker of every started gateway, on
// every tick, so assigning it once at process startup is safe and writing it
// while any gateway is running is a data race.
var MaxIdlePeerPairs = 2048

// IdlePeerPairTimeout is how long a pair must stay quiet in BOTH directions
// before it counts as idle, mirroring the C++ MARK_IDLE_TIMEOUT. Like
// MaxIdlePeerPairs it is read unsynchronized by the idle checker of every
// started gateway, on every tick: set it before starting gateways, writing it
// while any gateway is running is a data race.
// The previous behavior closed the whole peer once its channel saw no inbound
// packets for 10 minutes — even while we kept sending to it — which
// black-holed everything the remote later pushed into the dead channel until
// its own reinit noticed the silence (~15s of loss per victim).
var IdlePeerPairTimeout = 130 * time.Second

func (g *Gateway) startOldPeersChecker() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	parts := time.NewTicker(multipartSweepInterval)
	defer parts.Stop()

	for {
		select {
		case <-g.globalCtx.Done():
			return
		case now := <-parts.C:
			g.multipart.expire(now)
			g.roots.expire(now)
			continue
		case <-t.C:
		}

		now := time.Now()

		g.mx.Lock()
		snapshot := make([]*peerConn, 0, len(g.peers))
		for _, peer := range g.peers {
			snapshot = append(snapshot, peer)
		}
		pending := g.collectIdlePendingPeersLocked(now.UnixNano())
		g.mx.Unlock()

		closePeers(pending)
		closePeers(g.collectIdlePeerPairs(snapshot, now))
	}
}

type idlePeerPair struct {
	peer       *peerConn
	lastActive time.Time
}

// collectIdlePeerPairs removes and returns the pairs to close: pairs quiet in
// both directions for IdlePeerPairTimeout, oldest first, and only the
// excess above MaxIdlePeerPairs. Stats are read outside the gateway lock, so
// each victim is re-checked for identity before removal.
func (g *Gateway) collectIdlePeerPairs(snapshot []*peerConn, now time.Time) []*peerConn {
	limit := MaxIdlePeerPairs
	if limit <= 0 || len(snapshot) <= limit {
		return nil
	}

	cutoff := now.Add(-IdlePeerPairTimeout)
	idle := make([]idlePeerPair, 0, len(snapshot)-limit)
	for _, peer := range snapshot {
		stats := peer.client.Stats()
		lastActive := stats.CreatedAt
		if stats.Inbound.LastPacketAt.After(lastActive) {
			lastActive = stats.Inbound.LastPacketAt
		}
		if stats.Outbound.LastPacketAt.After(lastActive) {
			lastActive = stats.Outbound.LastPacketAt
		}
		if lastActive.After(cutoff) {
			continue
		}
		idle = append(idle, idlePeerPair{peer: peer, lastActive: lastActive})
	}

	victims := selectIdlePeerPairVictims(idle, limit)
	if len(victims) == 0 {
		return nil
	}

	dropped := victims[:0]
	g.mx.Lock()
	for _, victim := range victims {
		if g.dropPeerLocked(victim) {
			dropped = append(dropped, victim)
		}
	}
	g.mx.Unlock()
	return dropped
}

// selectIdlePeerPairVictims keeps up to limit idle pairs and returns the rest,
// oldest first.
func selectIdlePeerPairVictims(idle []idlePeerPair, limit int) []*peerConn {
	excess := len(idle) - limit
	if excess <= 0 {
		return nil
	}

	sort.Slice(idle, func(i, j int) bool {
		return idle[i].lastActive.Before(idle[j].lastActive)
	})
	victims := make([]*peerConn, 0, excess)
	for _, candidate := range idle[:excess] {
		victims = append(victims, candidate.peer)
	}
	return victims
}

func (g *Gateway) GetActivePeers() []Peer {
	g.mx.RLock()
	defer g.mx.RUnlock()

	peers := make([]Peer, 0, len(g.peers))
	for _, p := range g.peers {
		peers = append(peers, p)
	}

	return peers
}

func (g *Gateway) registerClient(addr net.Addr, key ed25519.PublicKey, id string) (*peerConn, error) {
	if addr != nil {
		a, ok := addr.(*net.UDPAddr)
		if !ok {
			return nil, fmt.Errorf("invalid address type")
		}
		if a.IP == nil || a.IP.IsUnspecified() {
			return nil, fmt.Errorf("zero address is invalid")
		}
	}

	g.mx.Lock()
	if g.globalCtx.Err() != nil {
		g.mx.Unlock()
		return nil, net.ErrClosed
	}
	now := time.Now().UnixNano()
	peer := g.peers[id]
	if peer != nil {
		g.touchPendingPeerLocked(peer, now)
		g.mx.Unlock()
		peer.checkUpdateAddr(addr)
		return peer, nil
	}

	peer = &peerConn{
		addr:         unsafe.Pointer(&addr),
		clientId:     id,
		lastPacketAt: now,
		server:       g,
	}

	addrList := *(*address.List)(atomic.LoadPointer(&g.addrList))

	a := g.initADNL()

	peerId, err := tl.Hash(&keys.PublicKeyED25519{Key: key})
	if err != nil {
		g.mx.Unlock()
		return nil, err
	}

	a.peerID = peerId
	// Parsed inbound public keys may borrow the UDP buffer. Retain a key only
	// when establishing a peer, before the datagram returns to the reader.
	a.peerKey = append(ed25519.PublicKey(nil), key...)
	a.peerKeyX25519, err = keys.Ed25519PubToX25519(key)
	if err != nil {
		g.mx.Unlock()
		return nil, err
	}

	a.SetAddresses(addrList)

	if addr != nil {
		a.addr = addr.String()
	}
	a.writer = newWriter(peer, a.Close)
	peer.client = a

	g.peers[id] = peer
	peer.pendingElem = g.pendingPeers.PushBack(peer)
	evicted := g.evictPendingPeersLocked()

	// setup basic disconnect handler to auto-cleanup processors list
	peer.SetDisconnectHandler(nil)

	a.channelReady = func(ch *Channel) {
		chID := string(ch.id)

		g.mx.Lock()
		if g.peers[peer.clientId] != peer {
			g.mx.Unlock()
			return
		}

		oldId := peer.channelId
		oldChannel := peer.channel
		peer.channelId = chID
		peer.channel = ch
		g.removePendingPeerLocked(peer)

		closedOld := false
		if oldId != "" && oldChannel != ch {
			if processor := g.processors[oldId]; processor != nil && processor.channel == oldChannel {
				delete(g.processors, oldId)
				closedOld = true
			}
		}
		g.processors[chID] = &srvProcessor{
			processor: ch.process,
			channel:   ch,
			closer:    ch.adnl.Close,
		}
		if closedOld && g.onChannelClose != nil {
			g.onChannelClose(oldId)
		}
		if g.onChannelOpen != nil {
			g.onChannelOpen(ch)
		}
		g.mx.Unlock()
	}
	a.channelClosed = func(ch *Channel) {
		chID := string(ch.id)

		g.mx.Lock()
		if g.peers[peer.clientId] != peer || peer.channel != ch {
			g.mx.Unlock()
			return
		}

		peer.channelId = ""
		peer.channel = nil
		processor := g.processors[chID]
		closed := processor != nil && processor.channel == ch
		if closed {
			delete(g.processors, chID)
		}
		if closed && g.onChannelClose != nil {
			g.onChannelClose(chID)
		}
		g.mx.Unlock()
	}

	connHandler := atomic.LoadPointer(&g.connHandler)
	if connHandler != nil {
		peer.initialized = make(chan struct{})
		defer close(peer.initialized)
	}
	g.mx.Unlock()
	closePeers(evicted)

	if connHandler != nil {
		type handlerFunc func(client Peer) error

		ch := *(*handlerFunc)(connHandler)
		if err := ch(peer); err != nil {
			// close connection if connection handler reports an error
			a.Close()
			return nil, err
		}
	}

	return peer, nil
}

// ErrNoUDPAddress is returned by an ADNL send to a peer registered by key alone.
var ErrNoUDPAddress = errors.New("ADNL peer has no UDP address")

// RegisterClientIdentity binds overlay handlers to a peer whose announcement
// lists only QUIC endpoints. RegisterClient or authenticated inbound traffic
// can attach a UDP endpoint later without replacing these handlers.
func (g *Gateway) RegisterClientIdentity(key ed25519.PublicKey) (Peer, error) {
	id, err := tl.Hash(&keys.PublicKeyED25519{Key: key})
	if err != nil {
		return nil, err
	}
	return g.registerClient(nil, key, string(id))
}

func (g *Gateway) RegisterClient(addr string, key ed25519.PublicKey) (Peer, error) {
	pAddr, err := netip.ParseAddrPort(addr)
	if err != nil {
		return nil, err
	}
	udpAddr := net.UDPAddrFromAddrPort(pAddr)

	clientId, err := tl.Hash(&keys.PublicKeyED25519{Key: key})
	if err != nil {
		return nil, err
	}

	return g.registerClient(udpAddr, key, string(clientId))
}

func (g *Gateway) SetConnectionHandler(handler func(client Peer) error) {
	atomic.StorePointer(&g.connHandler, unsafe.Pointer(&handler))
}

func (g *Gateway) Close() error {
	g.mx.Lock()
	g.globalCtxCancel()
	g.multipart.close()

	peers := make([]*peerConn, 0, len(g.peers))
	for _, peer := range g.peers {
		peers = append(peers, peer)
		g.removePendingPeerLocked(peer)
	}
	g.peers = map[string]*peerConn{}
	g.pendingPeers.Init()
	g.mx.Unlock()

	for _, peer := range peers {
		peer.client.Close()
	}

	g.mx.Lock()
	g.processors = map[string]*srvProcessor{}
	g.mx.Unlock()

	g.reader.CloseConnection(g)
	return nil
}

func (g *Gateway) write(addr net.Addr, buf []byte) error {
	n, err := g.reader.WritePacket(g, buf, addr)
	if err != nil {
		return err
	}

	if n != len(buf) {
		return fmt.Errorf("too big packet")
	}

	return nil
}

func (g *Gateway) GetID() []byte {
	return append([]byte{}, g.id...)
}

func (p *peerConn) GetID() []byte {
	return p.client.GetID()
}

func (p *peerConn) Reinit() {
	p.client.Reinit()
}

func (p *peerConn) GetPubKey() ed25519.PublicKey {
	return p.client.GetPubKey()
}

func (p *peerConn) Stats() PeerStats {
	return p.client.Stats()
}

func (p *peerConn) SetCustomMessageHandler(handler func(msg *MessageCustom) error) {
	p.client.SetCustomMessageHandler(handler)
}

func (p *peerConn) SetQueryHandler(handler func(msg *MessageQuery) error) {
	p.client.SetQueryHandler(handler)
}

func (p *peerConn) SetDisconnectHandler(handler func(addr string, key ed25519.PublicKey)) {
	p.client.SetDisconnectHandler(func(addr string, key ed25519.PublicKey) {
		p.server.mx.Lock()
		p.server.removePendingPeerLocked(p)
		// A reconnected peer registers a fresh peerConn under the same client
		// id; a late disconnect of the old one must not remove the live entry.
		if p.server.peers[p.clientId] == p {
			delete(p.server.peers, p.clientId)
		}
		if p.channelId != "" && p.channel != nil {
			processor := p.server.processors[p.channelId]
			ok := processor != nil && processor.channel == p.channel
			if ok {
				delete(p.server.processors, p.channelId)
			}
			if ok && p.server.onChannelClose != nil {
				p.server.onChannelClose(p.channelId)
			}
		}
		p.server.mx.Unlock()

		if handler != nil {
			// run it async to avoid potential deadlock issues in user code
			// in case closed under lock, and the same lock is used in handler
			go handler(p.RemoteAddr(), key)
		}
	})
}

func (p *peerConn) SendCustomMessage(ctx context.Context, req tl.Serializable) error {
	return p.client.SendCustomMessage(ctx, req)
}

// SendPreparedCustomMessage forwards a prepared message to the underlying
// ADNL. There is no way to deliver an already framed adnl.message.custom
// through SendCustomMessage, so a client without the prepared path is an
// error rather than a fallback.
func (p *peerConn) SendPreparedCustomMessage(ctx context.Context, msg *PreparedCustomMessage) error {
	if sender, ok := p.client.(PreparedCustomMessageSender); ok {
		return sender.SendPreparedCustomMessage(ctx, msg)
	}
	return ErrPreparedCustomMessageUnsupported
}

func (p *peerConn) GetQueryHandler() func(msg *MessageQuery) error {
	return p.client.GetQueryHandler()
}

func (p *peerConn) Query(ctx context.Context, req, result tl.Serializable) error {
	return p.client.Query(ctx, req, result)
}

func (p *peerConn) Answer(ctx context.Context, queryID []byte, result tl.Serializable) error {
	return p.client.Answer(ctx, queryID, result)
}

func (p *peerConn) RemoteAddr() string {
	if stored := atomic.LoadPointer(&p.addr); stored != nil {
		if addr := *(*net.Addr)(stored); addr != nil {
			return addr.String()
		}
		return ""
	}
	return p.client.RemoteAddr()
}

func (p *peerConn) Close() {
	p.client.Close()
}
