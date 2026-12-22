package adnl

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type clientConn struct {
	closed  bool
	closer  chan bool
	onClose func()
	peer    *peerConn
	queue   *SyncConn
	mx      sync.Mutex
}

func newWriter(peer *peerConn, close func()) *clientConn {
	// Only native UDP completes a write before it returns. Wrappers (even
	// nested SyncConns) can retain the bytes and need a private copy.
	var conn net.PacketConn
	switch m := peer.server.reader.(type) {
	case *SingleNetManager:
		conn = m.conn
	case *MultiNetManager:
		conn = m.conn
	}

	c := &clientConn{onClose: close, closer: make(chan bool, 1), peer: peer}
	if queue, ok := conn.(*SyncConn); ok {
		if _, native := queue.conn.(*net.UDPConn); native {
			c.queue = queue
		}
	}
	return c
}

var ErrPeerConnClosed = errors.New("peer connection was closed")
var ErrNetworkDisabled = errors.New("adnl: network disabled")

func (c *clientConn) Write(b []byte, _ time.Time) (int, error) {
	return c.writePacket(syncPacket{buf: b})
}

func (c *clientConn) writePacket(p syncPacket) (int, error) {
	if !c.peer.server.NetworkEnabled() {
		return 0, ErrNetworkDisabled
	}
	select {
	case <-c.closer:
		return 0, ErrPeerConnClosed
	default:
	}

	p.addr = *(*net.Addr)(atomic.LoadPointer(&c.peer.addr))
	if p.addr == nil {
		return 0, ErrNoUDPAddress
	}
	if p.owner != nil {
		return c.queue.enqueue(p)
	}
	if err := c.peer.server.write(p.addr, p.buf); err != nil {
		return 0, err
	}
	return len(p.buf), nil
}

// writePackets transfers one native UDP batch to the writer in FIFO order.
// Only the descriptors are copied. The caller keeps all buffers on error.
func (c *clientConn) writePackets(ctx context.Context, packets []syncPacket) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.peer.server.NetworkEnabled() {
		return ErrNetworkDisabled
	}
	select {
	case <-c.closer:
		return ErrPeerConnClosed
	default:
	}
	addr := *(*net.Addr)(atomic.LoadPointer(&c.peer.addr))
	if addr == nil {
		return ErrNoUDPAddress
	}

	s := c.queue
	s.writeMx.RLock()
	defer s.writeMx.RUnlock()
	if s.closerCtx.Err() != nil {
		return net.ErrClosed
	}

	// A queue slot can now represent up to udpBatchSize packets. Bound
	// the extra packets by the original queue capacity, rounded up to at
	// least one batch for small and unbuffered queues.
	s.batchOnce.Do(func() {
		s.batchSlots = make(chan struct{}, max(1, cap(s.chWrite)/udpBatchSize))
	})
	select {
	case s.batchSlots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.closerCtx.Done():
		return net.ErrClosed
	case <-c.closer:
		return ErrPeerConnClosed
	}

	batch := queuedBatchPool.Get().(*queuedBatch)
	batch.n = len(packets)
	for i, p := range packets {
		p.addr = addr
		batch.packets[i] = p
	}

	// The shared UDP writer can outlive this peer. Cancel both waits
	// on peer close, including when the queue is full of single packets.
	var err error
	select {
	case s.chWrite <- syncPacket{batch: batch}:
		return nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-s.closerCtx.Done():
		err = net.ErrClosed
	case <-c.closer:
		err = ErrPeerConnClosed
	}
	clear(batch.packets[:batch.n])
	s.putBatch(batch)
	return err
}

func (c *clientConn) Close() error {
	c.mx.Lock()
	defer c.mx.Unlock()

	if !c.closed {
		c.closed = true
		close(c.closer)
		if h := c.onClose; h != nil {
			go h() // to not lock
		}
	}

	return nil
}

type queuedBatch struct {
	packets [udpBatchSize]syncPacket
	n       int
}

var queuedBatchPool = sync.Pool{New: func() any { return new(queuedBatch) }}

type syncPacket struct {
	addr  net.Addr
	buf   []byte
	owner *bytes.Buffer // if set, the writer returns it to packetBuildPool after use
	batch *queuedBatch  // queue entry for a preassembled batch, never nested
	more  bool          // another packet is being prepared in this burst
}

func (p *syncPacket) release() {
	if p.owner != nil {
		putPacketBuild(p.owner)
	}
	*p = syncPacket{}
}

type SyncConn struct {
	disabled   atomic.Bool
	conn       net.PacketConn
	batch      packetBatchConn
	chWrite    chan syncPacket
	batchOnce  sync.Once
	batchSlots chan struct{}
	closerCtx  context.Context
	closer     context.CancelFunc
	writeMx    sync.RWMutex
	closeOnce  sync.Once
	closeErr   error
	writeDone  chan struct{}
}

func NewSyncConn(conn net.PacketConn, packetsBufSz int) *SyncConn {
	ctx, cancel := context.WithCancel(context.Background())
	sc := &SyncConn{
		conn:      conn,
		chWrite:   make(chan syncPacket, packetsBufSz),
		closer:    cancel,
		closerCtx: ctx,
		writeDone: make(chan struct{}),
	}
	if _, ok := conn.(*net.UDPConn); ok {
		// Each writer owns its descriptors. In particular, wrapping another
		// SyncConn must preserve its queue instead of sharing its TX batch.
		sc.batch = newPacketBatchConn(conn)
	}
	go sc.writer()
	return sc
}

