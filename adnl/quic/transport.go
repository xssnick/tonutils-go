// Package quic implements the TON QUIC transport: RFC 7250 raw-public-key
// (Ed25519/ADNL) mutual authentication over QUIC v1, with the
// quic.message/quic.query/quic.answer framing used by the reference C++ node.
//
// It is built on github.com/xssnick/quic-go-ton — a fork of quic-go bundled
// with an RFC 7250-patched crypto/tls — so the whole stack stays pure Go.
package quic

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	quicgo "github.com/xssnick/quic-go-ton"
	forktls "github.com/xssnick/quic-go-ton/tls"
)

// ALPN is the application protocol negotiated for TON QUIC.
const ALPN = "ton"

// DefaultMaxObjectSize is the whole-stream cap for unsolicited incoming
// objects, outgoing messages and query requests, and query answers without an
// explicit maxAnswer. It is independent of QUIC flow-control windows, which
// grow incrementally while an admitted object is read.
const DefaultMaxObjectSize = defaultMaxBoxedObjectSize

const (
	// The reference node splits this in two (quic-pimpl.h): 4 MiB for streams it
	// opens, 256 KiB for streams the peer opens. quic-go has a single knob for
	// both, so taking the larger keeps neither direction tighter than C++; the
	// per-connection window stays at C++'s DEFAULT_MAX_WINDOW of 24 MiB.
	defaultInitialStreamReceiveWindow     = 4 << 20
	defaultMaxStreamReceiveWindow         = 6 << 20
	defaultInitialConnectionReceiveWindow = 4 << 20
	defaultMaxConnectionReceiveWindow     = 24 << 20
	directWriteObjectThreshold            = 32 << 10
)

// Handler processes inbound stream objects for a Server.
type Handler struct {
	// OnQuery handles a quic.query and returns the answer payload. Required.
	OnQuery func(ctx context.Context, from ed25519.PublicKey, payload []byte) ([]byte, error)
	// OnMessage handles a fire-and-forget quic.message. Optional.
	OnMessage func(ctx context.Context, from ed25519.PublicKey, payload []byte)
}

type streamHandler interface {
	handleQuery(ctx context.Context, payload []byte) ([]byte, error)
	handleMessage(ctx context.Context, payload []byte)
}

var (
	// ErrServerClosed is returned when a QUIC server is closed before or while
	// an operation waits for it to start.
	ErrServerClosed = errors.New("quic: server is closed")

	errTooManyConnections             = errors.New("quic: too many active connections from remote address")
	errNewConnectionRateLimited       = errors.New("quic: new connection rate limit exceeded")
	errGlobalNewConnectionRateLimited = errors.New("quic: global new connection rate limit exceeded")
	errConnectionRateLimiterFull      = errors.New("quic: connection rate limiter source table is full")
)

// connectionLimiter admits inbound connections before their peer is known. It
// bounds each address and the handshakes in progress. The number of established
// connections depends on the peer class, see evictOrdinaryOver.
type connectionLimiter struct {
	mu sync.Mutex

	maxHalfOpen int
	maxPerIP    int
	halfOpen    int
	active      map[remoteAddressKey]int
}

func newConnectionLimiter(maxHalfOpen, maxPerIP int) *connectionLimiter {
	return &connectionLimiter{
		maxHalfOpen: maxHalfOpen,
		maxPerIP:    maxPerIP,
		active:      make(map[remoteAddressKey]int),
	}
}

// connectionSlot is one admitted inbound connection.
type connectionSlot struct {
	limiter *connectionLimiter
	ip      remoteAddressKey
	// Guarded by limiter.mu.
	halfOpen bool
}

type connectionSlotKey struct{}

func (l *connectionLimiter) acquire(addr net.Addr) (*connectionSlot, bool) {
	ip := remoteIPKey(addr)

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.halfOpen >= l.maxHalfOpen || l.active[ip] >= l.maxPerIP {
		return nil, false
	}
	l.halfOpen++
	l.active[ip]++
	return &connectionSlot{limiter: l, ip: ip, halfOpen: true}, true
}

func (s *connectionSlot) finishHandshake() {
	s.limiter.mu.Lock()
	s.finishHandshakeLocked()
	s.limiter.mu.Unlock()
}

func (s *connectionSlot) finishHandshakeLocked() {
	if s.halfOpen {
		s.halfOpen = false
		s.limiter.halfOpen--
	}
}

// release must be called once, when the connection is gone.
func (s *connectionSlot) release() {
	l := s.limiter
	l.mu.Lock()
	defer l.mu.Unlock()

	s.finishHandshakeLocked()
	if l.active[s.ip] <= 1 {
		delete(l.active, s.ip)
	} else {
		l.active[s.ip]--
	}
}

type remoteAddressKey struct {
	addr     netip.Addr
	fallback string
}

func remoteIPKey(addr net.Addr) remoteAddressKey {
	if udp, ok := addr.(*net.UDPAddr); ok {
		ip := udp.AddrPort().Addr()
		if ip.IsValid() {
			return remoteAddressKey{addr: ip.Unmap()}
		}
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err == nil {
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
			return remoteAddressKey{addr: ip.Unmap()}
		}
		return remoteAddressKey{fallback: host}
	}
	return remoteAddressKey{fallback: addr.String()}
}

// defaultQUICConfig returns the default quic-go settings for TON connections.
func defaultQUICConfig(limits Limits) *quicgo.Config {
	uniLimit := int64(-1)
	if limits.MessageUniStreams {
		uniLimit = limits.MaxIncomingStreams
	}
	return &quicgo.Config{
		Versions:                       []quicgo.Version{quicgo.Version1},
		MaxIdleTimeout:                 15 * time.Second,
		KeepAlivePeriod:                5 * time.Second,
		InitialStreamReceiveWindow:     defaultInitialStreamReceiveWindow,
		MaxStreamReceiveWindow:         defaultMaxStreamReceiveWindow,
		InitialConnectionReceiveWindow: defaultInitialConnectionReceiveWindow,
		MaxConnectionReceiveWindow:     defaultMaxConnectionReceiveWindow,
		MaxIncomingStreams:             limits.MaxIncomingStreams,
		MaxIncomingUniStreams:          uniLimit,
	}
}

