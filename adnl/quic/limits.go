package quic

import (
	"errors"
	"math"
	"time"
)

const (
	// QuicConnectionOptions::DEFAULT_MAX_STREAMS_BIDI (quic-pimpl.h). Anything
	// lower is tighter than the C++ node advertises.
	defaultMaxIncomingStreams = int64(4096)
	// Concurrent application-level stream processing. The per-connection number is
	// the real gate; the receiver-wide one is a burst pool on top of it.
	defaultMaxConcurrentIncomingStreams              = 4096
	defaultMaxConcurrentIncomingStreamsPerConnection = 64
	// Streams every connection may serve without touching the shared pool, so
	// no set of peers can starve another connection down to zero.
	defaultGuaranteedStreamsPerConnection = 2
	// Combined Go payload limits span pending reads and active handlers. Large
	// reads commit their declared body only after a complete staging prefix.
	defaultMaxBufferedIncomingBytes              = 32 * int64(DefaultMaxObjectSize)
	defaultMaxBufferedIncomingBytesPerConnection = 4 * int64(DefaultMaxObjectSize)
	// Idle, not absolute: see readIncomingBoxedObject.
	defaultStreamReadTimeout                    = 15 * time.Second
	defaultOrdinaryPendingStreamTimeout         = 10 * time.Second
	defaultReservedPendingStreamTimeout         = 300 * time.Second
	defaultOrdinaryInactivityTimeout            = 120 * time.Second
	defaultNewConnectionRateLimitCapacity       = 10
	defaultDiscouragedIPInterval                = 5 * time.Second
	defaultForbiddenIPCooldown                  = 5 * time.Minute
	defaultNewConnectionRateLimitPeriod         = 200 * time.Millisecond
	defaultGlobalNewConnectionRateLimitCapacity = 100000
	defaultGlobalNewConnectionRateLimitPeriod   = 10 * time.Microsecond
	defaultMaxConnectionRateLimiterEntries      = 16384
	// Handshakes in progress have their own bound, as in the C++ node, so that
	// they and established connections cannot take each other's room.
	defaultMaxHalfOpenConnections = 16384
)

// Connection and peer path defaults. They are read unsynchronized by
// DefaultLimits, that is by NewServer, NewGateway and Dial while they build the
// Limits of the instance being constructed. Set them before constructing
// servers or gateways: writing them while any construction can run concurrently
// is a data race, and an already constructed instance keeps the values it was
// built with. Use NewServerWithLimits and NewGatewayWithLimits for
// per-instance configuration.
var (
	DefaultMaxConnections      = 4096
	DefaultMaxConnectionsPerIP = 1000
	// Above DefaultMaxConnections plus the outbound reserve, with 512 paths left
	// for reserved and dialed peers: ordinary connections must reach their cap,
	// where the busiest address is thinned out, before the path table refuses
	// newcomers.
	DefaultMaxPeerPaths        = 5120
	DefaultOutboundPathReserve = 512
)