func (s *SyncConn) putBatch(batch *queuedBatch) {
	queuedBatchPool.Put(batch)
	<-s.batchSlots
}

func (s *SyncConn) discard(p syncPacket) {
	if p.batch == nil {
		p.release()
		return
	}
	for i := range p.batch.n {
		p.batch.packets[i].release()
	}
	s.putBatch(p.batch)
}

func (s *SyncConn) writer() {
	var next *queuedBatch
	var slots [udpBatchSize]syncPacket
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		_ = s.closeConn()
		if next != nil {
			s.discard(syncPacket{batch: next})
		}
		for i := range slots {
			slots[i].release()
		}

		// Cancelled enqueues leave before taking the exclusive lock. This
		// makes draining final: no sender can retain a new buffer after exit.
		s.writeMx.Lock()
		defer s.writeMx.Unlock()
		defer close(s.writeDone)
		for {
			select {
			case p := <-s.chWrite:
				s.discard(p)
			default:
				return
			}
		}
	}()

	for {
		if s.closerCtx.Err() != nil {
			return
		}

		if next == nil {
			select {
			case p := <-s.chWrite:
				if p.batch != nil {
					next = p.batch
				} else {
					slots[0] = p
				}
			case <-s.closerCtx.Done():
				return
			}
		}

		if next != nil {
			if !s.writeQueued(next.packets[:next.n]) {
				return
			}
			s.putBatch(next)
			next = nil
			continue
		}

		n := 1
		if s.batch != nil {
			more := slots[0].more
			var timeout <-chan time.Time
		drain:
			for n < len(slots) {
				var p syncPacket
				select {
				case p = <-s.chWrite:
				default:
					if !more || n >= udpBatchTarget {
						break drain
					}

					// An explicit burst can outrun its producer. Use one
					// deadline for the whole batch in case it was interrupted.
					if timeout == nil {
						if timer == nil {
							timer = time.NewTimer(udpBatchWait)
						} else {
							timer.Reset(udpBatchWait)
						}
						timeout = timer.C
					}
					select {
					case p = <-s.chWrite:
					case <-s.closerCtx.Done():
						return
					case <-timeout:
						break drain
					}
				}

				// Flush earlier singles first. Keep this batch intact so
				// the UDP writer can group all of its segments at once.
				if p.batch != nil {
					next = p.batch
					break
				}

				// Never hold a control packet behind another sender's burst.
				more = more && p.more
				slots[n] = p
				n++
			}
		}

		if !s.writeQueued(slots[:n]) {
			return
		}
	}
}

// writeQueued releases sent and failed packets. On shutdown the caller
// releases the unconsumed tail with the rest of the queue.
func (s *SyncConn) writeQueued(slots []syncPacket) bool {
	for written := 0; written < len(slots); {
		if s.disabled.Load() {
			for i := written; i < len(slots); i++ {
				slots[i].release()
			}
			return true
		}
		var sent int
		var err error
		if s.batch != nil {
			sent, err = s.batch.writeBatch(slots[written:])
		} else {
			p := slots[written]
			_, err = s.conn.WriteTo(p.buf, p.addr)
			if err == nil {
				sent = 1
			}
		}

		for i := written; i < written+sent; i++ {
			slots[i].release()
		}
		written += sent
		if err == nil && sent == 0 {
			err = io.ErrNoProgress
		}
		if err != nil {
			if errors.Is(err, net.ErrClosed) || s.closerCtx.Err() != nil {
				return false
			}
			if Logger != nil {
				Logger("[CONN] Write error:", err.Error())
			}
			if written < len(slots) {
				// As with a single WriteTo error, discard the failing
				// datagram and keep later queued packets deliverable.
				slots[written].release()
				written++
			}
		}
	}
	return true
}

func (s *SyncConn) ReadFrom(p []byte) (n int, addr net.Addr, err error) {
	return s.conn.ReadFrom(p)
}

// WriteTo queues p for asynchronous transmission. Its contents must remain
// immutable after return; ADNL sends independent packet buffers for this reason.
func (s *SyncConn) WriteTo(p []byte, addr net.Addr) (n int, err error) {
	return s.enqueue(syncPacket{addr: addr, buf: p})
}

func (s *SyncConn) enqueue(p syncPacket) (int, error) {
	s.writeMx.RLock()
	defer s.writeMx.RUnlock()

	if s.closerCtx.Err() != nil {
		return 0, net.ErrClosed
	}
	select {
	case <-s.closerCtx.Done():
		return 0, net.ErrClosed
	case s.chWrite <- p:
		return len(p.buf), nil
	}
}

func (s *SyncConn) Close() error {
	err := s.closeConn()
	<-s.writeDone
	return err
}

func (s *SyncConn) closeConn() error {
	s.closeOnce.Do(func() {
		s.closer()
		s.closeErr = s.conn.Close()
	})
	return s.closeErr
}

func (s *SyncConn) LocalAddr() net.Addr {
	return s.conn.LocalAddr()
}

func (s *SyncConn) SetDeadline(t time.Time) error {
	return s.conn.SetDeadline(t)
}

func (s *SyncConn) SetReadDeadline(t time.Time) error {
	return s.conn.SetReadDeadline(t)
}

func (s *SyncConn) SetWriteDeadline(t time.Time) error {
	return s.conn.SetWriteDeadline(t)
}
