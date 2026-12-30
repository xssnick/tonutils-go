package liteclient

import (
	"context"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xssnick/tonutils-go/adnl"
	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/tl"
)

var Logger = func(v ...any) {}

const serverWriteDrainMax = 16

// serverClientReadTimeout bounds the wait for one complete packet, as in the C++
// node. Clients keep an idle connection open with pings: every 5 seconds in
// ConnectionPool and every 10 seconds in the C++ client.
const serverClientReadTimeout = 60 * time.Second

// ServerClientSendQueueSize is a per-client write queue size for new server connections.
// Set it before starting the server to override the default.
var ServerClientSendQueueSize = 100

type Server struct {
	keys           map[string]ed25519.PrivateKey
	trustedClients map[string]struct{}

	mx       sync.Mutex
	listener net.Listener

	queryHandler   func(ctx context.Context, client *ServerClient, queryID []byte, query tl.Serializable)
	queryPrecheck  func(ctx context.Context, client *ServerClient) (tl.Serializable, bool)
	disconnectHook func(client *ServerClient)
	connectHook    func(client *ServerClient) error
}

type ServerClient struct {
	conn      net.Conn
	wCrypt    cipher.Stream
	rCrypt    cipher.Stream
	serverKey ed25519.PublicKey

	sendQueue chan packetBuffer
	ctx       context.Context
	cancel    context.CancelFunc

	port uint16
	ip   string

	authMu        sync.RWMutex
	authPayload   []byte
	authenticated bool
	clientID      [32]byte
}

var adnlMessageQueryID = tl.CRC("adnl.message.query query_id:int256 query:bytes = adnl.Message")

func NewServer(keysList []ed25519.PrivateKey) *Server {
	return newServer(keysList, nil)
}

// NewServerWithTrustedClients creates a server which accepts ADNL queries only
// after the TCP client proves ownership of one of the supplied short key IDs.
// The allowlist and all authentication state are kept in memory.
func NewServerWithTrustedClients(
	keysList []ed25519.PrivateKey,
	trustedClientIDs [][32]byte,
) *Server {
	return newServer(keysList, trustedClientIDs)
}

func newServer(keysList []ed25519.PrivateKey, trustedClientIDs [][32]byte) *Server {
	list := map[string]ed25519.PrivateKey{}
	for _, k := range keysList {
		kid, err := tl.Hash(keys.PublicKeyED25519{Key: k.Public().(ed25519.PublicKey)})
		if err != nil {
			panic(err.Error())
		}

		list[string(kid)] = k
	}

	trusted := make(map[string]struct{}, len(trustedClientIDs))
	for _, id := range trustedClientIDs {
		trusted[string(id[:])] = struct{}{}
	}

	return &Server{
		keys:           list,
		trustedClients: trusted,
	}
}

// SetQueryHandler sets the query handler. It is called synchronously from the
// connection read loop, so it must not block: hand slow work to a goroutine or
// a pool owned by the application. Respond with client.Answer(queryID, resp),
// either inline or later from another goroutine; concurrency and its limits
// are fully owned by the application.
func (s *Server) SetQueryHandler(handler func(ctx context.Context, client *ServerClient, queryID []byte, query tl.Serializable)) {
	s.queryHandler = handler
}

func (s *Server) SetQueryPrecheck(handler func(ctx context.Context, client *ServerClient) (tl.Serializable, bool)) {
	s.queryPrecheck = handler
}

func (s *Server) SetDisconnectHook(hook func(client *ServerClient)) {
	s.disconnectHook = hook
}

func (s *Server) SetConnectionHook(hook func(client *ServerClient) error) {
	s.connectHook = hook
}

func (s *Server) Close() error {
	s.mx.Lock()
	lis := s.listener
	s.listener = nil
	s.mx.Unlock()

	if lis != nil {
		return lis.Close()
	}
	return nil
}

func (s *Server) Listen(addr string) error {
	s.mx.Lock()
	started := s.listener != nil
	s.mx.Unlock()
	if started {
		return fmt.Errorf("already started")
	}

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer listener.Close()

	return s.listen(listener)
}

