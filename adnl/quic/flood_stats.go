package quic

import (
	"errors"

	quicgo "github.com/xssnick/quic-go-ton"
)

// FloodStats reports application resource usage and completed local guard closes.
// Egress counts boxed data and locally opened stream reservations.
type FloodStats struct {
	OrdinaryEgressBytes     int64
	OrdinaryIncomingBytes   int64
	ReservedIncomingBytes   int64
	OrdinaryReassemblyBytes int64
	ReservedReassemblyBytes int64
	OrdinaryInflightBytes   int64
	ReservedInflightBytes   int64
	ReservedOnly            bool
	ClosedIdle              uint64
	ClosedForbidden         uint64
	ClosedChurn             uint64
	ClosedOverloaded        uint64
}

func (g *Gateway) FloodStats() FloodStats {
	return g.receive.stats(g.admission)
}

func (s *Server) FloodStats() FloodStats {
	return s.receive.stats(s.admission)
}

func (r *receiveAdmission) observeClose(cause error) {
	var app *quicgo.ApplicationError
	if !errors.As(cause, &app) || app.Remote {
		return
	}
	switch app.ErrorCode {
	case 200:
		r.closed[0].Add(1)
	case 403:
		r.closed[1].Add(1)
	case 429:
		r.closed[2].Add(1)
	case 503:
		r.closed[3].Add(1)
	}
}

func (r *receiveAdmission) stats(shared *streamAdmission) FloodStats {
	r.egress.mu.Lock()
	ordinaryEgress := r.egress.ordinary
	r.egress.mu.Unlock()

	stats := FloodStats{
		OrdinaryReassemblyBytes: r.memory.ordinary.reassembly.Load(), ReservedReassemblyBytes: r.memory.reserved.reassembly.Load(),
		OrdinaryInflightBytes: r.memory.ordinary.inflight.Load(), ReservedInflightBytes: r.memory.reserved.inflight.Load(),
		OrdinaryEgressBytes: ordinaryEgress, ReservedOnly: r.inbound.only.Load(),
		ClosedIdle: r.closed[0].Load(), ClosedForbidden: r.closed[1].Load(),
		ClosedChurn: r.closed[2].Load(), ClosedOverloaded: r.closed[3].Load(),
	}
	if r.reserved == nil {
		stats.OrdinaryIncomingBytes = shared.reservedPayloadBytes()
	} else {
		stats.OrdinaryIncomingBytes = r.ordinary.reservedPayloadBytes()
		stats.ReservedIncomingBytes = r.reserved.reservedPayloadBytes()
	}
	return stats
}
