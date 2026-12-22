//go:build linux

package adnl

import (
	"net"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/unix"
)

type udpBatchSocket interface {
	ReadBatch([]ipv4.Message, int) (int, error)
	WriteBatch([]ipv4.Message, int) (int, error)
}

type udpPacketBatchConn struct {
	conn udpBatchSocket

	writer    *net.UDPConn
	reader    *net.UDPConn
	gro       *udpGROBatch
	rx        [udpBatchSize]ipv4.Message
	rxBuffers [udpBatchSize][1][]byte

	gso       bool
	segments  [udpBatchSize]udpSegment
	tx        [udpBatchSize]ipv4.Message
	txBuffers [udpBatchSize][]byte
}

func newPacketBatchConn(conn net.PacketConn) packetBatchConn {
	if conn, ok := conn.(*SyncConn); ok {
		return conn.batch
	}

	udp, ok := conn.(*net.UDPConn)
	if !ok {
		// Custom PacketConns may wrap or transform datagrams, so their ReadFrom
		// and WriteTo methods must stay on the ordinary PacketConn path.
		return nil
	}

	b := &udpPacketBatchConn{reader: udp}
	if udp.RemoteAddr() == nil {
		// Only unconnected sockets support WriteTo with a destination.
		b.writer = udp
	}
	// Old kernels can ignore an unknown ancillary message. Probe before
	// sending multiple datagrams in one message, even when using sendmmsg.
	if raw, err := udp.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) {
			_, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_UDP, unix.UDP_SEGMENT)
			b.gso = err == nil
		})
	}

	if udp.LocalAddr().(*net.UDPAddr).IP.To4() != nil {
		b.conn = ipv4.NewPacketConn(udp)
	} else {
		b.conn = ipv6.NewPacketConn(udp)
	}
	for i := range b.rx {
		b.rx[i].Buffers = b.rxBuffers[i][:]
	}
	return b
}

func (b *udpPacketBatchConn) readBatch(packets []*UDPPacket) (int, error) {
	// A standalone SyncConn exposes plain ReadFrom. Only enable receive
	// coalescing once an ADNL batch reader is actually consuming the socket.
	if b.reader != nil {
		b.gro = enableUDPGRO(b.reader)
		b.reader = nil
	}
	if b.gro != nil {
		return b.gro.read(b.conn, packets)
	}

	for i, p := range packets {
		b.rxBuffers[i][0] = p.data
		b.rx[i].N = 0
		b.rx[i].Flags = 0
	}

	// Wait for the first datagram only, then receive the packets already in
	// the socket queue. A sparse flow never waits for a full batch.
	n, err := b.conn.ReadBatch(b.rx[:len(packets)], unix.MSG_WAITFORONE)
	// x/net may return the Linux syscall's -1 count on an error.
	if n < 0 {
		n = 0
	}
	for i := range n {
		p := packets[i]
		p.from = b.rx[i].Addr
		p.n = b.rx[i].N
		if b.rx[i].Flags&unix.MSG_TRUNC != 0 {
			p.n = 0
		}
	}
	for i := range packets {
		b.rxBuffers[i][0] = nil
		b.rx[i].Addr = nil
	}
	return n, err
}

func (b *udpPacketBatchConn) writeBatch(packets []syncPacket) (int, error) {
	// Sparse control traffic needs no mmsghdr vector or ancillary data.
	if len(packets) == 1 && b.writer != nil {
		if _, err := b.writer.WriteTo(packets[0].buf, packets[0].addr); err != nil {
			return 0, err
		}
		return 1, nil
	}

	for i, p := range packets {
		b.txBuffers[i] = p.buf
	}

	// Keep each packet as a separate iovec. A sendmmsg completion counts
	// whole messages, whereas the writer retires individual datagrams.
	count := 0
	for i := 0; i < len(packets); {
		end := i + 1
		if b.gso && end < len(packets) {
			end = i + udpSegmentCount(packets[i:])
		}
		m := &b.tx[count]
		m.Addr = packets[i].addr
		m.Buffers = b.txBuffers[i:end]
		if end > i+1 {
			m.OOB = b.segments[count].control(len(packets[i].buf))
		}
		count++
		i = end
	}

	n, err := b.conn.WriteBatch(b.tx[:count], 0)
	if n < 0 {
		n = 0
	}
	sent := 0
	for i := range n {
		sent += len(b.tx[i].Buffers)
	}
	retry := err != nil && n < count && len(b.tx[n].Buffers) > 1 && udpSegmentRejected(err)
	clear(b.txBuffers[:len(packets)])
	clear(b.tx[:count])

	if retry {
		// Support also depends on the route and NIC. Retry only unsent
		// datagrams, using ordinary sendmmsg. A failure that can come from one
		// destination, such as a small route MTU, must not take segmentation
		// away from the other peers of this socket.
		perRoute := udpSegmentRouteError(err)
		b.gso = false
		k, err := b.writeBatch(packets[sent:])
		b.gso = perRoute
		return sent + k, err
	}
	return sent, err
}
