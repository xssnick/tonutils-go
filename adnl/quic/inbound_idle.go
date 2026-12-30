package quic

import (
	"sync"
	"time"

	quicgo "github.com/xssnick/quic-go-ton"
)

// A single lazy timer per accepted connection ignores transport keepalives.
// Application activity moves the timestamp. Only expiry re-arms the timer.
// Without a timeout there is no timer, but eviction still needs the timestamp.
type inboundIdle struct {
	receive *receiveConnection
	conn    *quicgo.Conn
	timeout time.Duration

	mu     sync.Mutex
	last   time.Time
	timer  *time.Timer
	closed bool
}

func newInboundIdle(receive *receiveConnection, conn *quicgo.Conn, timeout time.Duration) *inboundIdle {
	state := &inboundIdle{receive: receive, conn: conn, timeout: timeout, last: time.Now()}
	if timeout > 0 {
		state.mu.Lock()
		state.timer = time.AfterFunc(timeout, state.check)
		state.mu.Unlock()
	}
	return state
}

func (i *inboundIdle) touch() {
	if i != nil {
		i.mu.Lock()
		i.last = time.Now()
		i.mu.Unlock()
	}
}

func (i *inboundIdle) lastActivity() time.Time {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.last
}

func (i *inboundIdle) stop() {
	i.mu.Lock()
	i.closed = true
	if i.timer != nil {
		i.timer.Stop()
	}
	i.mu.Unlock()
}

func (i *inboundIdle) check() {
	c := i.receive
	for {
		// Application classification can acquire its own locks, so sample it
		// outside all transport locks and recheck the installed classifier.
		classifier := c.admission.classifier.Load()
		reserved := classifier != nil && (*classifier)(c.peer) == ReceiveReserved
		i.mu.Lock()
		if i.closed || i.conn.Context().Err() != nil {
			i.mu.Unlock()
			return
		}
		if classifier != c.admission.classifier.Load() {
			i.mu.Unlock()
			continue
		}

		now := time.Now()
		if reserved || c.connection.activeStreams() > 0 || c.hasPendingSend() {
			i.last = now
		}
		if remaining := i.timeout - now.Sub(i.last); remaining > 0 {
			i.timer.Reset(remaining)
			i.mu.Unlock()
			return
		}
		i.closed = true
		i.mu.Unlock()

		// Ordinary inactivity is a clean application close, without IP cooldown.
		_ = i.conn.CloseWithError(200, "application inactivity")
		return
	}
}

func (c *receiveConnection) hasPendingSend() bool {
	gate := &c.admission.egress
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return c.sending > 0
}
