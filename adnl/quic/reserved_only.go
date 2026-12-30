package quic

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	quicgo "github.com/xssnick/quic-go-ton"
)

// SetReservedOnly restricts authenticated inbound connections to ReceiveReserved
// peers. Enabling it checks current inbound connections, including idle ones.
// Call it again after changing data used by a classifier to recheck idle peers.
// Locally initiated connections remain available in either mode.
func (g *Gateway) SetReservedOnly(enabled bool) {
	g.receive.setReservedOnly(enabled)
}

// SetReservedOnly applies the same authenticated inbound policy to a standalone
// server. Without a ReceiveClassifier, all inbound peers are ordinary.
func (s *Server) SetReservedOnly(enabled bool) {
	s.receive.setReservedOnly(enabled)
}

type inboundAccess struct {
	only       atomic.Bool
	evictMu    sync.Mutex
	mu         sync.Mutex
	generation uint64
	peers      map[*quicgo.Conn]authenticatedInbound
}

type authenticatedInbound struct {
	receive *receiveConnection
	rates   *newConnectionRateLimiter
	churn   rateLimitState
	closing bool
}

const (
	closeReservedOnly   quicgo.ApplicationErrorCode = 403
	closeStreamChurn    quicgo.ApplicationErrorCode = 429
	streamChurnBurst                                = 64
	streamChurnPeriod                               = time.Second / 64
	streamChurnCooldown                             = 30 * time.Second
)

// Discouragement applies only to source addresses of inbound connections.
func (r *receiveAdmission) discourageInbound(conn *quicgo.Conn, duration time.Duration) {
	r.inbound.mu.Lock()
	peer, found := r.inbound.peers[conn]
	r.inbound.mu.Unlock()
	if found {
		peer.rates.discourageKeyAt(remoteIPKey(conn.RemoteAddr()), time.Now(), duration)
	}
}

func (r *receiveAdmission) setReservedOnly(enabled bool) {
	r.inbound.mu.Lock()
	r.inbound.only.Store(enabled)
	r.inbound.generation++
	r.inbound.mu.Unlock()
	r.recheckInbound()
}

func (r *receiveAdmission) setClassifier(classifier ReceiveClassifier) {
	r.inbound.mu.Lock()
	if classifier == nil {
		r.classifier.Store(nil)
	} else {
		r.classifier.Store(&classifier)
	}
	r.inbound.generation++
	r.inbound.mu.Unlock()
	r.recheckInbound()
}

func (r *receiveAdmission) addInbound(conn *quicgo.Conn, receive *receiveConnection, rates *newConnectionRateLimiter) {
	r.inbound.mu.Lock()
	if r.inbound.peers == nil {
		r.inbound.peers = make(map[*quicgo.Conn]authenticatedInbound)
	}
	r.inbound.peers[conn] = authenticatedInbound{receive: receive, rates: rates}
	r.inbound.mu.Unlock()
}

func (r *receiveAdmission) removeInbound(conn *quicgo.Conn) {
	r.inbound.mu.Lock()
	delete(r.inbound.peers, conn)
	r.inbound.mu.Unlock()
}

func (r *receiveAdmission) recheckInbound() {
	if !r.inbound.only.Load() {
		return
	}
	r.inbound.mu.Lock()
	conns := make([]*quicgo.Conn, 0, len(r.inbound.peers))
	for conn := range r.inbound.peers {
		conns = append(conns, conn)
	}
	r.inbound.mu.Unlock()

	for _, conn := range conns {
		r.rejectOrdinaryInbound(conn)
	}
}

// Classifiers are supplied by applications and run outside transport locks. A
// change of policy during classification invalidates the decision. Only the
// inbound connection is closed, even if the gateway holds a reverse path to
// the same identity.
func (r *receiveAdmission) rejectOrdinaryInbound(conn *quicgo.Conn) bool {
	return r.guardInbound(conn, closeReservedOnly)
}

// Only a remote RESET_STREAM observed while reading a peer-initiated request
// consumes churn credit. FIN, read deadlines, local refusals and errors after
// application dispatch never reach the bucket.
func (r *receiveAdmission) observeStreamReadError(conn *quicgo.Conn, err error) {
	var reset *quicgo.StreamError
	if errors.As(err, &reset) && reset.Remote {
		r.guardInbound(conn, closeStreamChurn)
	}
}

func (r *receiveAdmission) guardInbound(conn *quicgo.Conn, reason quicgo.ApplicationErrorCode) bool {
	for reason == closeStreamChurn || r.inbound.only.Load() {
		r.inbound.mu.Lock()
		peer, inbound := r.inbound.peers[conn]
		enabled := reason == closeStreamChurn || r.inbound.only.Load()
		generation := r.inbound.generation
		classify := r.classifier.Load()
		r.inbound.mu.Unlock()
		if !enabled || !inbound || peer.closing || conn.Context().Err() != nil {
			return peer.closing
		}
		reserved := classify != nil && (*classify)(peer.receive.peer) == ReceiveReserved
		r.inbound.mu.Lock()
		if r.inbound.generation != generation {
			r.inbound.mu.Unlock()
			continue
		}
		current, live := r.inbound.peers[conn]
		shed := live && !current.closing && !reserved
		if shed {
			if reason == closeStreamChurn {
				shed = !current.churn.take(time.Now(), streamChurnBurst, streamChurnPeriod)
			}
			current.closing = shed
			r.inbound.peers[conn] = current
		}
		r.inbound.mu.Unlock()
		if shed {
			duration, description := peer.rates.forbiddenDuration, "reserved-only mode"
			if reason == closeStreamChurn {
				duration, description = streamChurnCooldown, "stream churn"
			}
			peer.rates.discourageKeyAt(remoteIPKey(conn.RemoteAddr()), time.Now(), duration)
			_ = conn.CloseWithError(reason, description)
		}
		return current.closing
	}
	return false
}
