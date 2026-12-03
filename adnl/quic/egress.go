package quic

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	quicgo "github.com/xssnick/quic-go-ton"
)

// EgressLimits bounds boxed payloads and locally opened stream state per
// connection. Ordinary peers also share one gateway-wide pool.
type EgressLimits struct {
	OrdinaryConnectionBytes int64
	ReservedConnectionBytes int64
	OrdinaryTotalBytes      int64
}

const egressStreamOverhead = int64(16 << 10)

var ErrEgressLimit = errors.New("quic: outgoing byte budget exhausted")

func (l EgressLimits) withDefaults() EgressLimits {
	if l.OrdinaryConnectionBytes == 0 {
		l.OrdinaryConnectionBytes = 256 << 20
	}
	if l.ReservedConnectionBytes == 0 {
		l.ReservedConnectionBytes = 1 << 30
	}
	if l.OrdinaryTotalBytes == 0 {
		l.OrdinaryTotalBytes = 1 << 30
	}
	return l
}

func (l EgressLimits) validate() error {
	l = l.withDefaults()
	if min(l.OrdinaryConnectionBytes, l.ReservedConnectionBytes, l.OrdinaryTotalBytes) <= egressStreamOverhead {
		return errors.New("quic: each egress limit must exceed the overhead of one locally opened stream")
	}
	return nil
}

type egressAdmission struct {
	mu       sync.Mutex
	limits   EgressLimits
	ordinary int64
	order    uint64
	holders  map[*receiveConnection]struct{}
	sweeping bool
}

type sendReservation struct {
	conn  *receiveConnection
	bytes int64
}

// Charge before opening the stream or writing its payload. Reclassification
// transfers all of the connection's existing charges at the next admission.
func (c *receiveConnection) reserveSend(payloadLen int, locallyOpened bool) (sendReservation, error) {
	_, _, _, total, err := boxedObjectHeader(0, payloadLen)
	if err != nil {
		return sendReservation{}, err
	}
	n := int64(total)
	if locallyOpened {
		n += egressStreamOverhead
	}
	gate := &c.admission.egress
	pooled := c.lockEgressClass()
	defer func() {
		gate.scheduleSweepLocked()
		gate.mu.Unlock()
	}()
	if c.egressClosed {
		return sendReservation{}, ErrPeerClosed
	}
	capacity := gate.limits.ReservedConnectionBytes
	if pooled {
		capacity = gate.limits.OrdinaryConnectionBytes
		if n > gate.limits.OrdinaryTotalBytes-gate.ordinary {
			return sendReservation{}, ErrEgressLimit
		}
	}
	if n > capacity-c.sending {
		return sendReservation{}, ErrEgressLimit
	}
	c.sending += n
	if pooled {
		gate.ordinary += n
	}
	if c.closeForPressure != nil && c.sending == n {
		if gate.holders == nil {
			gate.holders = make(map[*receiveConnection]struct{})
		}
		if c.egressOrder == 0 {
			gate.order++
			c.egressOrder = gate.order
		}
		gate.holders[c] = struct{}{}
	}
	return sendReservation{conn: c, bytes: n}, nil
}

func (r sendReservation) release() {
	r.conn.idle.touch()
	gate := &r.conn.admission.egress
	gate.mu.Lock()
	if !r.conn.egressClosed {
		r.conn.sending -= r.bytes
		if r.conn.pooled {
			gate.ordinary -= r.bytes
		}
		if r.conn.sending == 0 {
			delete(gate.holders, r.conn)
		}
	}
	gate.mu.Unlock()
}

func (c *receiveConnection) bindEgress(conn *quicgo.Conn) {
	c.closeForPressure = func() {
		c.admission.discourageInbound(conn, 3*time.Second)
		_ = conn.CloseWithError(503, "buffer memory pressure")
	}
	ctx := conn.Context()
	context.AfterFunc(ctx, func() {
		c.closeEgress()
		c.admission.observeClose(context.Cause(ctx))
	})
}

func (c *receiveConnection) closeEgress() {
	gate := &c.admission.egress
	gate.mu.Lock()
	c.closeEgressLocked()
	gate.mu.Unlock()
}

func (c *receiveConnection) closeEgressLocked() {
	gate := &c.admission.egress
	if c.pooled {
		gate.ordinary -= c.sending
	}
	c.sending = 0
	c.egressClosed = true
	delete(gate.holders, c)
}

// Sample the application classifier outside transport locks. If the classifier
// was replaced while it ran, retry before committing that stale decision.
func (c *receiveConnection) lockEgressClass() bool {
	g := &c.admission.egress
	for {
		classify := c.admission.classifier.Load()
		ordinary := classify == nil || (*classify)(c.peer) != ReceiveReserved
		g.mu.Lock()
		if c.admission.classifier.Load() == classify {
			c.setEgressClassLocked(ordinary)
			return ordinary
		}
		g.mu.Unlock()
	}
}

func (c *receiveConnection) setEgressClassLocked(ordinary bool) {
	if c.pooled == ordinary {
		return
	}
	gate := &c.admission.egress
	if ordinary {
		gate.ordinary += c.sending
	} else {
		gate.ordinary -= c.sending
	}
	c.pooled = ordinary
}

// Schedule at most one sweep while ordinary sends cross the high watermark.
// A workload that drains before the worker runs needs no eviction.
func (g *egressAdmission) scheduleSweepLocked() {
	if !g.sweeping && len(g.holders) != 0 && g.ordinary > g.limits.OrdinaryTotalBytes/10*9 {
		g.sweeping = true
		go g.sweep()
	}
}

type egressHolder struct {
	conn  *receiveConnection
	bytes int64
}

func (g *egressAdmission) sweep() {
	g.mu.Lock()
	holders := make([]egressHolder, 0, len(g.holders))
	for c := range g.holders {
		holders = append(holders, egressHolder{conn: c})
	}
	g.mu.Unlock()

	// Refresh every live holder before selecting victims: a newly reserved
	// connection may already have relieved the entire ordinary pool.
	for i := range holders {
		c := holders[i].conn
		ordinary := c.lockEgressClass()
		if ordinary {
			holders[i].bytes = c.sending
		}
		g.mu.Unlock()
	}
	g.mu.Lock()
	pressure := g.ordinary > g.limits.OrdinaryTotalBytes/10*9
	g.mu.Unlock()
	if pressure {
		slices.SortFunc(holders, func(a, b egressHolder) int {
			if n := cmp.Compare(b.bytes, a.bytes); n != 0 {
				return n
			}
			return cmp.Compare(b.conn.egressOrder, a.conn.egressOrder)
		})
		low := g.limits.OrdinaryTotalBytes / 4 * 3
		for _, h := range holders {
			if h.bytes == 0 {
				break
			}
			c := h.conn
			ordinary := c.lockEgressClass()
			if g.ordinary <= low {
				g.mu.Unlock()
				break
			}
			if !ordinary || c.sending == 0 {
				g.mu.Unlock()
				continue
			}
			c.closeEgressLocked()
			g.mu.Unlock()
			c.closeForPressure()
		}
	}

	g.mu.Lock()
	g.sweeping = false
	// Reservations may have changed while classifying or closing victims.
	g.scheduleSweepLocked()
	g.mu.Unlock()
}
