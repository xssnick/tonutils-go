//go:build linux

package adnl

import (
	"encoding/binary"
	"errors"
	"net"
	"unsafe"

	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
)

// The kernel expects a native-endian uint16 for UDP_SEGMENT, aligned and
// padded as a cmsghdr. The writer owns a fixed array of these control blocks.
type udpSegment struct {
	header unix.Cmsghdr
	size   uint16
}

func (s *udpSegment) control(size int) []byte {
	s.header.Level = unix.IPPROTO_UDP
	s.header.Type = unix.UDP_SEGMENT
	s.header.SetLen(unix.CmsgLen(2))
	s.size = uint16(size)
	return unsafe.Slice((*byte)(unsafe.Pointer(s)), unix.CmsgSpace(2))
}

// udpSegmentRejected reports an error that ordinary datagrams may avoid.
func udpSegmentRejected(err error) bool {
	return errors.Is(err, unix.EIO) || errors.Is(err, unix.ENOPROTOOPT) ||
		errors.Is(err, unix.EOPNOTSUPP) || udpSegmentRouteError(err)
}

// The kernel returns these when a segment does not fit the MTU of the route.
func udpSegmentRouteError(err error) bool {
	return errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EMSGSIZE)
}

// Keep consecutive packets in wire order. Linux allows a short final
// segment, but any other change in payload length starts a new message.
func udpSegmentCount(packets []syncPacket) int {
	const maxPayload = 65535 - 20 - 8 // Also safe for IPv4-mapped destinations.
	addr, ok := packets[0].addr.(*net.UDPAddr)
	size := len(packets[0].buf)
	if !ok || size == 0 {
		return 1
	}

	n := 1
	for n < len(packets) {
		p := packets[n]
		if len(p.buf) == 0 || len(p.buf) > size || n*size+len(p.buf) > maxPayload {
			break
		}
		dst, ok := p.addr.(*net.UDPAddr)
		if !ok || dst != addr && (dst.Port != addr.Port || dst.Zone != addr.Zone || !dst.IP.Equal(addr.IP)) {
			break
		}
		n++
		if len(p.buf) < size {
			break
		}
	}
	return n
}

// One recvmmsg may contain more than udpBatchSize datagrams. Keep its
// remaining data here until the next read, never in a published UDPPacket.
// Eight 64 KiB slots bound scratch memory per receiving socket.
type udpGROBatch struct {
	msgs  [8]ipv4.Message
	bufs  [8][1][]byte
	oob   [8][128]byte
	next  int
	count int
	pos   int
	size  int
	err   error
}

func enableUDPGRO(conn *net.UDPConn) *udpGROBatch {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil
	}
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_UDP, unix.UDP_GRO, 1)
	}); err != nil || sockErr != nil {
		// Older kernels use the direct recvmmsg path.
		return nil
	}

	b := &udpGROBatch{}
	for i := range b.msgs {
		b.bufs[i][0] = make([]byte, 1<<16)
		b.msgs[i].Buffers = b.bufs[i][:]
		b.msgs[i].OOB = b.oob[i][:]
	}
	return b
}

func (b *udpGROBatch) read(conn udpBatchSocket, packets []*UDPPacket) (int, error) {
	if b.next == b.count {
		b.next = 0
		b.count, b.err = conn.ReadBatch(b.msgs[:], unix.MSG_WAITFORONE)
		if b.count <= 0 {
			b.count = 0
			return 0, b.err
		}
	}

	for i, p := range packets {
		m := &b.msgs[b.next]
		if b.pos == 0 {
			b.size = udpGROSize(m)
		}

		p.from, p.n, p.groMore = m.Addr, 0, false
		if b.size > 0 {
			end := min(b.pos+b.size, m.N)
			if end-b.pos <= len(p.data) {
				p.n = copy(p.data, b.bufs[b.next][0][b.pos:end])
			}
			b.pos = end
			if b.pos < m.N {
				p.groMore = true
				continue
			}
		}

		m.Addr = nil
		b.pos = 0
		b.next++
		if b.next == b.count {
			return i + 1, b.err
		}
	}
	return len(packets), nil
}

// A missing UDP_GRO cmsg means one ordinary datagram. When payload or
// ancillary data was truncated we cannot safely infer packet boundaries.
func udpGROSize(m *ipv4.Message) int {
	if m.Flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0 {
		return 0
	}

	for c := m.OOB[:m.NN]; len(c) > 0; {
		h, data, rest, err := unix.ParseOneSocketControlMessage(c)
		if err != nil {
			return 0
		}
		if h.Level == unix.IPPROTO_UDP && h.Type == unix.UDP_GRO {
			// The receive cmsg carries a native int, unlike UDP_SEGMENT.
			if len(data) != 4 {
				return 0
			}
			size := int(binary.NativeEndian.Uint32(data))
			if size <= 0 || size > m.N {
				return 0
			}
			return size
		}
		c = rest
	}
	return m.N
}