// ---------------------------------------------------------------------------
// Server
// ---------------------------------------------------------------------------

// Server accepts TON QUIC connections on a net.PacketConn and dispatches
// inbound query/message streams to a Handler.
type Server struct {
	handler Handler
	// paths, when set, hands every new connection to the Gateway that owns it
	// so the path can be reused for outbound traffic.
	paths     *Gateway
	limits    Limits
	admission *streamAdmission
	receive   *receiveAdmission

	defaultID  Identity
	identities *identityRegistry

	tlsConf         *forktls.Config
	quicConf        *quicgo.Config
	connLimiter     *connectionLimiter
	connRateLimiter *newConnectionRateLimiter

	mu   sync.Mutex
	tr   *quicgo.Transport
	ln   *quicgo.Listener
	done chan struct{}

	started   bool
	ready     chan struct{}
	readyOnce sync.Once
	readyErr  error
	closeOnce sync.Once
	closeErr  error
}

// NewServer builds a Server hosting the given Ed25519 identities. The first key
// is the default identity used when a client sends no SNI; additional keys are
// reachable by their ADNL-id SNI.
func NewServer(handler Handler, keys ...ed25519.PrivateKey) (*Server, error) {
	return NewServerWithLimits(handler, DefaultLimits(), keys...)
}

// NewServerWithLimits builds a Server with explicit per-instance resource
// limits.
func NewServerWithLimits(handler Handler, limits Limits, keys ...ed25519.PrivateKey) (*Server, error) {
	if handler.OnQuery == nil {
		return nil, errors.New("quic: Handler.OnQuery is required")
	}
	if err := limits.validate(); err != nil {
		return nil, err
	}

	identities, err := newIdentityRegistry(keys...)
	if err != nil {
		return nil, err
	}

	return newServer(handler, limits, identities, nil, nil), nil
}

func newServer(
	handler Handler,
	limits Limits,
	identities *identityRegistry,
	admission *streamAdmission,
	paths *Gateway,
) *Server {
	if admission == nil {
		admission = newStreamAdmission(
			limits.MaxConcurrentIncomingStreams,
			limits.MaxBufferedIncomingBytes,
		)
	}

	var receive *receiveAdmission
	if paths == nil {
		receive = newReceiveAdmission(limits)
	} else {
		receive = paths.receive
	}
	s := &Server{
		handler:         handler,
		paths:           paths,
		limits:          limits,
		admission:       admission,
		receive:         receive,
		defaultID:       identities.defaultIdentity(),
		identities:      identities,
		quicConf:        defaultQUICConfig(limits),
		connLimiter:     newConnectionLimiter(defaultMaxHalfOpenConnections, limits.MaxConnectionsPerIP),
		connRateLimiter: newConnectionRateLimits(limits),
		done:            make(chan struct{}),
		ready:           make(chan struct{}),
	}
	s.tlsConf = s.buildTLSConfig()
	return s
}

// SetPeerMTU changes the admission limit sampled at the start of each new
// incoming stream. Nil restores the configured MaxObjectSize.
func (s *Server) SetPeerMTU(classify PeerMTU) {
	if classify == nil {
		s.receive.peerMTU.Store(nil)
		return
	}
	s.receive.peerMTU.Store(&classify)
}

// SetReceiveClassifier selects the egress class and, when configured, the
// receive partition for authenticated peers. A nil classifier treats peers as ordinary.
func (s *Server) SetReceiveClassifier(classifier ReceiveClassifier) {
	s.receive.setClassifier(classifier)
}

// AddIdentity makes an Ed25519 identity available to new QUIC handshakes.
// Adding the same identity more than once is a no-op.
func (s *Server) AddIdentity(key ed25519.PrivateKey) error {
	_, err := s.identities.add(key)
	return err
}

// RemoveIdentity removes a non-default identity from new QUIC handshakes.
// Connections authenticated before removal remain active.
func (s *Server) RemoveIdentity(publicKey ed25519.PublicKey) error {
	id, err := idFromPublicKey(publicKey)
	if err != nil {
		return err
	}
	return s.identities.remove(id)
}

func (s *Server) buildTLSConfig() *forktls.Config {
	return &forktls.Config{
		MinVersion:             forktls.VersionTLS13,
		NextProtos:             []string{ALPN},
		ClientAuth:             forktls.RequireAnyClientCert, // mutual RPK
		SessionTicketsDisabled: true,                         // every conn re-verifies the peer key
		RawPublicKeys: &forktls.RawPublicKeyConfig{
			PrivateKey: s.defaultID.key,
			GetPrivateKey: func(sni string) (ed25519.PrivateKey, error) {
				if sni == "" {
					return nil, nil
				}
				id, err := parseSNI(sni)
				if err != nil {
					return nil, err
				}
				identity, err := s.identities.get(id)
				if err == nil {
					return identity.key, nil
				}
				return nil, fmt.Errorf("quic: unknown SNI identity %s", id)
			},
			// Accept any client key; the per-connection ADNL id is read from
			// the handshake state after completion.
			Verify: func(ed25519.PublicKey) error { return nil },
		},
	}
}