// Serve accepts encrypted ADNL connections from listener until Close is
// called. It lets applications bind the socket synchronously before starting
// their lifecycle goroutine.
// If the server is already started, the supplied listener is left open.
func (s *Server) Serve(listener net.Listener) error {
	if listener == nil {
		return fmt.Errorf("listener is nil")
	}

	return s.listen(listener)
}

func (s *Server) listen(listener net.Listener) error {
	s.mx.Lock()
	if s.listener != nil {
		s.mx.Unlock()
		return fmt.Errorf("already started")
	}

	s.listener = listener
	s.mx.Unlock()

	for {
		conn, err := listener.Accept()
		if err != nil {
			s.mx.Lock()
			closed := listener != s.listener
			s.mx.Unlock()
			if closed {
				return nil
			}

			Logger("failed to accept connection:", err.Error())
			continue
		}

		var port uint64
		ip := conn.RemoteAddr().String()
		ipSplit := strings.LastIndex(conn.RemoteAddr().String(), ":")
		if ipSplit < 0 {
			ipSplit = len(ip)
		} else {
			port, _ = strconv.ParseUint(ip[ipSplit+1:], 10, 16)
		}

		clientCtx, cancelClient := context.WithCancel(context.Background())
		sc := &ServerClient{
			conn:      conn,
			sendQueue: make(chan packetBuffer, ServerClientSendQueueSize),
			ctx:       clientCtx,
			cancel:    cancelClient,
			ip:        ip[:ipSplit],
			port:      uint16(port),
		}

		if s.connectHook != nil {
			if err = s.connectHook(sc); err != nil {
				sc.Close()
				continue
			}
		}

		go s.serve(sc)
	}
}

func (s *Server) serve(client *ServerClient) {
	defer func() {
		client.Close()
		if s.disconnectHook != nil {
			s.disconnectHook(client)
		}
		Logger("["+client.conn.RemoteAddr().String()+"]", "connection was closed with a client")
	}()

	for {
		if client.wCrypt == nil {
			var buffer = make([]byte, 256)

			// 10 sec timeout for handshake
			_ = client.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			_, err := io.ReadFull(client.conn, buffer)
			if err != nil {
				Logger("["+client.conn.RemoteAddr().String()+"]", "failed to read from client:", err.Error())
				return
			}
			packet := buffer

			client.serverKey, client.wCrypt, client.rCrypt, err = s.processHandshake(packet)
			if err != nil {
				Logger("["+client.conn.RemoteAddr().String()+"]", "invalid handshake packet:", err.Error())
				return
			}
			Logger("["+client.conn.RemoteAddr().String()+"]", "handshake done")

			buf, err := buildPacket(nil)
			if err != nil {
				Logger("["+client.conn.RemoteAddr().String()+"]", "cannot build handshake response packet:", err.Error())
				return
			}

			if err = writeEncrypt(client.conn, client.wCrypt, buf.data); err != nil {
				buf.release()
				Logger("["+client.conn.RemoteAddr().String()+"]", "cannot write handshake response packet:", err.Error())
				return
			}
			buf.release()

			go client.writeLoop(client.ctx)

			continue
		}

		_ = client.conn.SetReadDeadline(time.Now().Add(serverClientReadTimeout))
		sz, err := readSize(client.conn, client.rCrypt)
		if err != nil {
			return
		}
		if sz <= 32 {
			return
		}

		packet, err := readData(client.conn, client.rCrypt, sz)
		if err != nil {
			return
		}
		data := packet

		checksum := data[len(data)-32:]
		data = data[:len(data)-32]

		if err = validatePacket(data, checksum); err != nil {
			releasePacketBuffer(packet)
			return
		}

		// skip nonce
		data = data[32:]
		if len(s.trustedClients) > 0 && !client.isAuthenticated() {
			if _, ok := rawADNLMessageQueryID(data); ok {
				releasePacketBuffer(packet)
				return
			}
		}

		if s.queryPrecheck != nil {
			if queryID, ok := rawADNLMessageQueryID(data); ok {
				if resp, stop := s.queryPrecheck(client.ctx, client); stop {
					if resp != nil {
						client.enqueue(adnl.MessageAnswer{ID: append([]byte(nil), queryID...), Data: resp})
					}
					releasePacketBuffer(packet)
					continue
				}
			}
		}

		var msg tl.Serializable
		if _, err = tl.Parse(&msg, data, true); err != nil {
			releasePacketBuffer(packet)
			Logger("failed to parse incoming message:", err.Error())
			return
		}
		releasePacketBuffer(packet)

		switch m := msg.(type) {
		case adnl.MessageQuery:
			if s.queryHandler == nil {
				Logger("failed to handle query: no handler set")
				return
			}

			query := m.Data
			if q, ok := m.Data.(LiteServerQuery); ok {
				query = q.Data
			}

			s.queryHandler(client.ctx, client, m.ID, query)
		case TCPAuthenticate:
			if !client.beginAuthentication(m.Nonce) {
				return
			}
		case TCPAuthenticationComplete:
			if !s.completeAuthentication(client, m) {
				return
			}
		case TCPPing:
			client.enqueue(TCPPong{RandomID: m.RandomID})
		default:
			Logger("failed to handle message: unsupported type")
			return
		}
	}
}

