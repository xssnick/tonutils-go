package quic

import (
	"container/list"
	"errors"
	"time"
)

// ErrHandshakeFailed identifies a failed outbound wire handshake, including
// peer authentication. A resolver error, local cancellation or an established
// connection's subsequent close does not carry this classification.
var ErrHandshakeFailed = errors.New("quic: handshake failed")

const (
	initialDialBackoff = time.Second
	maxDialBackoff     = time.Minute
)

// Gateway.mu owns dial history independently of temporary Peer placeholders.
// Failure order provides O(1) bounded eviction when many distinct paths fail.
type gatewayDialBackoff struct {
	entries map[pathKey]*list.Element
	oldest  list.List
	nextGC  time.Time
}

type pathDialFailure struct {
	key   pathKey
	until time.Time
	delay time.Duration
	err   error
}

func (b *gatewayDialBackoff) gc(now time.Time) {
	if now.Before(b.nextGC) {
		return
	}
	b.nextGC = now.Add(maxDialBackoff)
	for key, elem := range b.entries {
		if !now.Before(elem.Value.(*pathDialFailure).until.Add(maxDialBackoff)) {
			b.forget(key)
		}
	}
}

func (b *gatewayDialBackoff) check(key pathKey, now time.Time) error {
	b.gc(now)
	if elem := b.entries[key]; elem != nil {
		f := elem.Value.(*pathDialFailure)
		if now.Before(f.until) {
			return f.err
		}
	}
	return nil
}

func (b *gatewayDialBackoff) fail(key pathKey, err error, now time.Time, capacity int) {
	b.gc(now)
	elem := b.entries[key]
	if elem != nil {
		f := elem.Value.(*pathDialFailure)
		f.delay = min(2*f.delay, maxDialBackoff)
		f.until, f.err = now.Add(f.delay), err
		b.oldest.MoveToBack(elem)
		return
	}
	if len(b.entries) >= capacity {
		b.forget(b.oldest.Front().Value.(*pathDialFailure).key)
	}
	if b.entries == nil {
		b.entries = make(map[pathKey]*list.Element)
	}
	f := &pathDialFailure{key: key, delay: initialDialBackoff, until: now.Add(initialDialBackoff), err: err}
	b.entries[key] = b.oldest.PushBack(f)
}

func (b *gatewayDialBackoff) forget(key pathKey) {
	if elem := b.entries[key]; elem != nil {
		delete(b.entries, key)
		b.oldest.Remove(elem)
	}
}

func (g *Gateway) checkDialBackoff(p *Peer) (uint64, error) {
	if g.limits.ExternalDialBackoff {
		return 0, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return p.handshakeGeneration, g.backoff.check(p.key, time.Now())
}

func (g *Gateway) recordDialFailure(p *Peer, generation uint64, err error) {
	if g.limits.ExternalDialBackoff || !errors.Is(err, ErrHandshakeFailed) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.peers[p.key] == p && p.handshakeGeneration == generation {
		g.backoff.fail(p.key, err, time.Now(), g.limits.MaxPeerPaths)
	}
}

func (g *Gateway) recordHandshake(p *Peer) {
	if g.limits.ExternalDialBackoff {
		return
	}
	g.mu.Lock()
	if g.peers[p.key] == p {
		p.handshakeGeneration++
		g.backoff.forget(p.key)
	}
	g.mu.Unlock()
}