// Serve listens on pc and blocks serving connections until Close is called or a
// fatal accept error occurs.
func (s *Server) Serve(pc net.PacketConn) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("quic: server is already started")
	}
	select {
	case <-s.done:
		s.mu.Unlock()
		s.finishReady(ErrServerClosed)
		return ErrServerClosed
	default:
	}
	s.started = true
	s.mu.Unlock()

	tr := &quicgo.Transport{
		Conn:              pc,
		StatelessResetKey: s.statelessResetKey(pc.LocalAddr()),
		VerifySourceAddress: func(net.Addr) bool {
			return true
		},
		ConnContext: s.connContext,
	}
	ln, err := tr.Listen(s.tlsConf, s.quicConf)
	if err != nil {
		tr.Close()
		err = fmt.Errorf("quic: listen: %w", err)
		s.finishReady(err)
		return err
	}

	s.mu.Lock()
	s.tr = tr
	s.ln = ln
	select {
	case <-s.done:
		s.mu.Unlock()
		_ = ln.Close()
		_ = tr.Close()
		s.finishReady(ErrServerClosed)
		return nil
	default:
	}
	s.mu.Unlock()
	s.finishReady(nil)

	for {
		conn, err := ln.Accept(context.Background())
		if err != nil {
			select {
			case <-s.done:
				return nil
			default:
				return fmt.Errorf("quic: accept: %w", err)
			}
		}
		go s.serveConn(conn)
	}
}

// statelessResetKey is the same after a restart at the same address. A process that was killed
// closed no connection, and what its peers still send into those is then answered with a
// reset: they connect anew at once and not after the idle timeout.
//
// The address is a part of the key because several servers may have one identity. A server
// that does not know a live connection of another one must not tell its token
// (RFC 9000, section 21.11).
func (s *Server) statelessResetKey(addr net.Addr) *quicgo.StatelessResetKey {
	mac := hmac.New(sha256.New, s.defaultID.key.Seed())
	mac.Write([]byte("ton quic stateless reset " + addr.String()))

	return (*quicgo.StatelessResetKey)(mac.Sum(nil))
}

