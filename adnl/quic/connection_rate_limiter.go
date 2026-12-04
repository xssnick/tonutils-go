package quic

import (
	"net"
	"sync"
	"time"
)

const connectionRateLimiterCleanupPeriod = 10 * time.Second

type rateLimitState struct {
	readyAt time.Time
}

func (s *rateLimitState) take(now time.Time, capacity int, period time.Duration) bool {
	emissionInterval := time.Duration(capacity-1) * period
	minReadyAt := now.Add(-emissionInterval)
	if s.readyAt.IsZero() || s.readyAt.Before(minReadyAt) {
		s.readyAt = minReadyAt
	}
	if s.readyAt.After(now) {
		return false
	}
	s.readyAt = s.readyAt.Add(period)
	return true
}

func (s *rateLimitState) full(now time.Time, capacity int, period time.Duration) bool {
	emissionInterval := time.Duration(capacity-1) * period
	return s.readyAt.Before(now.Add(-emissionInterval))
}

type connectionSourceState struct {
	rateLimitState
	discouragedUntil time.Time
	nextAllowed      time.Time
}

// newConnectionRateLimiter mirrors the C++ QUIC GCRA policy: a small burst
// and sustained rate per source IP, followed by a high-capacity global guard.
// Entries that have fully refilled are discarded periodically.
type newConnectionRateLimiter struct {
	mu sync.Mutex

	perIPCapacity       int
	perIPPeriod         time.Duration
	globalCapacity      int
	globalPeriod        time.Duration
	maxEntries          int
	discouragedInterval time.Duration
	forbiddenDuration   time.Duration

	perIP     map[remoteAddressKey]connectionSourceState
	global    rateLimitState
	cleanupAt time.Time
}

func newConnectionRateLimits(limits Limits) *newConnectionRateLimiter {
	interval, forbidden := limits.DiscouragedIPInterval, limits.ForbiddenIPCooldown
	if interval == 0 {
		interval = defaultDiscouragedIPInterval
	}
	if forbidden == 0 {
		forbidden = defaultForbiddenIPCooldown
	}
	return &newConnectionRateLimiter{
		discouragedInterval: interval, forbiddenDuration: forbidden,
		perIPCapacity:  limits.NewConnectionRateLimitCapacity,
		perIPPeriod:    limits.NewConnectionRateLimitPeriod,
		globalCapacity: limits.GlobalNewConnectionRateLimitCapacity,
		globalPeriod:   limits.GlobalNewConnectionRateLimitPeriod,
		maxEntries:     limits.MaxConnectionRateLimiterEntries,
		perIP:          make(map[remoteAddressKey]connectionSourceState),
	}
}

func (l *newConnectionRateLimiter) allow(addr net.Addr) error {
	return l.allowKeyAt(remoteIPKey(addr), time.Now())
}

func (l *newConnectionRateLimiter) allowAt(ip string, now time.Time) error {
	return l.allowKeyAt(remoteAddressKey{fallback: ip}, now)
}

func (l *newConnectionRateLimiter) allowKeyAt(ip remoteAddressKey, now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.cleanup(now)

	state, exists := l.perIP[ip]
	if !exists && len(l.perIP) >= l.maxEntries {
		return errConnectionRateLimiterFull
	}
	discouraged := now.Before(state.discouragedUntil)
	if discouraged && now.Before(state.nextAllowed) {
		return errNewConnectionRateLimited
	}
	if !state.take(now, l.perIPCapacity, l.perIPPeriod) {
		l.scheduleCleanup(now)
		return errNewConnectionRateLimited
	}
	if !l.global.take(now, l.globalCapacity, l.globalPeriod) {
		return errGlobalNewConnectionRateLimited
	}

	if discouraged {
		state.nextAllowed = now.Add(l.discouragedInterval)
	}
	l.perIP[ip] = state
	l.scheduleCleanup(now)
	return nil
}

func (l *newConnectionRateLimiter) cleanup(now time.Time) {
	if l.cleanupAt.IsZero() || now.Before(l.cleanupAt) {
		return
	}

	for ip, state := range l.perIP {
		if !now.Before(state.discouragedUntil) && state.full(now, l.perIPCapacity, l.perIPPeriod) {
			delete(l.perIP, ip)
		}
	}
	if len(l.perIP) == 0 {
		l.cleanupAt = time.Time{}
	} else {
		l.cleanupAt = now.Add(connectionRateLimiterCleanupPeriod)
	}
}

func (l *newConnectionRateLimiter) scheduleCleanup(now time.Time) {
	if l.cleanupAt.IsZero() {
		l.cleanupAt = now.Add(connectionRateLimiterCleanupPeriod)
	}
}

// A forbidden or evicted inbound source still gets opportunities to authenticate
// another identity sharing its IP. Only accepted connections spend a throttle
// slot, and a shorter verdict never truncates a longer one.
func (l *newConnectionRateLimiter) discourageKeyAt(ip remoteAddressKey, now time.Time, duration time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cleanup(now)
	state, found := l.perIP[ip]
	if !found && len(l.perIP) >= l.maxEntries {
		return
	}
	if until := now.Add(duration); until.After(state.discouragedUntil) {
		state.discouragedUntil = until
	}
	state.nextAllowed = now.Add(l.discouragedInterval)
	l.perIP[ip] = state
	l.scheduleCleanup(now)
}