func (s *ServerClient) beginAuthentication(clientNonce []byte) bool {
	s.authMu.Lock()
	defer s.authMu.Unlock()

	if s.authenticated || s.authPayload != nil || len(clientNonce) == 0 || len(clientNonce) > 512 {
		return false
	}

	serverNonce := make([]byte, 256)
	if _, err := io.ReadFull(rand.Reader, serverNonce); err != nil {
		return false
	}

	s.authPayload = make([]byte, 0, len(clientNonce)+len(serverNonce))
	s.authPayload = append(s.authPayload, clientNonce...)
	s.authPayload = append(s.authPayload, serverNonce...)

	if !s.enqueue(TCPAuthenticationNonce{Nonce: serverNonce}) {
		clear(s.authPayload)
		s.authPayload = nil

		return false
	}

	return true
}

func (s *Server) completeAuthentication(client *ServerClient, complete TCPAuthenticationComplete) bool {
	client.authMu.Lock()
	defer client.authMu.Unlock()

	if client.authenticated || client.authPayload == nil {
		return false
	}
	defer func() {
		clear(client.authPayload)
		client.authPayload = nil
	}()

	var publicKey ed25519.PublicKey
	switch key := complete.PublicKey.(type) {
	case keys.PublicKeyED25519:
		publicKey = key.Key
	case *keys.PublicKeyED25519:
		publicKey = key.Key
	default:
		return false
	}
	if len(publicKey) != ed25519.PublicKeySize ||
		len(complete.Signature) != ed25519.SignatureSize ||
		!ed25519.Verify(publicKey, client.authPayload, complete.Signature) {
		return false
	}

	id, err := tl.Hash(keys.PublicKeyED25519{Key: publicKey})
	if err != nil {
		return false
	}
	if len(s.trustedClients) > 0 {
		if _, ok := s.trustedClients[string(id)]; !ok {
			return false
		}
	}

	copy(client.clientID[:], id)
	client.authenticated = true

	return true
}

func (s *ServerClient) isAuthenticated() bool {
	s.authMu.RLock()
	defer s.authMu.RUnlock()

	return s.authenticated
}

func rawADNLMessageQueryID(data []byte) ([]byte, bool) {
	if len(data) < 4+32 {
		return nil, false
	}
	if binary.LittleEndian.Uint32(data[:4]) != adnlMessageQueryID {
		return nil, false
	}

	return data[4 : 4+32], true
}