// Limits bounds QUIC protocol and application resources for one Server or
// Gateway. MaxIncomingStreams keeps quic-go semantics: zero selects its
// default and a negative value disables peer-initiated bidirectional streams.
// Other limits must be positive unless documented otherwise.
type Limits struct {
	// MessageUniStreams enables the testnet directional transport. Listeners accept
	// one-way messages, while dialers grant no peer-initiated stream credit.
	MessageUniStreams bool
	// ExternalDialBackoff gives responsibility for retry cooldowns to the
	// caller. Gateway still reports handshake failures and inbound handshakes.
	ExternalDialBackoff bool
	// Egress limits apply to sends over authenticated connections in both directions.
	// Zero fields select the reference limits.
	Egress EgressLimits
	// Inflight bounds payload plus 16 KiB per dispatched inbound handler.
	// Zero fields select 1 GiB for ordinary peers and 4 GiB for reserved peers.
	Inflight InflightLimits
	// MaxObjectSize is the default whole-stream cap. Client.Query may override
	// it for that response stream with a positive maxAnswer.
	MaxObjectSize      int64
	MaxIncomingStreams int64
	// MaxConcurrentIncomingStreams bounds each receive class separately, so
	// ordinary and reserved peers together may use twice this many slots.
	MaxConcurrentIncomingStreams              int
	MaxConcurrentIncomingStreamsPerConnection int
	MaxBufferedIncomingBytes                  int64
	MaxBufferedIncomingBytesPerConnection     int64
	// ReservedIncomingBytes partitions MaxBufferedIncomingBytes into ordinary
	// and reserved peer budgets. A ReceiveClassifier selects the peer class
	// before reading each stream or query answer. Both pools must fit a maximum
	// object; neither class can borrow the other's capacity. Zero preserves the
	// default admission policy, including outbound receive behavior.
	ReservedIncomingBytes int64
	// GuaranteedStreamsPerConnection is how many concurrent inbound streams a
	// connection may serve without consuming a slot from the receiver-wide
	// pool of its class. Zero selects the default.
	GuaranteedStreamsPerConnection int
	// StreamReadTimeout is an idle bound, refreshed when the stream makes
	// progress, independently of the pending object's absolute deadline.
	StreamReadTimeout time.Duration
	// StreamTotalTimeout overrides the pending object deadline. Zero chooses
	// 10 seconds for ordinary inbound peers and 300 seconds for reserved peers
	// or outbound paths. Locally opened queries and messages with a context deadline use
	// the caller's deadline. A positive value also caps an answer write.
	StreamTotalTimeout time.Duration
	// OrdinaryInactivityTimeout closes an ordinary incoming connection that
	// has no application work for this interval. QUIC keepalives do not count.
	// Zero disables this check; DefaultLimits uses 120 seconds.
	OrdinaryInactivityTimeout time.Duration
	// MaxConnections bounds authenticated ordinary inbound connections. Over it
	// the least recently active connection of the address holding the most is
	// closed. Reserved peers are not counted. In a Gateway, reserved and dialed
	// paths also occupy MaxPeerPaths-OutboundPathReserve, so MaxConnections plus
	// both must stay below it, or the path table refuses newcomers first.
	// MaxConnectionsPerIP bounds all inbound connections of one address, including
	// handshakes in progress. Locally initiated connections remain bounded by
	// MaxPeerPaths.
	MaxConnections                       int
	MaxConnectionsPerIP                  int
	NewConnectionRateLimitCapacity       int
	NewConnectionRateLimitPeriod         time.Duration
	GlobalNewConnectionRateLimitCapacity int
	GlobalNewConnectionRateLimitPeriod   time.Duration
	MaxConnectionRateLimiterEntries      int
	// DiscouragedIPInterval spaces accepted inbound handshakes from an address
	// whose authenticated connection was shed. Zero selects five seconds.
	DiscouragedIPInterval time.Duration
	// ForbiddenIPCooldown is the duration of that throttle after a reserved-only
	// refusal. Zero selects five minutes.
	ForbiddenIPCooldown time.Duration
	MaxPeerPaths        int
	// OutboundPathReserve bounds ordinary inbound peer paths to
	// MaxPeerPaths-OutboundPathReserve, keeping the remainder available for
	// locally initiated paths regardless of inbound pressure.
	OutboundPathReserve int
}

// Clamped to the per-connection cap so lowering only that cap stays valid.
func (l Limits) guaranteedStreamsPerConnection() int {
	guaranteed := l.GuaranteedStreamsPerConnection
	if guaranteed <= 0 {
		guaranteed = defaultGuaranteedStreamsPerConnection
	}
	if guaranteed > l.MaxConcurrentIncomingStreamsPerConnection {
		guaranteed = l.MaxConcurrentIncomingStreamsPerConnection
	}
	return guaranteed
}

