package rldp

import (
	"fmt"
	"math"
	"sync/atomic"
	"time"
)

var BBRLogger func(a ...any) = nil

type SendClock struct {
	mask      uint32
	startedAt int64
	slots     []atomic.Uint64 // packed: [seqno:32][t_ms:32]
}

func NewSendClock(capPow2 int) *SendClock {
	if capPow2&(capPow2-1) != 0 {
		panic("cap must be power of two")
	}

	s := &SendClock{
		startedAt: time.Now().UnixMilli(),
		mask:      uint32(capPow2 - 1),
		slots:     make([]atomic.Uint64, capPow2),
	}
	return s
}

func pack(seq, ms uint32) uint64       { return (uint64(seq) << 32) | uint64(ms) }
func unpack(v uint64) (seq, ms uint32) { return uint32(v >> 32), uint32(v) }

func (s *SendClock) OnSend(seq uint32, nowMs int64) {
	idx := seq & s.mask
	s.slots[idx].Store(pack(seq, uint32(nowMs-s.startedAt)))
}

func (s *SendClock) SentAt(seq uint32) (ms int64, ok bool) {
	idx := seq & s.mask
	v := s.slots[idx].Load()
	if hi, lo := unpack(v); hi == seq {
		return int64(lo) + s.startedAt, true
	}
	return 0, false
}

type BBRv2Options struct {
	// Time window for bottleneck bandwidth estimation (seconds)
	BtlBwWindowSec int

	// Minimum duration of a gain cycle in ProbeBW (ms)
	ProbeBwCycleMs int64

	// Duration of ProbeRTT phase (ms)
	ProbeRTTDurationMs int64

	// MinRTT staleness timeout (ms): enter ProbeRTT if minRTT hasn't been refreshed longer than this
	MinRTTExpiryMs int64

	// Lower and upper bounds for pacing (bytes/sec)
	MinRate int64
	MaxRate int64 // 0 = no cap

	// Initial pacing rate (bytes/sec). If zero, the token bucket rate is used.
	InitialRate int64

	// Threshold for "high loss" (fraction)
	HighLoss float64 // e.g., 0.02..0.1

	// Beta factor to shrink inflight_hi when losses are high
	Beta float64 // e.g., 0.85

	// Initial "guessed" RTT if ObserveRTT is unavailable
	DefaultRTTMs int64

	// Minimum ACK window duration (ms) to avoid updating too frequently
	MinSampleMs int64

	Name string
}

type BBRv2Controller struct {
	limiter   *TokenBucket
	opts      BBRv2Options
	partRate  atomic.Int64
	fastStart bool // RLDPv2 can measure the initial flight using per-symbol feedback.

	// Accumulators for input deltas
	_total   atomic.Int64
	_recv    atomic.Int64
	_samples atomic.Int64
	lastProc atomic.Int64 // unix ms of the last update

	// BBR state
	state       atomic.Int32 // 0=startup, 1=drain, 2=probebw, 3=probertt
	cycleStamp  atomic.Int64 // start time of the current gain cycle
	cycleIndex  atomic.Int32 // index within the gain table
	fullBW      atomic.Int64 // "full bandwidth" detection
	fullBWCount atomic.Int32

	// Filters and estimates
	btlbw             atomic.Int64 // bytes/sec (max filter)
	minRTT            atomic.Int64 // ms
	lastRTT           atomic.Int64 // ms
	minRTTAt          atomic.Int64 // unix ms when minRTT was last updated
	minRTTProvisional atomic.Bool
	inflight          atomic.Int64 // target inflight (bytes), roughly BtlBw * minRTT
	hiInflight        atomic.Int64
	loInflight        atomic.Int64

	// Loss accounting for the current window
	lossTotal atomic.Int64
	lossLost  atomic.Int64
	lastAckTs atomic.Int64 // unix ms marking the start of the ACK window
	rateAcked atomic.Int64
	rateAckTs atomic.Int64 // unix ms marking the start of the delivery-rate window

	// Current pacing rate (bytes/sec)
	pacingRate   atomic.Int64
	deliveryRate atomic.Int64

	appLimited      atomic.Bool
	appLimitedUntil atomic.Int64 // unix ms, samples measured before it were shaped by the peer, not the path

	dbgLast atomic.Int64

	lastBtlBwDecay atomic.Int64

	lastLossRate  atomic.Uint64
	lastSampleTot atomic.Int64
	lastSampleLos atomic.Int64

	lastActive atomic.Int64
}

