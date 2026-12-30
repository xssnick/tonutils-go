package quic

import (
	"slices"
	"time"

	quicgo "github.com/xssnick/quic-go-ton"
)

const (
	closeOverloaded quicgo.ApplicationErrorCode = 503
	// Short, only to keep the freed place from being retaken at once.
	evictionCooldown = 3 * time.Second
)

type evictionCandidate struct {
	conn    *quicgo.Conn
	receive *receiveConnection
	last    time.Time
}

// evictOrdinaryOver closes ordinary inbound connections above the limit. A new
// connection is counted only after authentication, so a full table never refuses
// a reserved peer, and reserved peers are neither counted nor closed.
func (r *receiveAdmission) evictOrdinaryOver(limit int) {
	for _, victim := range r.claimEvictions(limit) {
		r.discourageInbound(victim.conn, evictionCooldown)
		_ = victim.conn.CloseWithError(closeOverloaded, "too many connections")
	}
}

// claimEvictions marks its victims as closing. evictMu makes simultaneous
// newcomers see each other's victims, so they do not close more than needed.
func (r *receiveAdmission) claimEvictions(limit int) []evictionCandidate {
	r.inbound.evictMu.Lock()
	defer r.inbound.evictMu.Unlock()

	for {
		r.inbound.mu.Lock()
		if len(r.inbound.peers) <= limit {
			r.inbound.mu.Unlock()
			return nil
		}
		generation := r.inbound.generation
		classify := r.classifier.Load()
		candidates := make([]evictionCandidate, 0, len(r.inbound.peers))
		for conn, peer := range r.inbound.peers {
			if !peer.closing && conn.Context().Err() == nil {
				candidates = append(candidates, evictionCandidate{conn: conn, receive: peer.receive})
			}
		}
		r.inbound.mu.Unlock()

		// Classifiers are application callbacks and run outside inbound.mu.
		ordinary := 0
		byIP := make(map[remoteAddressKey][]evictionCandidate)
		for _, c := range candidates {
			if classify != nil && (*classify)(c.receive.peer) == ReceiveReserved {
				continue
			}
			c.last = c.receive.idle.lastActivity()
			ip := remoteIPKey(c.conn.RemoteAddr())
			byIP[ip] = append(byIP[ip], c)
			ordinary++
		}
		victims := selectEvictions(byIP, ordinary-limit)

		r.inbound.mu.Lock()
		if r.inbound.generation != generation {
			r.inbound.mu.Unlock()
			continue
		}
		for _, victim := range victims {
			if peer, live := r.inbound.peers[victim.conn]; live {
				peer.closing = true
				r.inbound.peers[victim.conn] = peer
			}
		}
		r.inbound.mu.Unlock()
		return victims
	}
}

// selectEvictions takes the least recently active connection of the address that
// holds the most, so a few busy addresses cannot push out idle honest peers. Of
// equally loaded addresses it takes the one with the oldest activity.
func selectEvictions(byIP map[remoteAddressKey][]evictionCandidate, excess int) []evictionCandidate {
	if excess <= 0 {
		return nil
	}
	for _, held := range byIP {
		slices.SortFunc(held, func(a, b evictionCandidate) int { return a.last.Compare(b.last) })
	}

	victims := make([]evictionCandidate, 0, excess)
	for range excess {
		var heaviest remoteAddressKey
		var most []evictionCandidate
		for ip, held := range byIP {
			if len(held) > len(most) || len(held) > 0 && len(held) == len(most) && held[0].last.Before(most[0].last) {
				heaviest, most = ip, held
			}
		}
		victims = append(victims, most[0])
		byIP[heaviest] = most[1:]
	}
	return victims
}
