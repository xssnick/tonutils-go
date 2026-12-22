package quic

import (
	"errors"
	"maps"
	"net"
	"syscall"

	"golang.org/x/net/ipv4"
)

var ErrIPNotAllowed = errors.New("quic: IP address not allowed")

type ipv4Allowlist map[[4]byte]struct{}

func (ips *ipv4Allowlist) permits(addr net.Addr) bool {
	if ips == nil {
		return true
	}
	udp, ok := addr.(*net.UDPAddr)
	if !ok {
		return false
	}
	ip := udp.IP.To4()
	if ip == nil {
		return false
	}
	_, ok = (*ips)[[4]byte(ip)]
	return ok
}

// SetIPv4Allowlist restricts both directions, including existing connections.
// A nil list restores public access. An empty non-nil list blocks all IPs.
func (g *Gateway) SetIPv4Allowlist(ips map[[4]byte]struct{}) {
	if ips == nil {
		g.allowedIPs.Store(nil)
		return
	}
	if current := g.allowedIPs.Load(); current != nil && maps.Equal(*current, ips) {
		return
	}

	next := ipv4Allowlist(maps.Clone(ips))
	g.allowedIPs.Store(&next)

	// Handshakes recheck the policy while attaching under peer.mu. Snapshot
	// the paths separately so we never close a connection under either lock.
	g.mu.RLock()
	peers := make([]*Peer, 0, len(g.peers))
	for _, peer := range g.peers {
		peers = append(peers, peer)
	}
	g.mu.RUnlock()
	for _, peer := range peers {
		peer.mu.RLock()
		clients := [2]*Client{peer.inbound, peer.outbound}
		peer.mu.RUnlock()
		for _, client := range clients {
			if client != nil && !next.permits(client.conn.RemoteAddr()) {
				_ = client.Close()
			}
		}
	}
}

// Apply the policy below the QUIC handshake. Keep native UDP batching, ECN
// and GSO: the QUIC transport otherwise reads batches directly from the fd.
func (g *Gateway) filterPacketConn(pc net.PacketConn) net.PacketConn {
	conn := &ipPacketConn{PacketConn: pc, gateway: g}
	if udp, ok := pc.(*net.UDPConn); ok {
		return &ipUDPConn{ipPacketConn: conn, udp: udp, batch: ipv4.NewPacketConn(udp)}
	}
	return conn
}

type ipPacketConn struct {
	net.PacketConn
	gateway *Gateway
}

func (c *ipPacketConn) ReadFrom(buf []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(buf)
		if err != nil || c.gateway.allowedIPs.Load().permits(addr) {
			return n, addr, err
		}
	}
}

func (c *ipPacketConn) WriteTo(buf []byte, addr net.Addr) (int, error) {
	if !c.gateway.allowedIPs.Load().permits(addr) {
		return 0, ErrIPNotAllowed
	}
	return c.PacketConn.WriteTo(buf, addr)
}

type ipUDPConn struct {
	*ipPacketConn
	udp   *net.UDPConn
	batch *ipv4.PacketConn
}

func (c *ipUDPConn) SyscallConn() (syscall.RawConn, error) { return c.udp.SyscallConn() }
func (c *ipUDPConn) SetReadBuffer(size int) error          { return c.udp.SetReadBuffer(size) }
func (c *ipUDPConn) SetWriteBuffer(size int) error         { return c.udp.SetWriteBuffer(size) }

func (c *ipUDPConn) ReadMsgUDP(buf, oob []byte) (int, int, int, *net.UDPAddr, error) {
	for {
		n, nn, flags, addr, err := c.udp.ReadMsgUDP(buf, oob)
		if err != nil || c.gateway.allowedIPs.Load().permits(addr) {
			return n, nn, flags, addr, err
		}
	}
}

func (c *ipUDPConn) WriteMsgUDP(buf, oob []byte, addr *net.UDPAddr) (int, int, error) {
	if !c.gateway.allowedIPs.Load().permits(addr) {
		return 0, 0, ErrIPNotAllowed
	}
	return c.udp.WriteMsgUDP(buf, oob, addr)
}

func (c *ipUDPConn) ReadBatch(ms []ipv4.Message, flags int) (int, error) {
	for {
		n, err := c.batch.ReadBatch(ms, flags)
		ips := c.gateway.allowedIPs.Load()
		if err != nil || ips == nil || n == 0 {
			return n, err
		}
		if kept := ips.filterBatch(ms[:n]); kept != 0 {
			return kept, nil
		}
	}
}

func (ips *ipv4Allowlist) filterBatch(ms []ipv4.Message) int {
	kept := 0
	for i := range ms {
		src := &ms[i]
		if !ips.permits(src.Addr) {
			continue
		}
		if kept != i {
			// quic-go owns one equal-sized packet buffer per slot. Moving
			// descriptors instead of their contents would break pool ownership.
			dst := &ms[kept]
			dst.N = copy(dst.Buffers[0], src.Buffers[0][:src.N])
			dst.NN = copy(dst.OOB, src.OOB[:src.NN])
			dst.Addr, dst.Flags = src.Addr, src.Flags
		}
		kept++
	}
	return kept
}