func NewBBRv2Controller(l *TokenBucket, o BBRv2Options) *BBRv2Controller {
	applyBBRDefaults(&o)
	now := nowMs()
	c := &BBRv2Controller{
		limiter: l,
		opts:    o,
	}
	c.state.Store(0)
	c.cycleStamp.Store(now)
	c.lastProc.Store(now)
	c.lastAckTs.Store(now)
	c.rateAckTs.Store(now)
	c.lastBtlBwDecay.Store(now)
	c.lastActive.Store(now)

	if o.DefaultRTTMs > 0 {
		c.minRTT.Store(o.DefaultRTTMs)
		c.minRTTAt.Store(now)
	} else {
		c.minRTT.Store(25)
		c.minRTTAt.Store(now)
	}
	c.lastRTT.Store(c.minRTT.Load())
	c.minRTTProvisional.Store(true)

	start := o.InitialRate
	if start <= 0 {
		start = l.GetRate()
	}
	if start <= 0 {
		start = max64(o.MinRate, 1024*64)
	}
	if start < o.MinRate {
		start = o.MinRate
	}
	if o.MaxRate > 0 && start > o.MaxRate {
		start = o.MaxRate
	}
	c.btlbw.Store(start)
	c.pacingRate.Store(start)
	l.SetRate(start)
	initialInflight := rateToInflight(start, c.minRTT.Load())
	c.applyInflightLimit(initialInflight)
	c.hiInflight.Store(c.inflight.Load())
	c.loInflight.Store(0)

	return c
}

// seedPacing runs only during construction, before publishing the client.
// Raise the refill rate, but never add tokens or import the other flow's
// congestion window, loss counters, or RTT samples.
func (c *BBRv2Controller) seedPacing(rate int64) {
	start := c.pacingRate.Load()
	if c.opts.MaxRate > 0 {
		rate = min(rate, c.opts.MaxRate)
	}
	if rate <= start {
		return
	}
	if start <= math.MaxInt64/8 {
		rate = min(rate, 8*start)
	}
	c.btlbw.Store(rate)
	c.pacingRate.Store(rate)
	c.hiInflight.Store(rateToInflight(rate, c.minRTT.Load()))
	c.limiter.SetRate(rate)
}

func applyBBRDefaults(o *BBRv2Options) {
	if o.BtlBwWindowSec == 0 {
		o.BtlBwWindowSec = 10
	}
	if o.ProbeBwCycleMs == 0 {
		o.ProbeBwCycleMs = 200
	}
	if o.ProbeRTTDurationMs == 0 {
		o.ProbeRTTDurationMs = 150
	}
	if o.MinRTTExpiryMs == 0 {
		o.MinRTTExpiryMs = 10_000 // 10s
	}
	if o.MinRate == 0 {
		o.MinRate = 32 * 1024 // 32 KiB/s
	}
	if o.HighLoss == 0 {
		o.HighLoss = 0.05 // 5%
	}
	if o.Beta == 0 {
		o.Beta = 0.85
	}
	if o.DefaultRTTMs == 0 {
		o.DefaultRTTMs = 25
	}
	if o.MinSampleMs == 0 {
		o.MinSampleMs = 50
	}
}

func (c *BBRv2Controller) SetAppLimited(v bool) { c.appLimited.Store(v) }

func (c *BBRv2Controller) markActive(now int64) {
	last := c.lastActive.Load()
	if now-last <= 800 {
		c.lastActive.Store(now)
		return
	}

	idleMs := max64(800, 2*max64(c.minRTT.Load(), 1))
	if last > 0 && now-last > idleMs {
		// Only an idle restart needs to arbitrate between concurrent events.
		last = c.lastActive.Swap(now)
		if last > 0 && now-last > idleMs {
			c.resetForNewFlow(now)
		}
		return
	}
	c.lastActive.Store(now)
}

func (c *BBRv2Controller) applyInflightLimit(inflight int64) {
	if inflight < 0 {
		inflight = 0
	}
	c.inflight.Store(inflight)

	burst := inflight + inflight/4
	const minBurst = 32 * 1024
	if burst < minBurst {
		burst = minBurst
	}

	if maxRate := c.opts.MaxRate; maxRate > 0 {
		maxBurst := rateToInflight(maxRate, max64(c.minRTT.Load(), 1))
		if maxBurst > 0 && burst > maxBurst {
			burst = maxBurst
		}
	}

	c.limiter.SetCapacityBytes(burst)
}