// WaitReady waits until the server listener is ready or startup fails.
func (s *Server) WaitReady(ctx context.Context) error {
	select {
	case <-s.ready:
		return s.readyErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) finishReady(err error) {
	s.readyOnce.Do(func() {
		s.readyErr = err
		close(s.ready)
	})
}

func (s *Server) connContext(ctx context.Context, info *quicgo.ClientInfo) (context.Context, error) {
	slot, ok := s.connLimiter.acquire(info.RemoteAddr)
	if !ok {
		return nil, errTooManyConnections
	}
	if err := s.connRateLimiter.allow(info.RemoteAddr); err != nil {
		slot.release()
		return nil, err
	}
	context.AfterFunc(ctx, slot.release)
	return context.WithValue(ctx, connectionSlotKey{}, slot), nil
}

func (s *Server) serveConn(conn *quicgo.Conn) {
	conn.Context().Value(connectionSlotKey{}).(*connectionSlot).finishHandshake()

	peerKey, err := peerPublicKey(conn)
	if err != nil {
		conn.CloseWithError(1, "unauthenticated peer")
		return
	}
	peer := adnlIDFromKey(peerKey)
	local, ok := s.localID(conn)
	if !ok {
		conn.CloseWithError(1, "malformed SNI")
		return
	}
	if !s.identities.has(local) {
		conn.CloseWithError(1, "local identity removed")
		return
	}
	receive := newReceiveConnection(s.limits, s.receive, [32]byte(peerKey))
	receive.idle = newInboundIdle(receive, conn, s.limits.OrdinaryInactivityTimeout)
	defer receive.idle.stop()
	s.receive.addInbound(conn, receive, s.connRateLimiter)
	defer s.receive.removeInbound(conn)
	ctx := conn.Context()
	receive.bindEgress(conn)
	buffer := receive.trackInboundMemory()
	defer buffer.close()
	if s.receive.rejectOrdinaryInbound(conn) {
		return
	}
	s.receive.evictOrdinaryOver(s.limits.MaxConnections)

	var handler streamHandler
	if s.paths != nil {
		handler, err = s.paths.handlePath(ctx, local, peer, peerKey, conn, receive)
		if err != nil {
			conn.CloseWithError(1, "path rejected")
			return
		}
	} else {
		handler = directStreamHandler{handler: s.handler, peerKey: peerKey}
	}

	serveConnStreams(ctx, conn, s.admission, s.limits, handler, receive)
}

func (s *Server) localID(conn *quicgo.Conn) (adnlID, bool) {
	sni := conn.ConnectionState().TLS.ServerName
	if sni == "" {
		return s.defaultID.id, true
	}
	id, err := parseSNI(sni)
	if err != nil {
		// The same parseSNI already succeeded in GetPrivateKey during the
		// handshake; fail closed rather than serve as another identity.
		return adnlID{}, false
	}
	return id, true
}

// directStreamHandler dispatches admitted streams to a Server's Handler
// callbacks for one authenticated peer.
type directStreamHandler struct {
	handler Handler
	peerKey ed25519.PublicKey
}

func (h directStreamHandler) handleQuery(ctx context.Context, payload []byte) ([]byte, error) {
	return h.handler.OnQuery(ctx, h.peerKey, payload)
}

func (h directStreamHandler) handleMessage(ctx context.Context, payload []byte) {
	if h.handler.OnMessage != nil {
		h.handler.OnMessage(ctx, h.peerKey, payload)
	}
}

// Accept at most one waiting stream of each kind. Both directions then compete
// for the same connection and process budgets. An idle accept loop cannot
// hold the only available handler slot.
func serveConnStreams(ctx context.Context, conn *quicgo.Conn, admission *streamAdmission, limits Limits, handler streamHandler, receive *receiveConnection) {
	if limits.MessageUniStreams {
		go func() {
			for {
				st, err := conn.AcceptUniStream(ctx)
				if err != nil || receive.admission.rejectOrdinaryInbound(conn) {
					return
				}
				limit := receive.requestLimit(limits.MaxObjectSize)
				lease := receive.acquireStream(ctx, admission, limits)
				if lease == nil {
					st.CancelRead(1)
					continue
				}
				go func() {
					defer receive.finishIncomingStream()
					defer lease.release()
					id, payload, err := readIncomingBoxedObject(st, limit, limits, lease)
					if err != nil || id != idQuicMessage || !lease.dispatch() {
						receive.admission.observeStreamReadError(conn, err)
						st.CancelRead(1)
						return
					}
					handler.handleMessage(ctx, payload)
				}()
			}
		}()
	}
	for {
		st, err := conn.AcceptStream(ctx)
		if err != nil || receive.admission.rejectOrdinaryInbound(conn) {
			return
		}
		requestLimits := limits
		requestLimits.MaxObjectSize = receive.requestLimit(limits.MaxObjectSize)
		lease := receive.acquireStream(ctx, admission, limits)
		if lease == nil {
			st.CancelRead(1)
			st.CancelWrite(1)
			continue
		}
		go func() {
			defer receive.finishIncomingStream()
			serveAdmittedStream(ctx, conn, st, lease, handler, requestLimits)
		}()
	}
}

func (c *receiveConnection) acquireStream(ctx context.Context, admission *streamAdmission, limits Limits) *streamAdmissionLease {
	c.idle.touch()
	lease := c.lease(admission)
	if !c.connection.acquireSlot(ctx.Done(), lease.pendingUntil) {
		return nil
	}
	if lease.admission != nil && c.connection.activeStreams() > limits.guaranteedStreamsPerConnection() {
		if !lease.admission.acquireSlot(ctx.Done(), lease.pendingUntil) {
			c.connection.releaseSlot()
			return nil
		}
		lease.globalSlot = true
	}
	return lease
}

func (c *receiveConnection) finishIncomingStream() {
	c.idle.touch()
	c.connection.releaseSlot()
}

func serveAdmittedStream(
	ctx context.Context,
	conn *quicgo.Conn,
	st *quicgo.Stream,
	lease *streamAdmissionLease,
	handler streamHandler,
	limits Limits,
) {
	defer lease.release()

	id, payload, err := readIncomingBoxedObject(st, limits.MaxObjectSize, limits, lease)
	if err != nil {
		lease.peer.admission.observeStreamReadError(conn, err)
		st.CancelRead(1)
		st.Close()
		return
	}

	switch id {
	case idQuicQuery:
		if !lease.dispatch() {
			st.CancelWrite(1)
			return
		}
		answer, herr := handler.handleQuery(st.Context(), payload)
		lease.finishWork()
		if herr != nil {
			st.CancelWrite(1)
			return
		}
		send, err := lease.peer.reserveSend(len(answer), false)
		if err != nil {
			st.CancelWrite(1)
			return
		}
		defer send.release()
		if err = writeAnswerWithIdleDeadline(st, answer, limits); err != nil {
			st.CancelWrite(1)
		}
	case idQuicMessage:
		if !lease.dispatch() {
			st.CancelWrite(1)
			return
		}
		handler.handleMessage(ctx, payload)
		lease.finishWork()
		// The C++ node replies with an empty, FIN-terminated stream.
		_ = st.Close()
	default:
		st.CancelRead(1)
		st.CancelWrite(1)
	}
}

// An idle deadline rather than one absolute budget: a peer that grants no
// flow-control credit is still cut off, a slow one that keeps draining is not.
func writeAnswerWithIdleDeadline(st *quicgo.Stream, answer []byte, limits Limits) error {
	w := &idleDeadlineWriter{st: st}
	var hardStop time.Time
	if limits.StreamTotalTimeout > 0 {
		hardStop = time.Now().Add(limits.StreamTotalTimeout)
	}
	w.d.init(st.SetWriteDeadline, limits.StreamWriteTimeout(), hardStop)
	defer func() { _ = st.SetWriteDeadline(time.Time{}) }()
	return writeBoxedObjectVia(w, st, idQuicAnswer, answer)
}

// Close stops the server. The PacketConn passed to Serve remains owned by the
// caller and must be closed separately.
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		close(s.done)
		ln := s.ln
		tr := s.tr
		s.mu.Unlock()

		s.finishReady(ErrServerClosed)

		if ln != nil {
			s.closeErr = ln.Close()
		}
		if tr != nil {
			if closeErr := tr.Close(); s.closeErr == nil {
				s.closeErr = closeErr
			}
		}
	})
	return s.closeErr
}

// ---------------------------------------------------------------------------
// Client
// ---------------------------------------------------------------------------

// Client is an outbound TON QUIC connection to a single peer.
type Client struct {
	messageUniStreams bool
	conn              *quicgo.Conn
	peerKey           ed25519.PublicKey
	peer              adnlID
	maxObjectSize     int64
	receive           *receiveConnection
}

// Dial establishes a TON QUIC connection to addr ("host:port"), authenticating
// with localKey and requiring the server to present expectedPeer's raw public
// key. The context bounds the handshake.
func Dial(ctx context.Context, addr string, localKey ed25519.PrivateKey, expectedPeer ed25519.PublicKey) (*Client, error) {
	return DialWithLimits(ctx, addr, localKey, expectedPeer, DefaultLimits())
}

// DialWithLimits establishes a standalone TON QUIC connection with explicit
// per-instance limits.
func DialWithLimits(ctx context.Context, addr string, localKey ed25519.PrivateKey, expectedPeer ed25519.PublicKey, limits Limits) (*Client, error) {
	if err := limits.validate(); err != nil {
		return nil, err
	}

	local, err := NewIdentity(localKey)
	if err != nil {
		return nil, err
	}

	return dialIdentity(ctx, addr, local, expectedPeer, limits)
}

