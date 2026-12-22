package rldp

// One contiguous delivery sample per source block, protected by activeTransfer.mx.
// The first ACK establishes a baseline. Inter-request gaps and the time until
// that ACK arrive are not delivery time.
type partDelivery struct {
	ackAt, sentAt int64
	received      uint32
	sampled       bool
}

func (s *partDelivery) observe(c *BBRv2Controller, ackAt, sentAt int64, seq, received, size uint32) {
	if s.sampled || received == 0 || received > seq || ackAt <= sentAt {
		return
	}
	if s.received == 0 {
		s.ackAt, s.sentAt, s.received = ackAt, sentAt, received
		return
	}
	if received <= s.received || ackAt <= s.ackAt || sentAt <= s.sentAt {
		return
	}
	bytes := int64(received-s.received) * int64(size)
	if bytes < 128<<10 {
		return
	}
	// Use the longer of the send and ACK spans to bound ACK compression.
	elapsed := max(ackAt-s.ackAt, sentAt-s.sentAt)
	if elapsed < 3 {
		return
	}
	rtt := c.CurrentMinRTT()
	if rtt <= 0 || ackAt-sentAt > rtt+max(int64(2), rtt/4) || seq-received > seq/50 {
		return
	}
	s.sampled = true
	rate := bytes * 1000 / elapsed
	for {
		prev := c.partRate.Load()
		if rate <= prev || c.partRate.CompareAndSwap(prev, rate) {
			return
		}
	}
}