func (c *BBRv2Controller) OnNewSendBurst() {
	now := nowMs()
	if c.appLimited.Swap(false) {
		c.fullBW.Store(0)
		c.fullBWCount.Store(0)
		// what goes out now is still sized by the peer's request, and its acks land within a couple of RTTs
		c.appLimitedUntil.Store(now + 2*max64(c.minRTT.Load(), 1))
	}
	c.markActive(now)
}

func (c *BBRv2Controller) ObserveDelta(total, recv int64) {
	if total == 0 && recv == 0 {
		return
	}
	c.markActive(nowMs())
	c._total.Add(total)
	c._recv.Add(recv)
	c._samples.Add(1)
	if total != 0 {
		c.maybeUpdate()
	}
}

func (c *BBRv2Controller) ObserveRTT(rttMs int64) {
	if rttMs <= 0 {
		return
	}

	now := nowMs()
	c.markActive(now)
	old := c.minRTT.Load()
	provisional := c.minRTTProvisional.Load()

	if old == 0 || provisional || rttMs < old {
		c.minRTT.Store(rttMs)
		c.minRTTAt.Store(now)
		c.minRTTProvisional.Store(false)
	} else if rttMs <= old+max64(1, old/8) { // <= 12.5% from min
		c.minRTTAt.Store(now)
	}
	c.lastRTT.Store(rttMs)

	if btl := c.btlbw.Load(); btl > 0 {
		c.applyInflightLimit(rateToInflight(btl, c.minRTT.Load()))
	}
}

func (c *BBRv2Controller) maybeUpdate() {
	now := nowMs()

	last := c.lastProc.Load()
	// The first large RLDPv2 flight can finish before a regular sample.
	// Wait at least half a window and two measured RTTs. Later samples
	// and senders without enough feedback keep the normal cadence.
	const firstFlightBytes = 64 << 10
	early := now-last < c.opts.MinSampleMs
	if early {
		if !c.fastStart || now-last < c.opts.MinSampleMs/2 ||
			c.lastSampleTot.Load() != 0 || c.minRTTProvisional.Load() ||
			now-last < 2*c.minRTT.Load() {
			return
		}
		// Let the regular window handle sparse or lossy feedback.
		total, received := c._total.Load(), c._recv.Load()
		if received < firstFlightBytes || total-received > total/50 {
			return
		}
	}
	if !c.lastProc.CompareAndSwap(last, now) {
		return
	}

	prevAckTs := c.lastAckTs.Swap(now)
	elapsedMs := now - prevAckTs
	if elapsedMs < max64(10, c.opts.MinSampleMs/2) {
		return
	}

	total := c._total.Swap(0)
	acked := c._recv.Swap(0)
	c._samples.Store(0)
	if total <= 0 {
		return
	}

	lost := total - acked
	if lost < 0 {
		lost = 0
	}

	c.lastSampleTot.Store(total)
	c.lastSampleLos.Store(lost)

	const minAckBytesForLoss = 2 * 1500 // min ~2 MSS confirmed
	if total >= minAckBytesForLoss {
		c.lossTotal.Add(total)
		c.lossLost.Add(lost)
	}

	var ackRate int64
	if acked > 0 {
		ackRate = int64(float64(acked) * 1000.0 / float64(elapsedMs))
		c.deliveryRate.Store(ackRate)

		const minAckForRateUpdate = 128 * 1024
		// Fast peers keep the short sampling path. Smaller ACK windows are averaged
		// long enough to update slower peers without amplifying ACK compression.
		if early {
			// Bound the effect of a compressed initial ACK train.
			if acked >= firstFlightBytes && lost <= total/50 {
				c.updateBtlBw(min(ackRate, 2*c.btlbw.Load()), now)
			}
			c.rateAckTs.Store(now)
		} else if acked >= minAckForRateUpdate {
			c.rateAcked.Store(0)
			c.rateAckTs.Store(now)
			c.updateBtlBw(ackRate, now)
		} else {
			rateAcked := c.rateAcked.Add(acked)
			rateElapsedMs := now - c.rateAckTs.Load()
			if rateElapsedMs >= 250 {
				rate := int64(float64(rateAcked) * 1000.0 / float64(rateElapsedMs))
				c.rateAcked.Store(0)
				c.rateAckTs.Store(now)
				c.updateBtlBw(rate, now)
			}
		}
	} else {
		c.deliveryRate.Store(0)
	}

	c.checkProbeRTT(now, acked)
	// A per-part delivery interval excludes the quiet time between
	// sequential requests. It can raise the estimate but cannot by
	// itself declare a plateau or override loss and ProbeRTT controls.
	if rate := c.partRate.Swap(0); rate > 0 && lost <= total/50 && c.state.Load() != 3 {
		rate = min(rate, 2*c.btlbw.Load())
		if c.opts.MaxRate > 0 {
			rate = min(rate, c.opts.MaxRate)
		}
		if rate > c.btlbw.Load() {
			c.btlbw.Store(rate)
		}
		if c.state.Load() == 0 {
			hi := rateToInflight(min(2*rate, 2*c.pacingRate.Load()), max(c.minRTT.Load(), 1))
			if hi > c.hiInflight.Load() {
				c.hiInflight.Store(hi)
			}
		}
	}
	lossRate := c.updateModelAndRate(now)

	if BBRLogger != nil && now-c.dbgLast.Load() >= 1000 {
		c.dbgLast.Store(now)

		lossPct := fmt.Sprintf("%.2f%%", lossRate*100.0)

		BBRLogger("[BBR] ",
			c.opts.Name, " win elapsed=", elapsedMs, "ms acked="+humanBytes(acked)+" total="+humanBytes(total)+" loss=", lossPct,
			"state=", c.state.Load(), "appLimited=", c.appLimited.Load(), "ackRate="+humanBps(ackRate)+" pacing="+humanBps(c.pacingRate.Load())+
				" btlbw="+humanBps(c.btlbw.Load())+" minRTT=", c.minRTT.Load(), "ms",
		)
	}
}