func (s *Server) processHandshake(packet []byte) (ed25519.PublicKey, cipher.Stream, cipher.Stream, error) {
	if len(packet) != 256 {
		return nil, nil, nil, fmt.Errorf("invalid packet len: %d", len(packet))
	}

	serverKey := s.keys[string(packet[:32])]
	if serverKey == nil {
		return nil, nil, nil, fmt.Errorf("incorrect server key in packet")
	}

	key, err := keys.SharedKey(serverKey, packet[32:64])
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to calc shared key: %w", err)
	}

	checksum := packet[64:96]

	k := []byte{
		key[0], key[1], key[2], key[3], key[4], key[5], key[6], key[7],
		key[8], key[9], key[10], key[11], key[12], key[13], key[14], key[15],
		checksum[16], checksum[17], checksum[18], checksum[19], checksum[20], checksum[21], checksum[22], checksum[23],
		checksum[24], checksum[25], checksum[26], checksum[27], checksum[28], checksum[29], checksum[30], checksum[31],
	}

	iv := []byte{
		checksum[0], checksum[1], checksum[2], checksum[3], key[20], key[21], key[22], key[23],
		key[24], key[25], key[26], key[27], key[28], key[29], key[30], key[31],
	}

	ctr, err := keys.NewCipherCtr(k, iv)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to calc cipher for rnd: %w", err)
	}

	rnd := packet[96:]
	// decrypt data
	ctr.XORKeyStream(rnd, rnd)

	// build ciphers for incoming packets and for outgoing
	w, err := keys.NewCipherCtr(rnd[:32], rnd[64:80])
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to calc cipher for w crypt: %w", err)
	}
	r, err := keys.NewCipherCtr(rnd[32:64], rnd[80:96])
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to calc cipher for r crypt: %w", err)
	}

	return serverKey.Public().(ed25519.PublicKey), w, r, nil
}

// Answer sends a response to a query received by the query handler. It can be
// called from any goroutine and never blocks: when the client send queue is
// full or the connection is closed, the answer is dropped and false is returned.
func (s *ServerClient) Answer(queryID []byte, resp tl.Serializable) bool {
	select {
	case <-s.ctx.Done():
		return false
	default:
	}
	return s.enqueue(adnl.MessageAnswer{ID: queryID, Data: resp})
}

func (s *ServerClient) enqueue(msg tl.Serializable) bool {
	if len(s.sendQueue) >= cap(s.sendQueue) {
		return false
	}

	packet, err := buildPacketSerialized(msg)
	if err != nil {
		Logger("failed to build response packet:", err.Error())
		return false
	}

	select {
	case s.sendQueue <- packet:
		return true
	default:
		packet.release()
		return false
	}
}

func (s *ServerClient) writeLoop(ctx context.Context) {
	defer s.releaseQueuedPackets()

	for {
		select {
		case <-ctx.Done():
			return
		case packet := <-s.sendQueue:
			var batch [serverWriteDrainMax]packetBuffer
			batch[0] = packet
			batchSize := 1

		drain:
			for batchSize < serverWriteDrainMax {
				select {
				case batch[batchSize] = <-s.sendQueue:
					batchSize++
				default:
					break drain
				}
			}

			if err := s.writeBatch(batch[:batchSize]); err != nil {
				Logger("failed to write message:", err.Error())
				s.Close()
				return
			}
		}
	}
}

func (s *ServerClient) writeBatch(packets []packetBuffer) error {
	defer releasePacketBatch(packets)

	var buffersRaw [serverWriteDrainMax][]byte
	var total int64
	for i, packet := range packets {
		s.wCrypt.XORKeyStream(packet.data, packet.data)
		buffersRaw[i] = packet.data
		total += int64(len(packet.data))
	}

	_ = s.conn.SetWriteDeadline(time.Now().Add(7 * time.Second))

	buffers := net.Buffers(buffersRaw[:len(packets)])
	written, err := buffers.WriteTo(s.conn)
	if err != nil {
		_ = s.conn.Close()
		return NetworkErr{err}
	}
	if written != total {
		_ = s.conn.Close()
		return NetworkErr{io.ErrShortWrite}
	}

	return nil
}

func releasePacketBatch(packets []packetBuffer) {
	for _, packet := range packets {
		packet.release()
	}
}

func (s *ServerClient) releaseQueuedPackets() {
	for {
		select {
		case packet := <-s.sendQueue:
			packet.release()
		default:
			return
		}
	}
}

func (s *ServerClient) Close() {
	if s.cancel != nil {
		s.cancel()
	}
	_ = s.conn.Close()
}

func (s *ServerClient) IP() string {
	return s.ip
}

func (s *ServerClient) Port() uint16 {
	return s.port
}

func (s *ServerClient) ServerKey() ed25519.PublicKey {
	return s.serverKey
}

// ClientID returns the short ID of the authenticated client key.
func (s *ServerClient) ClientID() ([32]byte, bool) {
	s.authMu.RLock()
	defer s.authMu.RUnlock()

	return s.clientID, s.authenticated
}