// StreamWriteTimeout is the idle bound applied to writing an answer. It tracks
// StreamReadTimeout so there is one knob for "peer went quiet".
func (l Limits) StreamWriteTimeout() time.Duration {
	return l.StreamReadTimeout
}

// The reserve is clamped to half the table so lowering MaxPeerPaths alone stays
// valid and inbound is never squeezed out entirely.
func (l Limits) inboundPeerPathBudget() int {
	reserve := l.OutboundPathReserve
	if maxReserve := l.MaxPeerPaths / 2; reserve > maxReserve {
		reserve = maxReserve
	}
	return l.MaxPeerPaths - reserve
}

// DefaultLimits returns the production defaults used by TON QUIC.
func DefaultLimits() Limits {
	return Limits{
		MaxObjectSize:                             DefaultMaxObjectSize,
		MaxIncomingStreams:                        defaultMaxIncomingStreams,
		MaxConcurrentIncomingStreams:              defaultMaxConcurrentIncomingStreams,
		MaxConcurrentIncomingStreamsPerConnection: defaultMaxConcurrentIncomingStreamsPerConnection,
		MaxBufferedIncomingBytes:                  defaultMaxBufferedIncomingBytes,
		MaxBufferedIncomingBytesPerConnection:     defaultMaxBufferedIncomingBytesPerConnection,
		GuaranteedStreamsPerConnection:            defaultGuaranteedStreamsPerConnection,
		OrdinaryInactivityTimeout:                 defaultOrdinaryInactivityTimeout,
		StreamReadTimeout:                         defaultStreamReadTimeout,
		MaxConnections:                            DefaultMaxConnections,
		MaxConnectionsPerIP:                       DefaultMaxConnectionsPerIP,
		NewConnectionRateLimitCapacity:            defaultNewConnectionRateLimitCapacity,
		DiscouragedIPInterval:                     defaultDiscouragedIPInterval,
		ForbiddenIPCooldown:                       defaultForbiddenIPCooldown,
		NewConnectionRateLimitPeriod:              defaultNewConnectionRateLimitPeriod,
		GlobalNewConnectionRateLimitCapacity:      defaultGlobalNewConnectionRateLimitCapacity,
		GlobalNewConnectionRateLimitPeriod:        defaultGlobalNewConnectionRateLimitPeriod,
		MaxConnectionRateLimiterEntries:           defaultMaxConnectionRateLimiterEntries,
		MaxPeerPaths:                              DefaultMaxPeerPaths,
		OutboundPathReserve:                       DefaultOutboundPathReserve,
	}
}