func (c *BBRv2Controller) resetForNewFlow(now int64) {
	c.state.Store(0)
	c.cycleStamp.Store(now)
	c.cycleIndex.Store(0)
	c.fullBW.Store(0)
	c.fullBWCount.Store(0)
	c.lossTotal.Store(0)
	c.lossLost.Store(0)
	// A partial pre-idle sample must not be timed against the new flight.
	c.lastProc.Store(now)
	c._total.Store(0)
	c._recv.Store(0)
	c._samples.Store(0)
	c.partRate.Store(0)
	// The next ACK refreshes the feedback timestamp, but it cannot
	// validate the delivery rate measured before the idle period.
	c.deliveryRate.Store(0)
	c.rateAcked.Store(0)
	c.rateAckTs.Store(now)
	c.minRTTProvisional.Store(true)
	model := rateToInflight(max64(c.btlbw.Load(), c.pacingRate.Load()), max64(c.minRTT.Load(), 1))
	if model <= 0 {
		model = rateToInflight(c.opts.MinRate, max64(c.minRTT.Load(), 1))
	}
	c.applyInflightLimit(model)
	c.hiInflight.Store(max64(model+model/4, 2*1500))
	c.lastAckTs.Store(now)
	c.appLimited.Store(false)
	c.primeTokenBucketForRate(now, c.pacingRate.Load())
}

func (c *BBRv2Controller) primeTokenBucketForRate(now int64, rate int64) {
	if rate <= 0 {
		rate = c.opts.MinRate
	}
	rtt := max64(c.minRTT.Load(), 1)
	bdp := rateToInflight(rate, rtt)
	target := bdp
	if cur := c.inflight.Load(); cur > target {
		target = cur
	}
	c.applyInflightLimit(target)
	c.limiter.AddTokens(min64(bdp, target))
}

func humanBps(bps int64) string {
	if bps <= 0 {
		return "0 B/s (0 Mbit/s)"
	}
	miBps := float64(bps) / (1024.0 * 1024.0)
	mbps := float64(bps*8) / 1e6
	return fmt.Sprintf("%.2f MB/s (%.2f Mbit/s)", miBps, mbps)
}

