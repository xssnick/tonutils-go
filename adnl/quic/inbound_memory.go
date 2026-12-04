package quic

import (
	"cmp"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
)

// InflightLimits caps application work accepted from authenticated inbound
// connections. These are independent of the existing combined payload limits.
type InflightLimits struct {
	OrdinaryBytes int64
	ReservedBytes int64
}

const inboundHandlerOverhead = int64(16 << 10)

func (l InflightLimits) withDefaults() InflightLimits {
	if l.OrdinaryBytes == 0 {
		l.OrdinaryBytes = 1 << 30
	}
	if l.ReservedBytes == 0 {
		l.ReservedBytes = 4 << 30
	}
	return l
}

func (l InflightLimits) validate() error {
	l = l.withDefaults()
	if min(l.OrdinaryBytes, l.ReservedBytes) < inboundHandlerOverhead {
		return errors.New("quic: each in-flight limit must fit one handler's overhead")
	}
	return nil
}

type inboundMemoryClass struct {
	reassembly  atomic.Int64
	inflight    atomic.Int64
	maxInflight int64
}

type inboundMemory struct {
	ordinary, reserved inboundMemoryClass
	maxOrdinaryPending int64
	sweeping           atomic.Bool
	mu                 sync.Mutex
	sequence           uint64
	holders            map[*inboundBuffer]struct{}
}

type inboundBuffer struct {
	peer     *receiveConnection
	sequence uint64
	mu       sync.Mutex
	class    *inboundMemoryClass
	pending  int64
	closed   bool
}

func (c *receiveConnection) trackInboundMemory() *inboundBuffer {
	m := &c.admission.memory
	m.mu.Lock()
	m.sequence++
	b := &inboundBuffer{peer: c, sequence: m.sequence, class: &m.ordinary}
	if m.holders == nil {
		m.holders = make(map[*inboundBuffer]struct{})
	}
	m.holders[b] = struct{}{}
	m.mu.Unlock()
	c.buffer = b
	return b
}

// The parser's current payload and the handler's work never share a reclaim
// lifetime. Teardown detaches only incomplete reads. The shared outer payload
// quota is released by the actual reader or handler when it finishes.
func (b *inboundBuffer) detachLocked() {
	b.class.reassembly.Add(-b.pending)
	b.pending = 0
	b.closed = true
}

func (b *inboundBuffer) close() {
	b.mu.Lock()
	b.detachLocked()
	b.mu.Unlock()

	m := &b.peer.admission.memory
	m.mu.Lock()
	delete(m.holders, b)
	m.mu.Unlock()
}

func (b *inboundBuffer) setClassLocked(reserved bool) {
	m := &b.peer.admission.memory
	class := &m.ordinary
	if reserved {
		class = &m.reserved
	}
	if class != b.class {
		b.class.reassembly.Add(-b.pending)
		pending := class.reassembly.Add(b.pending)
		b.class = class
		if class == &m.ordinary {
			m.checkPressure(pending)
		}
	}
}

// Classifiers are application callbacks. Validate their identity after taking
// the connection lock so a replaced classifier cannot authorize an eviction.
func (b *inboundBuffer) lockCurrentClass() {
	a := b.peer.admission
	for {
		classify := a.classifier.Load()
		reserved := classify != nil && (*classify)(b.peer.peer) == ReceiveReserved
		b.mu.Lock()
		if a.classifier.Load() == classify {
			b.setClassLocked(reserved)
			return
		}
		b.mu.Unlock()
	}
}

func (b *inboundBuffer) add(n int64) bool {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	b.pending += n
	m := &b.peer.admission.memory
	class := b.class
	pending := class.reassembly.Add(n)
	b.mu.Unlock()
	if class == &m.ordinary {
		m.checkPressure(pending)
	}
	return true
}

func (b *inboundBuffer) subtractLocked(n int64) {
	if !b.closed {
		b.pending -= n
		b.class.reassembly.Add(-n)
	}
}

// A successfully dispatched handler owns its in-flight charge even if the
// peer closes. Its fixed cost also accounts for empty requests.
func (l *streamAdmissionLease) dispatch() bool {
	b := l.buffer
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	work := l.charged + inboundHandlerOverhead
	class := b.class
	for {
		current := class.inflight.Load()
		if work > class.maxInflight-current {
			return false
		}
		if class.inflight.CompareAndSwap(current, current+work) {
			break
		}
	}
	b.subtractLocked(l.charged)
	l.buffer = nil
	l.workClass = class
	return true
}

func (l *streamAdmissionLease) finishWork() {
	if class := l.workClass; class != nil {
		class.inflight.Add(-l.charged - inboundHandlerOverhead)
		l.workClass = nil
	}
}

func (m *inboundMemory) checkPressure(ordinaryPending int64) {
	if ordinaryPending > m.maxOrdinaryPending/10*9 && m.sweeping.CompareAndSwap(false, true) {
		go m.sweep()
	}
}

type inboundVictim struct {
	buffer *inboundBuffer
	bytes  int64
}

func (m *inboundMemory) sweep() {
	m.mu.Lock()
	victims := make([]inboundVictim, 0, len(m.holders))
	for b := range m.holders {
		victims = append(victims, inboundVictim{buffer: b})
	}
	m.mu.Unlock()
	for i := range victims {
		b := victims[i].buffer
		b.lockCurrentClass()
		if b.class == &m.ordinary {
			victims[i].bytes = b.pending
		}
		b.mu.Unlock()
	}
	if m.ordinary.reassembly.Load() > m.maxOrdinaryPending/10*9 {
		slices.SortFunc(victims, func(a, b inboundVictim) int {
			if n := cmp.Compare(b.bytes, a.bytes); n != 0 {
				return n
			}
			return cmp.Compare(b.buffer.sequence, a.buffer.sequence)
		})
		for _, v := range victims {
			if v.bytes == 0 || m.ordinary.reassembly.Load() <= m.maxOrdinaryPending/4*3 {
				break
			}
			b := v.buffer
			b.lockCurrentClass()
			if b.class != &m.ordinary || b.pending == 0 || m.ordinary.reassembly.Load() <= m.maxOrdinaryPending/4*3 {
				b.mu.Unlock()
				continue
			}
			b.detachLocked()
			b.mu.Unlock()
			b.peer.closeForPressure()
		}
	}
	m.sweeping.Store(false)
	m.checkPressure(m.ordinary.reassembly.Load())
}