func dialIdentity(ctx context.Context, addr string, local Identity, expectedPeer ed25519.PublicKey, limits Limits) (*Client, error) {
	expectedPeerID, err := idFromPublicKey(expectedPeer)
	if err != nil {
		return nil, err
	}
	remoteAddr, err := parseDialEndpoint(addr)
	if err != nil {
		return nil, err
	}
	tlsConf := clientTLSConfig(local, expectedPeerID)

	// Before DialAddr opens its private UDP socket: passing the numeric endpoint
	// keeps the fork's resolve-error path from leaking it.
	conn, err := quicgo.DialAddr(ctx, remoteAddr.String(), tlsConf, dialQUICConfig(defaultQUICConfig(limits)))
	if err != nil {
		return nil, fmt.Errorf("quic: dial %s: %w", addr, err)
	}

	client, err := authenticatedClient(conn, expectedPeerID, limits.MaxObjectSize, limits.MessageUniStreams)
	if err != nil {
		return nil, err
	}
	client.receive = newReceiveConnection(limits, newReceiveAdmission(limits), [32]byte(client.peerKey))
	client.receive.bindEgress(conn)
	return client, nil
}

func (s *Server) dialIdentity(ctx context.Context, addr string, local Identity, expectedPeer adnlID) (*Client, error) {
	if err := s.WaitReady(ctx); err != nil {
		return nil, err
	}

	s.mu.Lock()
	tr := s.tr
	s.mu.Unlock()
	if tr == nil {
		return nil, ErrServerClosed
	}

	return dialOn(ctx, tr, s.quicConf, addr, local, expectedPeer, s.limits.MaxObjectSize)
}

// The handshake shared by the server and client transports, which differ only in
// which quic-go transport and config they own.
func dialOn(
	ctx context.Context,
	tr *quicgo.Transport,
	conf *quicgo.Config,
	addr string,
	local Identity,
	expectedPeer adnlID,
	maxObjectSize int64,
) (*Client, error) {
	remoteAddr, err := parseDialEndpoint(addr)
	if err != nil {
		return nil, err
	}

	conn, err := tr.Dial(ctx, remoteAddr, clientTLSConfig(local, expectedPeer), dialQUICConfig(conf))
	if err != nil {
		return nil, gatewayHandshakeError(ctx, addr, err)
	}
	client, err := authenticatedClient(conn, expectedPeer, maxObjectSize, conf.MaxIncomingUniStreams >= 0)
	if err != nil {
		return nil, gatewayHandshakeError(ctx, addr, err)
	}
	return client, nil
}

func gatewayHandshakeError(ctx context.Context, addr string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
		return fmt.Errorf("quic: dial %s: %w: %w", addr, ctxErr, err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, quicgo.ErrTransportClosed) || errors.Is(err, quicgo.ErrServerClosed) || err == net.ErrClosed {
		return fmt.Errorf("quic: dial %s: %w", addr, err)
	}
	return fmt.Errorf("%w for %s: %w", ErrHandshakeFailed, addr, err)
}

func dialQUICConfig(listener *quicgo.Config) *quicgo.Config {
	if listener.MaxIncomingUniStreams < 0 {
		return listener
	}
	dial := listener.Clone()
	dial.MaxIncomingStreams = -1
	dial.MaxIncomingUniStreams = -1
	return dial
}

// The ADNL id is the hash of the raw public key, so matching it authenticates
// the peer exactly as matching the key does.
func clientTLSConfig(local Identity, expectedPeer adnlID) *forktls.Config {
	return &forktls.Config{
		MinVersion:             forktls.VersionTLS13,
		NextProtos:             []string{ALPN},
		ServerName:             expectedPeer.sni(),
		SessionTicketsDisabled: true, // every conn re-verifies the peer key
		RawPublicKeys: &forktls.RawPublicKeyConfig{
			PrivateKey: local.key,
			Verify: func(peer ed25519.PublicKey) error {
				peerID, err := idFromPublicKey(peer)
				if err != nil {
					return err
				}
				if peerID != expectedPeer {
					return fmt.Errorf("quic: server key %s does not match expected %s", peerID, expectedPeer)
				}
				return nil
			},
		},
	}
}

func authenticatedClient(conn *quicgo.Conn, expectedPeerID adnlID, maxObjectSize int64, messageUniStreams bool) (*Client, error) {
	peerKey, err := peerPublicKey(conn)
	if err != nil {
		conn.CloseWithError(1, "peer id")
		return nil, err
	}
	peer := adnlIDFromKey(peerKey)
	if peer != expectedPeerID {
		conn.CloseWithError(1, "peer mismatch")
		return nil, fmt.Errorf("quic: connected peer %s != expected %s", peer, expectedPeerID)
	}

	return &Client{conn: conn, peerKey: peerKey, peer: peer, maxObjectSize: maxObjectSize, messageUniStreams: messageUniStreams}, nil
}

// PeerID returns a copy of the authenticated ADNL id of the remote endpoint.
func (c *Client) PeerID() []byte { return c.peer.bytes() }

// PeerKey returns a copy of the authenticated Ed25519 public key of the remote endpoint.
func (c *Client) PeerKey() ed25519.PublicKey {
	return append(ed25519.PublicKey(nil), c.peerKey...)
}

func (c *Client) localStreamDeadline(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return time.Now().Add(c.receive.admission.reservedTimeout)
}