func humanBytes(n int64) string {
	const (
		KiB = 1024
		MiB = 1024 * KiB
		GiB = 1024 * MiB
	)
	switch {
	case n >= GiB:
		return fmt.Sprintf("%.2f GB", float64(n)/float64(GiB))
	case n >= MiB:
		return fmt.Sprintf("%.2f MB", float64(n)/float64(MiB))
	case n >= KiB:
		return fmt.Sprintf("%.2f KB", float64(n)/float64(KiB))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func (c *BBRv2Controller) updateBtlBw(sample int64, now int64) {
	if sample <= 0 {
		return
	}

	// the flag marks the current state, the grace window covers acks for data sent right after it was set
	appLimited := c.appLimited.Load() || now < c.appLimitedUntil.Load()

	// A delivery sample is still a lower bound on the path capacity
	// during short gaps between requests. It cannot indicate a plateau.
	cur := c.btlbw.Load()
	if sample > cur {
		c.btlbw.Store(sample)
	}
	if appLimited {
		// Do not age the max or bank decay during gaps between requests.
		c.lastBtlBwDecay.Store(now)
		return
	}

	if cur > 0 {
		if float64(sample) < float64(cur)*1.25 {
			if c.fullBWCount.Add(1) >= 3 && c.fullBW.Load() == 0 {
				c.fullBW.Store(cur)
			}
		} else {
			c.fullBWCount.Store(0)
			c.fullBW.Store(0)
		}
	}

	// Soft decay of an overly old max (emulates a time window)
	// Every BtlBwWindowSec seconds decrease by 10% if no larger samples arrived
	winMs := int64(c.opts.BtlBwWindowSec * 1000)
	lastDecay := c.lastBtlBwDecay.Load()
	if lastDecay == 0 {
		lastDecay = now
	}
	if lastDecay+winMs < now && c.lastBtlBwDecay.CompareAndSwap(lastDecay, now) {
		decayed := int64(float64(c.btlbw.Load()) * 0.9)
		if decayed < c.opts.MinRate {
			decayed = c.opts.MinRate
		}
		c.btlbw.Store(decayed)
	}
}

func (c *BBRv2Controller) InflightAllowance(currentBytes int64) int64 {
	if currentBytes <= 0 {
		currentBytes = 0
	}

	hi := c.hiInflight.Load()
	if hi <= 0 {
		hi = c.inflight.Load()
	}
	if hi <= 0 {
		minRtt := c.minRTT.Load()
		if minRtt <= 0 {
			minRtt = c.opts.DefaultRTTMs
		}
		pacing := c.pacingRate.Load()
		if pacing <= 0 {
			pacing = c.opts.MinRate
		}
		hi = rateToInflight(pacing, minRtt)
	}

	allowance := hi - currentBytes
	if allowance <= 0 {
		return 0
	}
	return allowance
}

func (c *BBRv2Controller) CurrentMinRTT() int64 {
	if !c.minRTTProvisional.Load() {
		return c.minRTT.Load()
	}
	return -1
}

func (c *BBRv2Controller) CurrentRTT() int64 {
	return c.lastRTT.Load()
}

func (c *BBRv2Controller) checkProbeRTT(now int64, ackedBytes int64) {
	if c.state.Load() != 3 && (now-c.minRTTAt.Load() > c.opts.MinRTTExpiryMs || c.minRTTProvisional.Load()) &&
		!c.appLimited.Load() && ackedBytes > 0 {

		c.state.Store(3)
		c.cycleStamp.Store(now)
	}

	if c.state.Load() == 3 && now-c.cycleStamp.Load() >= c.opts.ProbeRTTDurationMs {
		c.state.Store(2)
		c.cycleStamp.Store(now)
		c.cycleIndex.Store(0)
	}
}

func (c *BBRv2Controller) updateModelAndRate(now int64) float64 {
	state := c.state.Load()
	bw := c.btlbw.Load()
	if bw <= 0 {
		bw = c.opts.MinRate
	}

	// Update inflight target = bw * minRTT
	inflight := rateToInflight(bw, c.minRTT.Load())
	if inflight <= 0 {
		inflight = 2 * 1500 // at least two MSS-equivalents
	}
	c.applyInflightLimit(inflight)

	// Losses in the last window → decide whether to lower inflight_hi
	var lossRate float64
	lt := c.lossTotal.Swap(0)
	ll := c.lossLost.Swap(0)
	if lt > 0 {
		lossRate = float64(ll) / float64(lt)
	}

	c.lastLossRate.Store(math.Float64bits(lossRate))

	// BBRv2: if loss is high — tighten the upper bound inflight_hi BELOW the model
	hi := c.hiInflight.Load()
	if hi == 0 {
		hi = inflight
	}
	if lossRate >= c.opts.HighLoss {
		// multiplicative decrease like BBRv2
		newHi := int64(float64(hi) * c.opts.Beta)
		// allow going below the model to drain the queue, but keep a sane floor
		floor := max64(2*1500, inflight/2) // >=2*MSS and not below ~0.5*model
		if newHi < floor {
			newHi = floor
		}
		c.hiInflight.Store(newHi)
	} else {
		step := inflight / 16
		if lossRate < c.opts.HighLoss/2 {
			if step < inflight/6 {
				step = inflight / 6
			}
		} else {
			if step < 1500 {
				step = 1500
			}
		}
		relax := hi + step
		if relax > inflight*4 {
			relax = inflight * 4
		}
		c.hiInflight.Store(relax)
	}

	// Choose pacing_gain by state
	var pacingGain = 1.0
	switch state {
	case 0: // Startup
		pacingGain = 2.885 // classic BBR startup
		// Transition to Drain once "full bandwidth" is reached
		if c.fullBW.Load() > 0 {
			c.state.Store(1)
			c.cycleStamp.Store(now)
		}
	case 1: // Drain
		pacingGain = 1.0 / 2.885
		// Finish drain relatively quickly
		if now-c.cycleStamp.Load() >= 200 {
			c.state.Store(2) // ProbeBW
			c.cycleStamp.Store(now)
			c.cycleIndex.Store(0)
		}
	case 2: // ProbeBW
		// Moderate BBRv2 gain cycle: {1.25, 0.75, 1,1,1,1,1,1}
		gains := [...]float64{1.25, 0.75, 1, 1, 1, 1, 1, 1}
		idx := int(c.cycleIndex.Load())
		if idx < 0 || idx >= len(gains) {
			idx = 0
			c.cycleIndex.Store(0)
		}
		pacingGain = gains[idx]
		// Advance the cycle
		if now-c.cycleStamp.Load() >= c.opts.ProbeBwCycleMs {
			c.cycleStamp.Store(now)
			c.cycleIndex.Store(int32((idx + 1) % len(gains)))
		}
	case 3: // ProbeRTT
		pacingGain = 0.5 // send less to probe RTT
	}

	// Map inflight_hi into a rate cap (upper bound)
	// targetRate = min(bw * pacingGain, hiInflight / minRTT)
	targetByGain := float64(bw) * pacingGain
	minRtt := max64(c.minRTT.Load(), 1)
	hiBytesPerSec := float64(c.hiInflight.Load()) * 1000.0 / float64(minRtt)
	target := min64(int64(targetByGain), int64(hiBytesPerSec))

	prev := c.pacingRate.Load()

	if lossRate >= c.opts.HighLoss {
		lossCap := int64(float64(prev) * c.opts.Beta)
		if lossCap < c.opts.MinRate {
			lossCap = c.opts.MinRate
		}
		if target > lossCap {
			target = lossCap
		}
	}

	// Lower/upper bounds
	if target < c.opts.MinRate {
		target = c.opts.MinRate
	}
	if c.opts.MaxRate > 0 && target > c.opts.MaxRate {
		target = c.opts.MaxRate
	}

	// Smoothing: limit step changes up/down (except during Startup/ProbeRTT)
	maxUp := int64(float64(prev) * 1.5)
	maxDown := int64(float64(prev) * 0.7)
	if state != 0 && state != 3 { // don't limit in Startup/ProbeRTT
		if target > maxUp {
			target = maxUp
		}
		if target < maxDown {
			target = maxDown
		}
	}

	if target <= 0 {
		target = c.opts.MinRate
	}

	if target != prev {
		c.pacingRate.Store(target)
		c.limiter.SetRate(target)
		if target > int64(float64(prev)*1.2) {
			c.primeTokenBucketForRate(now, target)
		}
	}
	return lossRate
}

func (c *BBRv2Controller) LastLossSample() (total, lost int64, rate float64) {
	total = c.lastSampleTot.Load()
	lost = c.lastSampleLos.Load()
	rate = math.Float64frombits(c.lastLossRate.Load())
	return
}

func rateToInflight(rateBytesPerSec int64, rttMs int64) int64 {
	if rateBytesPerSec <= 0 {
		return 0
	}
	if rttMs <= 0 {
		rttMs = 1
	}
	return int64(float64(rateBytesPerSec) * float64(rttMs) / 1000.0)
}

func nowMs() int64 { return time.Now().UnixMilli() }

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