func (l Limits) validate() error {
	if l.MaxObjectSize <= 0 {
		return errors.New("quic: MaxObjectSize must be positive")
	}
	maxObjectSize := maxBoxedObjectWireSize
	if maxInt := int64(^uint(0) >> 1); maxInt < maxObjectSize {
		maxObjectSize = maxInt
	}
	if l.MaxObjectSize > maxObjectSize {
		return errors.New("quic: MaxObjectSize exceeds protocol or platform limit")
	}
	if l.MaxConcurrentIncomingStreams <= 0 {
		return errors.New("quic: MaxConcurrentIncomingStreams must be positive")
	}
	if l.MaxConcurrentIncomingStreamsPerConnection <= 0 {
		return errors.New("quic: MaxConcurrentIncomingStreamsPerConnection must be positive")
	}
	if l.MaxConcurrentIncomingStreamsPerConnection > l.MaxConcurrentIncomingStreams {
		return errors.New("quic: MaxConcurrentIncomingStreamsPerConnection exceeds global limit")
	}
	if l.MaxBufferedIncomingBytes <= 0 {
		return errors.New("quic: MaxBufferedIncomingBytes must be positive")
	}
	if l.MaxBufferedIncomingBytesPerConnection <= 0 {
		return errors.New("quic: MaxBufferedIncomingBytesPerConnection must be positive")
	}
	if l.MaxBufferedIncomingBytesPerConnection > l.MaxBufferedIncomingBytes {
		return errors.New("quic: MaxBufferedIncomingBytesPerConnection exceeds global limit")
	}
	if l.MaxObjectSize > l.MaxBufferedIncomingBytes {
		return errors.New("quic: MaxObjectSize exceeds global buffered byte limit")
	}
	if l.MaxObjectSize > l.MaxBufferedIncomingBytesPerConnection {
		return errors.New("quic: MaxObjectSize exceeds per-connection buffered byte limit")
	}
	if err := l.Inflight.validate(); err != nil {
		return err
	}
	if err := l.Egress.validate(); err != nil {
		return err
	}
	if l.ReservedIncomingBytes < 0 {
		return errors.New("quic: ReservedIncomingBytes cannot be negative")
	}
	if l.ReservedIncomingBytes > 0 && (l.ReservedIncomingBytes < l.MaxObjectSize || l.ReservedIncomingBytes > l.MaxBufferedIncomingBytes-l.MaxObjectSize) {
		return errors.New("quic: ordinary and reserved incoming byte budgets must each fit MaxObjectSize")
	}
	if l.StreamReadTimeout <= 0 {
		return errors.New("quic: StreamReadTimeout must be positive")
	}
	if l.OrdinaryInactivityTimeout < 0 {
		return errors.New("quic: OrdinaryInactivityTimeout cannot be negative")
	}
	if l.StreamTotalTimeout < 0 {
		return errors.New("quic: StreamTotalTimeout cannot be negative")
	}
	if l.GuaranteedStreamsPerConnection < 0 {
		return errors.New("quic: GuaranteedStreamsPerConnection cannot be negative")
	}
	if l.MaxConnections <= 0 {
		return errors.New("quic: MaxConnections must be positive")
	}
	if l.MaxConnectionsPerIP <= 0 {
		return errors.New("quic: MaxConnectionsPerIP must be positive")
	}
	if l.NewConnectionRateLimitCapacity <= 0 {
		return errors.New("quic: NewConnectionRateLimitCapacity must be positive")
	}
	if l.DiscouragedIPInterval < 0 || l.ForbiddenIPCooldown < 0 {
		return errors.New("quic: discouraged IP durations cannot be negative")
	}
	if l.NewConnectionRateLimitPeriod <= 0 {
		return errors.New("quic: NewConnectionRateLimitPeriod must be positive")
	}
	if rateLimitDurationOverflows(l.NewConnectionRateLimitCapacity, l.NewConnectionRateLimitPeriod) {
		return errors.New("quic: per-IP new connection rate limit duration overflows")
	}
	if l.GlobalNewConnectionRateLimitCapacity <= 0 {
		return errors.New("quic: GlobalNewConnectionRateLimitCapacity must be positive")
	}
	if l.GlobalNewConnectionRateLimitPeriod <= 0 {
		return errors.New("quic: GlobalNewConnectionRateLimitPeriod must be positive")
	}
	if rateLimitDurationOverflows(
		l.GlobalNewConnectionRateLimitCapacity,
		l.GlobalNewConnectionRateLimitPeriod,
	) {
		return errors.New("quic: global new connection rate limit duration overflows")
	}
	if l.MaxConnectionRateLimiterEntries <= 0 {
		return errors.New("quic: MaxConnectionRateLimiterEntries must be positive")
	}
	if l.MaxPeerPaths <= 0 {
		return errors.New("quic: MaxPeerPaths must be positive")
	}
	if l.OutboundPathReserve < 0 {
		return errors.New("quic: OutboundPathReserve cannot be negative")
	}
	return nil
}

func rateLimitDurationOverflows(capacity int, period time.Duration) bool {
	if capacity <= 1 {
		return false
	}
	return uint64(capacity-1) > uint64(math.MaxInt64)/uint64(period)
}