// Query sends a quic.query and returns the quic.answer payload. A positive
// maxAnswer is the whole boxed response stream cap and may exceed the default
// object size.
func (c *Client) Query(ctx context.Context, payload []byte, maxAnswer int64) ([]byte, error) {
	if err := validateBoxedObjectSize(payload, c.maxObjectSize); err != nil {
		return nil, fmt.Errorf("quic: query: %w", err)
	}

	send, err := c.receive.reserveSend(len(payload), true)
	if err != nil {
		return nil, err
	}
	defer send.release()

	// OpenStreamSync, not OpenStream: with the peer's MAX_STREAMS credit
	// momentarily exhausted OpenStream turns ordinary backpressure into a hard
	// error. The peer returns credit as it serves streams, and ctx bounds the wait.
	st, err := c.conn.OpenStreamSync(ctx)
	if err != nil {
		return nil, fmt.Errorf("quic: open stream: %w", err)
	}
	stopCancel := cancelStreamOnContext(ctx, st)
	defer stopCancel()

	_ = st.SetDeadline(c.localStreamDeadline(ctx))

	if err := writeBoxedObject(st, idQuicQuery, payload); err != nil {
		st.CancelWrite(1)
		st.CancelRead(1)
		return nil, ctxErrOr(ctx, "write query", err)
	}

	limit := maxAnswer
	if limit <= 0 {
		limit = c.maxObjectSize
	}
	var lease *streamAdmissionLease
	if c.receive != nil && c.receive.admission.reserved != nil {
		lease = c.receive.lease(nil)
		defer lease.release()
	}
	id, ansPayload, err := readBoxedObjectAdmitted(st, limit, lease)
	if err != nil {
		st.CancelRead(1)
		return nil, ctxErrOr(ctx, "read answer", err)
	}
	if id != idQuicAnswer {
		st.CancelRead(1)
		return nil, fmt.Errorf("quic: expected quic.answer, got id 0x%08x", id)
	}
	return ansPayload, nil
}

// SendMessage sends a fire-and-forget quic.message.
func (c *Client) SendMessage(ctx context.Context, payload []byte) error {
	return c.sendMessageParts(ctx, nil, payload)
}

// SendMessageParts sends one fire-and-forget quic.message from two immutable
// payload segments. It avoids joining a stable overlay prefix with a prepared
// broadcast body for every recipient.
func (c *Client) SendMessageParts(ctx context.Context, prefix, body []byte) error {
	return c.sendMessageParts(ctx, prefix, body)
}

func (c *Client) sendMessageParts(ctx context.Context, prefix, body []byte) error {
	payloadLen := len(prefix) + len(body)
	if payloadLen < len(prefix) {
		return fmt.Errorf("quic: message: payload size overflow")
	}
	if err := validateBoxedObjectPayloadSize(payloadLen, c.maxObjectSize); err != nil {
		return fmt.Errorf("quic: message: %w", err)
	}

	send, err := c.receive.reserveSend(payloadLen, true)
	if err != nil {
		return err
	}
	defer send.release()

	if c.messageUniStreams {
		if err := ctx.Err(); err != nil {
			return err
		}
		st, err := c.conn.OpenUniStream()
		if err == nil {
			cancel := context.AfterFunc(ctx, func() { st.CancelWrite(1) })
			defer cancel()
			_ = st.SetWriteDeadline(c.localStreamDeadline(ctx))
			if err := writeBoxedObjectPartsVia(st, st, idQuicMessage, prefix, body); err != nil {
				st.CancelWrite(1)
				return ctxErrOr(ctx, "write one-way message", err)
			}
			return nil
		}
		// Older peers may grant only bidirectional credit. This is also the
		// reference sender's policy when one-way credit has been exhausted.
		var exhausted *quicgo.StreamLimitReachedError
		if !errors.As(err, &exhausted) {
			return ctxErrOr(ctx, "open one-way stream", err)
		}
	}

	// See Query: waiting for stream credit under ctx beats failing the send.
	st, err := c.conn.OpenStreamSync(ctx)
	if err != nil {
		return fmt.Errorf("quic: open stream: %w", err)
	}
	stopCancel := cancelStreamOnContext(ctx, st)
	defer stopCancel()

	_ = st.SetWriteDeadline(c.localStreamDeadline(ctx))
	if err := writeBoxedObjectParts(st, idQuicMessage, prefix, body); err != nil {
		st.CancelWrite(1)
		st.CancelRead(1)
		return ctxErrOr(ctx, "write message", err)
	}
	// Fire-and-forget: the peer sends back an empty FIN-terminated stream,
	// which we don't need.
	st.CancelRead(1)
	return nil
}

// Prefers the context's own error: a cancelled call should report why it was cut
// short, not the I/O failure that cancelling caused.
func ctxErrOr(ctx context.Context, what string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return fmt.Errorf("quic: %s: %w", what, err)
}

func cancelStreamOnContext(ctx context.Context, st *quicgo.Stream) func() bool {
	return context.AfterFunc(ctx, func() {
		st.CancelRead(1)
		st.CancelWrite(1)
	})
}

// Close tears down the connection.
func (c *Client) Close() error {
	c.receive.closeEgress()
	return c.conn.CloseWithError(0, "")
}

// ---------------------------------------------------------------------------
// Stream helpers
// ---------------------------------------------------------------------------

// Recycled only after a fully successful write: after an error the fork's
// SendStream may still reference the slice, so it must be left to the GC.
var wireBuffers = sync.Pool{
	New: func() any {
		buf := make([]byte, directWriteObjectThreshold+16)
		return &buf
	},
}

// writeBoxedObject writes a boxed <id> data:bytes object and closes the stream's send side (FIN).
func writeBoxedObject(st *quicgo.Stream, id uint32, payload []byte) error {
	return writeBoxedObjectPartsVia(st, st, id, nil, payload)
}

func writeBoxedObjectParts(st *quicgo.Stream, id uint32, prefix, body []byte) error {
	return writeBoxedObjectPartsVia(st, st, id, prefix, body)
}

