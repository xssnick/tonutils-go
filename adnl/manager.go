package adnl

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"unsafe"
)

type NetManager interface {
	Free(p *UDPPacket)
	GetReaderChan(gate *Gateway) <-chan *UDPPacket
	InitConnection(gate *Gateway, addr string) error
	CloseConnection(gate *Gateway)
	WritePacket(gate *Gateway, p []byte, addr net.Addr) (n int, err error)
	Close()
}

// Native readers can classify root datagrams while their UDP receive order
// is still known. Established channels can then share the original worker
// intake. GetReaderChan retains its single-queue contract for readers
// initialized with InitConnection.
type rootPacketManager interface {
	initWithRootPackets(gate *Gateway, addr string, roots chan *UDPPacket) error
}

type gatewayPacketQueues struct {
	identity []byte
	packets  chan *UDPPacket
	roots    chan *UDPPacket
}

func (q gatewayPacketQueues) destination(p *UDPPacket) chan *UDPPacket {
	if q.roots != nil && p.n >= 32 && bytes.Equal(p.data[:32], q.identity) {
		return q.roots
	}
	return q.packets
}

type SingleNetManager struct {
	connector func(addr string) (net.PacketConn, error)
	conn      net.PacketConn
	bufPool   sync.Pool
	udpBuf    chan *UDPPacket

	globalCtx       context.Context
	globalCtxCancel context.CancelFunc
}

func NewSingleNetReader(connector func(addr string) (net.PacketConn, error)) *SingleNetManager {
	globalCtx, globalCtxCancel := context.WithCancel(context.Background())
	return &SingleNetManager{
		connector: connector,
		bufPool: sync.Pool{
			New: func() interface{} {
				return &UDPPacket{
					from: nil,
					data: make([]byte, 2048),
					n:    0,
				}
			},
		},
		udpBuf:          make(chan *UDPPacket, PacketsBufferSize),
		globalCtx:       globalCtx,
		globalCtxCancel: globalCtxCancel,
	}
}

func (s *SingleNetManager) WritePacket(gate *Gateway, p []byte, addr net.Addr) (n int, err error) {
	if s.conn == nil {
		return 0, io.ErrClosedPipe
	}
	return s.conn.WriteTo(p, addr)
}

func (s *SingleNetManager) InitConnection(gate *Gateway, addr string) error {
	return s.initWithRootPackets(gate, addr, nil)
}

func (s *SingleNetManager) initWithRootPackets(gate *Gateway, addr string, roots chan *UDPPacket) error {
	conn, err := s.connector(addr)
	if err != nil {
		return err
	}
	s.conn = conn
	if queue, ok := conn.(*SyncConn); ok && gate != nil {
		queue.disabled.Store(!gate.NetworkEnabled())
	}
	queues := gatewayPacketQueues{packets: s.udpBuf, roots: roots}
	if roots != nil {
		queues.identity = gate.id
	}

	go readUDPPackets(s.globalCtx, conn, newPacketBatchConn(conn), &s.bufPool, func(packets []*UDPPacket) int {
		if gate != nil && !gate.NetworkEnabled() {
			return 0
		}
		dest := queues.destination(packets[0])
		return (udpRoute{queue: dest, group: roots != nil && dest != roots}).publish(packets)
	})

	return nil
}

func (s *SingleNetManager) Close() {
	s.globalCtxCancel()
	if s.conn != nil {
		_ = s.conn.Close()
	}
}

func (s *SingleNetManager) Free(p *UDPPacket) {
	p.from = nil
	p.n = 0
	s.bufPool.Put(p)
}

func (s *SingleNetManager) CloseConnection(gate *Gateway) {
	s.globalCtxCancel()
	if s.conn != nil {
		_ = s.conn.Close()
	}
}

func (s *SingleNetManager) GetReaderChan(gate *Gateway) <-chan *UDPPacket {
	return s.udpBuf
}

type MultiNetManager struct {
	conn    net.PacketConn
	bufPool sync.Pool

	processors map[string]udpRoute
	src        map[*Gateway]chan *UDPPacket

	globalCtx       context.Context
	globalCtxCancel context.CancelFunc

	mx sync.RWMutex
}

func NewMultiNetReader(conn net.PacketConn) *MultiNetManager {
	globalCtx, globalCtxCancel := context.WithCancel(context.Background())

	m := &MultiNetManager{
		conn: conn,
		bufPool: sync.Pool{
			New: func() interface{} {
				return &UDPPacket{
					from: nil,
					data: make([]byte, 2048),
					n:    0,
				}
			},
		},
		processors:      map[string]udpRoute{},
		src:             make(map[*Gateway]chan *UDPPacket),
		globalCtx:       globalCtx,
		globalCtxCancel: globalCtxCancel,
	}

	go readUDPPackets(m.globalCtx, conn, newPacketBatchConn(conn), &m.bufPool, func(packets []*UDPPacket) int {
		h := packets[0].data[:32]
		m.mx.RLock()
		t := m.processors[*(*string)(unsafe.Pointer(&h))]
		m.mx.RUnlock()
		return t.publish(packets)
	})

	return m
}

func (m *MultiNetManager) Free(p *UDPPacket) {
	p.from = nil
	p.n = 0
	m.bufPool.Put(p)
}

func (m *MultiNetManager) Close() {
	m.globalCtxCancel()
	_ = m.conn.Close()
}

func (m *MultiNetManager) GetReaderChan(gate *Gateway) <-chan *UDPPacket {
	m.mx.Lock()
	defer m.mx.Unlock()

	return m.src[gate]
}

func (m *MultiNetManager) InitConnection(gate *Gateway, addr string) error {
	return m.initWithRootPackets(gate, addr, nil)
}

func (m *MultiNetManager) initWithRootPackets(gate *Gateway, addr string, roots chan *UDPPacket) error {
	m.mx.Lock()
	defer m.mx.Unlock()

	chPackets := make(chan *UDPPacket, PacketsBufferSize)
	m.src[gate] = chPackets
	if roots == nil {
		roots = chPackets
	}
	m.processors[string(gate.id)] = udpRoute{queue: roots}

	gate.setupChannelCallbacks(func(ch *Channel) {
		m.mx.Lock()
		m.processors[string(ch.id)] = udpRoute{queue: chPackets, group: roots != chPackets}
		m.mx.Unlock()
	}, func(id string) {
		m.mx.Lock()
		delete(m.processors, id)
		m.mx.Unlock()
	})

	return nil
}

func (m *MultiNetManager) CloseConnection(gate *Gateway) {
	m.mx.Lock()
	defer m.mx.Unlock()

	delete(m.src, gate)
	delete(m.processors, string(gate.GetID()))
	if len(m.src) == 0 {
		m.globalCtxCancel()
		_ = m.conn.Close()
	}
}

func (m *MultiNetManager) WritePacket(gate *Gateway, p []byte, addr net.Addr) (n int, err error) {
	return m.conn.WriteTo(p, addr)
}
