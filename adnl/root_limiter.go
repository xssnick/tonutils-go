package adnl

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"
)

// Root packets need no prior contact, yet each one costs public key operations
// and may register a new peer. The limits match the C++ node, so a sender that
// is accepted there is accepted here too.
const (
	rootPacketBurst  = 75
	rootPacketPeriod = 330 * time.Millisecond
	// rootPacketWindow is the time in which an empty budget refills.
	rootPacketWindow = (rootPacketBurst - 1) * rootPacketPeriod

	maxRootPeersPerSource = 60
	rootPeersWindow       = time.Minute

	maxRootSources = 65536
)

var errTooManyRootPeers = errors.New("too many peer ids from a single ip")

type rootSource struct {
	readyAt      time.Time
	peers        map[[32]byte]struct{}
	peersResetAt time.Time
}

// rootLimiter accounts root packets of one gateway by source IP without port.
type rootLimiter struct {
	mu      sync.Mutex
	sources map[netip.Addr]*rootSource
}

// takePacket spends one packet of the source budget and must precede decryption.
func (l *rootLimiter) takePacket(from net.Addr, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	source := l.sourceLocked(from)
	if full := now.Add(-rootPacketWindow); source.readyAt.Before(full) {
		source.readyAt = full
	}
	if source.readyAt.After(now) {
		return false
	}

	source.readyAt = source.readyAt.Add(rootPacketPeriod)
	return true
}

// admitPeer reports whether the source may still speak for this peer id.
func (l *rootLimiter) admitPeer(from net.Addr, id [32]byte, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	source := l.sourceLocked(from)
	if source.peers == nil || !now.Before(source.peersResetAt) {
		source.peers = make(map[[32]byte]struct{})
		source.peersResetAt = now.Add(rootPeersWindow)
	}
	if _, known := source.peers[id]; known {
		return true
	}
	if len(source.peers) >= maxRootPeersPerSource {
		return false
	}

	source.peers[id] = struct{}{}
	return true
}

func (l *rootLimiter) sourceLocked(from net.Addr) *rootSource {
	// A custom connection may report addresses without an IP. They share the
	// zero key, because nothing else tells such senders apart.
	var ip netip.Addr
	if udp, ok := from.(*net.UDPAddr); ok {
		ip = udp.AddrPort().Addr().Unmap()
	}
	if source := l.sources[ip]; source != nil {
		return source
	}

	if len(l.sources) >= maxRootSources {
		// Refusing new sources would let spoofed addresses lock everyone out.
		// Forgetting an arbitrary one only gives that source a fresh budget.
		for victim := range l.sources {
			delete(l.sources, victim)
			break
		}
	}
	if l.sources == nil {
		l.sources = make(map[netip.Addr]*rootSource)
	}

	source := &rootSource{}
	l.sources[ip] = source
	return source
}

// expire forgets sources whose budget has refilled and whose peer window ended.
func (l *rootLimiter) expire(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for ip, source := range l.sources {
		if !now.Before(source.peersResetAt) && source.readyAt.Before(now.Add(-rootPacketWindow)) {
			delete(l.sources, ip)
		}
	}
}