// Split from writeBoxedObject so the answer path can wrap the stream in an
// idle-deadline writer while small objects keep the pooled single-write path.
func writeBoxedObjectVia(w io.Writer, st *quicgo.Stream, id uint32, payload []byte) error {
	return writeBoxedObjectPartsVia(w, st, id, nil, payload)
}

func writeBoxedObjectPartsVia(w io.Writer, st io.Closer, id uint32, prefix, body []byte) error {
	payloadLen := len(prefix) + len(body)
	if payloadLen < len(prefix) {
		return fmt.Errorf("payload size overflow")
	}
	if payloadLen < directWriteObjectThreshold {
		if err := writeSmallBoxedObject(w, id, prefix, body, payloadLen, &wireBuffers); err != nil {
			return err
		}
		return st.Close()
	}

	if err := writeBoxedObjectPartsTo(w, id, prefix, body); err != nil {
		return err
	}
	return st.Close()
}

func writeSmallBoxedObject(w io.Writer, id uint32, prefix, body []byte, payloadLen int, buffers *sync.Pool) error {
	header, headerLen, pad, total, err := boxedObjectHeader(id, payloadLen)
	if err != nil {
		return err
	}
	buf := buffers.Get().(*[]byte)
	wire := (*buf)[:total]
	copy(wire, header[:headerLen])
	offset := headerLen + copy(wire[headerLen:], prefix)
	copy(wire[offset:], body)
	clear(wire[total-pad:])
	if err = writeFull(w, wire); err != nil {
		// The QUIC writer may still own wire after an error.
		return err
	}

	buffers.Put(buf)
	return nil
}

func validateBoxedObjectSize(payload []byte, maxSize int64) error {
	return validateBoxedObjectPayloadSize(len(payload), maxSize)
}

func validateBoxedObjectPayloadSize(payloadLen int, maxSize int64) error {
	_, _, _, total, err := boxedObjectHeader(0, payloadLen)
	if err != nil {
		return err
	}
	if maxSize <= 0 || int64(total) > maxSize {
		return fmt.Errorf("quic: stream object exceeds %d bytes", maxSize)
	}
	return nil
}

func writeBoxedObjectTo(w io.Writer, id uint32, payload []byte) error {
	return writeBoxedObjectPartsTo(w, id, nil, payload)
}

func writeBoxedObjectPartsTo(w io.Writer, id uint32, prefix, body []byte) error {
	payloadLen := len(prefix) + len(body)
	if payloadLen < len(prefix) {
		return fmt.Errorf("payload size overflow")
	}
	header, headerLen, pad, _, err := boxedObjectHeader(id, payloadLen)
	if err != nil {
		return err
	}
	if err = writeFull(w, header[:headerLen]); err != nil {
		return err
	}
	if len(prefix) > 0 {
		if err = writeFull(w, prefix); err != nil {
			return err
		}
	}
	if err = writeFull(w, body); err != nil {
		return err
	}
	if pad > 0 {
		var zeros [3]byte
		if err = writeFull(w, zeros[:pad]); err != nil {
			return err
		}
	}
	return nil
}

func writeFull(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func readBoxedObject(r io.Reader, maxSize int64) (uint32, []byte, error) {
	return readBoxedObjectAdmitted(r, maxSize, nil)
}

// How much payload is charged and read at a time before the stream has proven
// itself, bounding what a peer gets for free by declaring a huge length.
const payloadReadChunk = 64 << 10

// Past this a stream is treated as real and the rest is allocated in one go, so a
// legitimate multi-MiB broadcast does not pay repeated regrow copies.
const payloadCommitThreshold = 1 << 20

const payloadStagingChunks = (payloadCommitThreshold + payloadReadChunk - 1) / payloadReadChunk

// Staging buffers keep the pre-commit reads independently owned. They are
// copied into the returned contiguous payload only after the stream has sent
// the whole pre-commit prefix. Pooling them removes the geometric grow churn
// without letting a header-only stream reserve payloadCommitThreshold bytes.
var payloadReadBuffers = sync.Pool{
	New: func() any {
		return new([payloadReadChunk]byte)
	},
}

// Charges admission one bounded chunk at a time before the pre-commit reads,
// so a header-only peer accounts for at most one chunk instead of its declared
// length. After the complete prefix proves progress, the remaining payload is
// committed in one charge before the final allocation and read.
func readAdmittedPayload(r io.Reader, payloadLen int, lease *streamAdmissionLease) ([]byte, error) {
	if payloadLen == 0 {
		return nil, nil
	}

	if payloadLen <= payloadReadChunk {
		if lease != nil {
			if err := lease.chargeBytes(int64(payloadLen)); err != nil {
				return nil, err
			}
		}

		payload := make([]byte, payloadLen)
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, err
		}
		return payload, nil
	}

	stagedLen := payloadLen
	if stagedLen > payloadCommitThreshold {
		stagedLen = payloadCommitThreshold
	}

	var staged [payloadStagingChunks]*[payloadReadChunk]byte
	stagedCount := 0
	read := 0
	for read < stagedLen {
		want := stagedLen - read
		if want > payloadReadChunk {
			want = payloadReadChunk
		}
		if lease != nil {
			if err := lease.chargeBytes(int64(want)); err != nil {
				releasePayloadReadBuffers(staged[:stagedCount])
				return nil, err
			}
		}

		buf := payloadReadBuffers.Get().(*[payloadReadChunk]byte)
		staged[stagedCount] = buf
		stagedCount++
		if _, err := io.ReadFull(r, buf[:want]); err != nil {
			releasePayloadReadBuffers(staged[:stagedCount])
			return nil, err
		}
		read += want
	}

	remaining := payloadLen - stagedLen
	if lease != nil && remaining > 0 {
		if err := lease.chargeBytes(int64(remaining)); err != nil {
			releasePayloadReadBuffers(staged[:stagedCount])
			return nil, err
		}
	}

	payload := make([]byte, payloadLen)
	offset := 0
	for i := 0; i < stagedCount; i++ {
		want := stagedLen - offset
		if want > payloadReadChunk {
			want = payloadReadChunk
		}
		copy(payload[offset:offset+want], staged[i][:want])
		offset += want
	}
	releasePayloadReadBuffers(staged[:stagedCount])

	if remaining > 0 {
		if _, err := io.ReadFull(r, payload[stagedLen:]); err != nil {
			return nil, err
		}
	}
	return payload, nil
}

func releasePayloadReadBuffers(buffers []*[payloadReadChunk]byte) {
	for _, buf := range buffers {
		payloadReadBuffers.Put(buf)
	}
}

// Idle windows can refresh on progress up to a fixed absolute deadline.
type idleDeadline struct {
	set  func(time.Time) error
	idle time.Duration

	deadline time.Time
	hardStop time.Time
}

func (d *idleDeadline) init(set func(time.Time) error, idle time.Duration, hardStop time.Time) {
	d.set, d.idle, d.hardStop = set, idle, hardStop
	d.arm(time.Now())
}

func (d *idleDeadline) arm(now time.Time) {
	deadline := now.Add(d.idle)
	if !d.hardStop.IsZero() && deadline.After(d.hardStop) {
		deadline = d.hardStop
	}
	d.deadline = deadline
	_ = d.set(deadline)
}

// Re-arms only once the window is more than half spent, so a large object does
// not touch the deadline setter on every chunk.
func (d *idleDeadline) progressed() {
	if now := time.Now(); d.deadline != d.hardStop && d.deadline.Sub(now) < d.idle/2 {
		d.arm(now)
	}
}

type idleDeadlineWriter struct {
	st *quicgo.Stream
	d  idleDeadline
}

func (w *idleDeadlineWriter) Write(p []byte) (int, error) {
	n, err := w.st.Write(p)
	if n > 0 {
		w.d.progressed()
	}
	return n, err
}

type deadlineReader interface {
	io.Reader
	SetReadDeadline(time.Time) error
}

type idleDeadlineReader struct {
	st io.Reader
	d  idleDeadline
}

func (r *idleDeadlineReader) Read(p []byte) (int, error) {
	n, err := r.st.Read(p)
	if n > 0 {
		r.d.progressed()
	}
	return n, err
}

// A stream's class deadline starts at application acceptance and remains fixed
// through slot acquisition and every read of the pending boxed object.
func readIncomingBoxedObject(st deadlineReader, maxSize int64, limits Limits, lease *streamAdmissionLease) (uint32, []byte, error) {
	r := &idleDeadlineReader{st: st}
	r.d.init(st.SetReadDeadline, limits.StreamReadTimeout, lease.pendingUntil)
	id, payload, err := readBoxedObjectAdmitted(r, maxSize, lease)
	if err == nil {
		_ = st.SetReadDeadline(time.Time{})
	}
	return id, payload, err
}

func readBoxedObjectAdmitted(r io.Reader, maxSize int64, lease *streamAdmissionLease) (uint32, []byte, error) {
	var header [12]byte
	if _, err := io.ReadFull(r, header[:5]); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}

	id := binary.LittleEndian.Uint32(header[:4])
	bytesHeaderLen := uint64(1)
	payloadLen := uint64(header[4])
	switch header[4] {
	case 0xFE:
		if _, err := io.ReadFull(r, header[5:8]); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return 0, nil, err
		}
		bytesHeaderLen = 4
		payloadLen = uint64(header[5]) | uint64(header[6])<<8 | uint64(header[7])<<16
	case 0xFF:
		if _, err := io.ReadFull(r, header[5:12]); err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return 0, nil, err
		}
		if header[9] != 0 || header[10] != 0 || header[11] != 0 {
			return 0, nil, errors.New("quic: extended TL bytes length exceeds uint32")
		}
		bytesHeaderLen = 8
		payloadLen = uint64(binary.LittleEndian.Uint32(header[5:9]))
	}

	bytesLen := bytesHeaderLen + payloadLen
	var pad uint64
	if rem := bytesLen % 4; rem != 0 {
		pad = 4 - rem
	}
	total := uint64(4) + bytesLen + pad
	if maxSize <= 0 || total > uint64(maxSize) {
		return 0, nil, fmt.Errorf("quic: stream object exceeds %d bytes", maxSize)
	}

	maxInt := uint64(^uint(0) >> 1)
	if payloadLen > maxInt {
		return 0, nil, fmt.Errorf("quic: payload size %d overflows int", payloadLen)
	}

	payload, err := readAdmittedPayload(r, int(payloadLen), lease)
	if err != nil {
		return 0, nil, err
	}
	if pad > 0 {
		// The padding must arrive, but its content is not inspected - matching
		// tl.fromBytes and td::TlParser::fetch_string.
		if _, err := io.ReadFull(r, header[:int(pad)]); err != nil {
			return 0, nil, err
		}
	}

	n, err := r.Read(header[:1])
	if n > 0 {
		return 0, nil, errors.New("quic: trailing bytes after boxed object")
	}
	if err == nil {
		return 0, nil, io.ErrNoProgress
	}
	if !errors.Is(err, io.EOF) {
		return 0, nil, err
	}
	return id, payload, nil
}

// peerPublicKey extracts the peer's Ed25519 public key from the RPK-authenticated TLS state.
func peerPublicKey(conn *quicgo.Conn) (ed25519.PublicKey, error) {
	pub := conn.ConnectionState().TLS.PeerRawPublicKey
	if len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("quic: peer did not present a raw public key")
	}
	return append(ed25519.PublicKey(nil), pub...), nil
}
