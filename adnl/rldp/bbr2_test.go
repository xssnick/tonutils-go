package rldp

import (
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout: %s", msg)
}

func newBBR(t *testing.T, initRate int64, opts BBRv2Options) (*BBRv2Controller, *TokenBucket) {
	t.Helper()
	tb := NewTokenBucket(initRate, "test-peer")
	return NewBBRv2Controller(tb, opts), tb
}

func observeBBRWindow(bbr *BBRv2Controller, total, acked, elapsedMs int64) {
	now := time.Now().UnixMilli()
	bbr.lastProc.Store(now - elapsedMs)
	bbr.lastAckTs.Store(now - elapsedMs)
	bbr.rateAckTs.Add(-elapsedMs)
	bbr.ObserveDelta(total, acked)
}

func TestBBR_InitialRateCanExceedMinRate(t *testing.T) {
	opts := BBRv2Options{
		MinRate:      256 << 10,
		InitialRate:  1 << 20,
		DefaultRTTMs: 50,
		MinSampleMs:  10,
		HighLoss:     0.08,
		Beta:         0.85,
	}
	tb := NewTokenBucket(opts.InitialRate, "test-peer")
	bbr := NewBBRv2Controller(tb, opts)

	if got := bbr.pacingRate.Load(); got != opts.InitialRate {
		t.Fatalf("unexpected initial pacing rate: got=%d want=%d", got, opts.InitialRate)
	}

	if got := tb.GetRate(); got != opts.InitialRate {
		t.Fatalf("unexpected token bucket rate: got=%d want=%d", got, opts.InitialRate)
	}
}

func TestBBR_HighLossCanDropBelowInitialRate(t *testing.T) {
	opts := BBRv2Options{
		MinRate:      256 << 10,
		InitialRate:  1 << 20,
		DefaultRTTMs: 50,
		MinSampleMs:  10,
		HighLoss:     0.08,
		Beta:         0.85,
	}
	bbr, _ := newBBR(t, opts.InitialRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)

	for i := 0; i < 8; i++ {
		bbr.ObserveDelta(200_000, 100_000)
		time.Sleep(12 * time.Millisecond)
	}

	got := bbr.pacingRate.Load()
	if got >= opts.InitialRate {
		t.Fatalf("expected high loss to lower rate below initial: got=%d initial=%d", got, opts.InitialRate)
	}
	if got < opts.MinRate {
		t.Fatalf("rate fell below MinRate: got=%d min=%d", got, opts.MinRate)
	}
}

func TestBBR_StartupIncreasesRate(t *testing.T) {
	opts := BBRv2Options{
		MinRate:            20_000,
		MaxRate:            0,
		DefaultRTTMs:       20,
		MinSampleMs:        10,
		BtlBwWindowSec:     2,
		ProbeBwCycleMs:     50,
		ProbeRTTDurationMs: 40,
		MinRTTExpiryMs:     5_000,
		HighLoss:           0.05,
		Beta:               0.85,
	}
	bbr, tb := newBBR(t, opts.MinRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)

	for i := 0; i < 60; i++ {
		bbr.ObserveDelta(200_000, 200_000)
		time.Sleep(12 * time.Millisecond)
	}

	waitUntil(t, 2*time.Second, func() bool {
		return bbr.pacingRate.Load() > opts.MinRate
	}, "pacingRate should increase in Startup")

	if tb.GetRate() != bbr.pacingRate.Load() {
		t.Fatalf("limiter rate mismatch: tb=%d bbr=%d", tb.GetRate(), bbr.pacingRate.Load())
	}
}

func TestBBR_SmallAckWindowsUseLongRateSample(t *testing.T) {
	opts := BBRv2Options{
		MinRate:        256 << 10,
		InitialRate:    1 << 20,
		DefaultRTTMs:   10,
		MinSampleMs:    50,
		MinRTTExpiryMs: 10_000,
		HighLoss:       0.2,
		Beta:           0.85,
	}
	bbr, _ := newBBR(t, opts.InitialRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)

	const ackedPerWindow = 75 << 10
	for i := 0; i < 4; i++ {
		observeBBRWindow(bbr, ackedPerWindow, ackedPerWindow, 50)
	}
	if got := bbr.btlbw.Load(); got != opts.InitialRate {
		t.Fatalf("small ACK windows updated bandwidth before 250 ms: got=%d want=%d", got, opts.InitialRate)
	}

	observeBBRWindow(bbr, ackedPerWindow, ackedPerWindow, 50)
	if got := bbr.btlbw.Load(); got <= opts.InitialRate {
		t.Fatalf("accumulated ACK window did not update bandwidth: got=%d initial=%d", got, opts.InitialRate)
	}

	for i := 0; i < 15; i++ {
		observeBBRWindow(bbr, ackedPerWindow, ackedPerWindow, 50)
	}
	if state := bbr.state.Load(); state == 0 {
		t.Fatal("small ACK windows left controller stuck in Startup")
	}
}

func TestBBR_LargeAckWindowKeepsFastRateSample(t *testing.T) {
	opts := BBRv2Options{
		MinRate:        256 << 10,
		InitialRate:    1 << 20,
		DefaultRTTMs:   10,
		MinSampleMs:    50,
		MinRTTExpiryMs: 10_000,
		HighLoss:       0.2,
		Beta:           0.85,
	}
	bbr, _ := newBBR(t, opts.InitialRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)
	bbr.rateAcked.Store(64 << 10)

	const acked = 256 << 10
	observeBBRWindow(bbr, acked, acked, 50)

	if got := bbr.btlbw.Load(); got < 4<<20 {
		t.Fatalf("large ACK window did not update bandwidth immediately: got=%d", got)
	}
	if got := bbr.rateAcked.Load(); got != 0 {
		t.Fatalf("large ACK window did not clear the long sample: got=%d", got)
	}
}

func TestBBR_ResetForNewFlowClearsRateSample(t *testing.T) {
	bbr, _ := newBBR(t, 1<<20, BBRv2Options{
		MinRate:      256 << 10,
		InitialRate:  1 << 20,
		DefaultRTTMs: 10,
	})
	bbr.rateAcked.Store(64 << 10)
	bbr.rateAckTs.Store(nowMs() - 100)

	now := nowMs()
	bbr.resetForNewFlow(now)

	if got := bbr.rateAcked.Load(); got != 0 {
		t.Fatalf("rate sample bytes were not reset: got=%d", got)
	}
	if got := bbr.rateAckTs.Load(); got != now {
		t.Fatalf("rate sample timestamp was not reset: got=%d want=%d", got, now)
	}
}

func TestBBR_HighLossReducesRate(t *testing.T) {
	opts := BBRv2Options{
		MinRate:            50_000,
		DefaultRTTMs:       25,
		MinSampleMs:        10,
		BtlBwWindowSec:     2,
		ProbeBwCycleMs:     50,
		ProbeRTTDurationMs: 50,
		MinRTTExpiryMs:     5_000,
		HighLoss:           0.05,
		Beta:               0.85,
	}
	bbr, _ := newBBR(t, opts.MinRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)

	for i := 0; i < 12; i++ {
		bbr.ObserveDelta(400_000, 400_000)
		time.Sleep(12 * time.Millisecond)
	}
	r1 := bbr.pacingRate.Load()

	for i := 0; i < 8; i++ {
		bbr.ObserveDelta(300_000, 180_000)
		time.Sleep(12 * time.Millisecond)
	}
	r2 := bbr.pacingRate.Load()
	if r2 >= r1 {
		t.Fatalf("expected rate drop on high loss: before=%d after=%d", r1, r2)
	}
}

func TestBBR_ProbeRTT_EnterAndExit(t *testing.T) {
	opts := BBRv2Options{
		MinRate:            30_000,
		DefaultRTTMs:       10,
		MinSampleMs:        10,
		BtlBwWindowSec:     2,
		ProbeBwCycleMs:     40,
		ProbeRTTDurationMs: 30,
		MinRTTExpiryMs:     60,
		HighLoss:           0.1,
		Beta:               0.9,
	}
	bbr, _ := newBBR(t, opts.MinRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)

	// немного трафика
	for i := 0; i < 5; i++ {
		bbr.ObserveDelta(200_000, 200_000)
		time.Sleep(12 * time.Millisecond)
	}

	time.Sleep(70 * time.Millisecond)
	for i := 0; i < 10 && bbr.state.Load() != 3; i++ {
		bbr.ObserveDelta(150_000, 150_000)
		time.Sleep(12 * time.Millisecond)
	}
	if bbr.state.Load() != 3 {
		t.Fatalf("should enter ProbeRTT")
	}

	for i := 0; i < 20 && bbr.state.Load() != 2; i++ {
		bbr.ObserveDelta(150_000, 150_000)
		time.Sleep(12 * time.Millisecond)
	}
	if bbr.state.Load() != 2 {
		t.Fatalf("should exit to ProbeBW")
	}
}

func TestBBR_RespectsMinMaxRate(t *testing.T) {
	opts := BBRv2Options{
		MinRate:            10_000,
		MaxRate:            15_000,
		DefaultRTTMs:       10,
		MinSampleMs:        10,
		ProbeBwCycleMs:     40,
		ProbeRTTDurationMs: 40,
		MinRTTExpiryMs:     5_000,
		HighLoss:           0.05,
		Beta:               0.85,
	}
	bbr, _ := newBBR(t, opts.MinRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)

	for i := 0; i < 25; i++ {
		bbr.ObserveDelta(1_000_000, 1_000_000)
		time.Sleep(12 * time.Millisecond)
	}
	if got := bbr.pacingRate.Load(); got > opts.MaxRate {
		t.Fatalf("rate exceeded MaxRate: got=%d max=%d", got, opts.MaxRate)
	}

	for i := 0; i < 5; i++ {
		bbr.ObserveDelta(700_000, 140_000) // 80% loss
		time.Sleep(12 * time.Millisecond)
	}
	if got := bbr.pacingRate.Load(); got < opts.MinRate {
		t.Fatalf("rate fell below MinRate: got=%d min=%d", got, opts.MinRate)
	}
}

func TestBBR_SmoothingBounds(t *testing.T) {
	opts := BBRv2Options{
		MinRate:            80_000,
		DefaultRTTMs:       20,
		MinSampleMs:        10,
		BtlBwWindowSec:     2,
		ProbeBwCycleMs:     50,
		ProbeRTTDurationMs: 50,
		MinRTTExpiryMs:     5_000,
		HighLoss:           0.05,
		Beta:               0.85,
	}
	bbr, _ := newBBR(t, opts.MinRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)

	for i := 0; i < 50 && bbr.state.Load() != 2; i++ {
		bbr.ObserveDelta(500_000, 500_000)
		time.Sleep(12 * time.Millisecond)
	}
	if s := bbr.state.Load(); s != 2 {
		t.Fatalf("expected ProbeBW state after warmup, got %d", s)
	}
	prev := bbr.pacingRate.Load()

	bbr.ObserveDelta(10_000_000, 10_000_000)
	time.Sleep(14 * time.Millisecond)
	if s := bbr.state.Load(); s != 2 {
		t.Fatalf("expected ProbeBW during smoothing check, got %d", s)
	}
	now := bbr.pacingRate.Load()
	if now > int64(float64(prev)*1.55) {
		t.Fatalf("up-smoothing failed: prev=%d now=%d", prev, now)
	}

	bbr.ObserveDelta(1_300_000, 130_000) // 90% loss
	time.Sleep(14 * time.Millisecond)
	after := bbr.pacingRate.Load()
	if after < int64(float64(now)*0.65) {
		t.Fatalf("down-smoothing failed: now=%d after=%d", now, after)
	}
}

func TestBBR_BtlBwDecay(t *testing.T) {
	opts := BBRv2Options{
		MinRate:            10_000,
		DefaultRTTMs:       20,
		MinSampleMs:        10,
		BtlBwWindowSec:     1,
		ProbeBwCycleMs:     100,
		ProbeRTTDurationMs: 100,
		MinRTTExpiryMs:     10_000,
		HighLoss:           0.2,
		Beta:               0.85,
	}
	bbr, _ := newBBR(t, opts.MinRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)

	for i := 0; i < 6; i++ {
		bbr.ObserveDelta(200_000, 200_000)
		time.Sleep(12 * time.Millisecond)
	}
	peak := bbr.btlbw.Load()
	if peak <= opts.MinRate {
		t.Fatalf("unexpected peak btlbw: %d", peak)
	}

	winMs := int64(opts.BtlBwWindowSec * 1000)
	bbr.lastBtlBwDecay.Store(time.Now().UnixMilli() - winMs - 10)
	bbr.ObserveDelta(200_000, 200_000)
	time.Sleep(12 * time.Millisecond)

	decayed := bbr.btlbw.Load()
	if !(decayed < peak && decayed >= opts.MinRate) {
		t.Fatalf("expected btlbw decay: before=%d after=%d (min=%d)", peak, decayed, opts.MinRate)
	}
}

func TestBBR_LossSampleTracked(t *testing.T) {
	opts := BBRv2Options{
		MinRate:            60_000,
		DefaultRTTMs:       20,
		MinSampleMs:        10,
		BtlBwWindowSec:     2,
		ProbeBwCycleMs:     40,
		ProbeRTTDurationMs: 40,
		MinRTTExpiryMs:     5_000,
		HighLoss:           0.05,
		Beta:               0.85,
	}
	bbr, _ := newBBR(t, opts.MinRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)

	time.Sleep(12 * time.Millisecond)
	bbr.ObserveDelta(400_000, 200_000)

	total, lost, rate := bbr.LastLossSample()
	if total <= 0 || lost <= 0 {
		t.Fatalf("expected non-zero loss sample, got total=%d lost=%d", total, lost)
	}

	expected := float64(lost) / float64(total)
	if math.Abs(rate-expected) > 1e-3 {
		t.Fatalf("loss rate mismatch: want %.4f got %.4f (total=%d lost=%d)", expected, rate, total, lost)
	}

	stats := bbr.stats()
	if !stats.RTTObserved || stats.LatestRTT != time.Duration(opts.DefaultRTTMs)*time.Millisecond {
		t.Fatalf("unexpected RTT stats: %+v", stats)
	}
	if stats.DeliveryRateBytesPerSecond <= 0 || stats.LossSampleBytes != total || stats.LossSampleLostBytes != lost {
		t.Fatalf("unexpected congestion stats: %+v", stats)
	}
	if math.Abs(stats.LossRatio-rate) > 1e-3 {
		t.Fatalf("stats loss rate mismatch: want %.4f got %.4f", rate, stats.LossRatio)
	}
}

func TestBBR_IgnoresNonPositiveRTT(t *testing.T) {
	bbr, _ := newBBR(t, 60_000, BBRv2Options{MinRate: 60_000})

	bbr.ObserveRTT(0)
	bbr.ObserveRTT(-1)
	if stats := bbr.stats(); stats.RTTObserved || stats.LatestRTT != 0 || stats.MinRTT != 0 {
		t.Fatalf("unexpected RTT stats: %+v", stats)
	}
}

func TestBBR_InflightAllowance(t *testing.T) {
	opts := BBRv2Options{
		MinRate:      40_000,
		DefaultRTTMs: 20,
		MinSampleMs:  10,
	}
	bbr, _ := newBBR(t, opts.MinRate, opts)

	bbr.hiInflight.Store(60_000)
	if got := bbr.InflightAllowance(30_000); got != 30_000 {
		t.Fatalf("unexpected allowance: %d", got)
	}

	if got := bbr.InflightAllowance(80_000); got != 0 {
		t.Fatalf("allowance should clamp at zero, got %d", got)
	}

	bbr.hiInflight.Store(0)
	bbr.inflight.Store(45_000)
	if got := bbr.InflightAllowance(5_000); got != 40_000 {
		t.Fatalf("fallback allowance mismatch: %d", got)
	}
}

func appLimitedOpts() BBRv2Options {
	return BBRv2Options{
		MinRate:            256 << 10,
		InitialRate:        8 << 20,
		DefaultRTTMs:       50,
		MinSampleMs:        10,
		BtlBwWindowSec:     10,
		ProbeBwCycleMs:     200,
		ProbeRTTDurationMs: 150,
		MinRTTExpiryMs:     10_000,
		HighLoss:           0.05,
		Beta:               0.85,
	}
}

func TestBBR_AppLimitedDoesNotDecayBtlBw(t *testing.T) {
	opts := appLimitedOpts()
	winMs := int64(opts.BtlBwWindowSec * 1000)
	const learned = 20 << 20

	// peer keeps asking for small chunks: every sample sits far below the learned bandwidth
	agedOverWindows := func(appLimited bool) int64 {
		bbr, _ := newBBR(t, opts.InitialRate, opts)
		bbr.ObserveRTT(opts.DefaultRTTMs)
		bbr.btlbw.Store(learned)
		bbr.SetAppLimited(appLimited)

		now := nowMs()
		for i := 0; i < 20; i++ {
			now += winMs + 1
			bbr.lastBtlBwDecay.Store(now - winMs - 1)
			bbr.updateBtlBw(64<<10, now)
		}

		return bbr.btlbw.Load()
	}

	if aged := agedOverWindows(false); aged >= learned {
		t.Fatalf("expected idle windows to age btlbw: got=%d learned=%d", aged, int64(learned))
	}

	if held := agedOverWindows(true); held != learned {
		t.Fatalf("app-limited windows must not age btlbw: got=%d want=%d", held, int64(learned))
	}
}

func TestBBR_AppLimitedDoesNotBankDecay(t *testing.T) {
	opts := appLimitedOpts()
	winMs := int64(opts.BtlBwWindowSec * 1000)
	const learned = 20 << 20

	bbr, _ := newBBR(t, opts.InitialRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)
	bbr.btlbw.Store(learned)

	now := nowMs()
	bbr.lastBtlBwDecay.Store(now)
	bbr.SetAppLimited(true)
	for i := 0; i < 5; i++ {
		now += winMs
		bbr.updateBtlBw(64<<10, now)
	}

	// the peer starts asking again: a decay window must not have piled up while it was quiet
	bbr.SetAppLimited(false)
	now += 10
	bbr.updateBtlBw(64<<10, now)

	if got := bbr.btlbw.Load(); got != learned {
		t.Fatalf("decay fired right after an app-limited stretch: got=%d want=%d", got, int64(learned))
	}
}

func TestBBR_AcksRightAfterAppLimitedStayAppLimited(t *testing.T) {
	opts := appLimitedOpts()
	winMs := int64(opts.BtlBwWindowSec * 1000)
	const learned = 20 << 20

	bbr, _ := newBBR(t, opts.InitialRate, opts)
	bbr.ObserveRTT(opts.DefaultRTTMs)
	bbr.btlbw.Store(learned)
	bbr.SetAppLimited(true)

	// the peer asks again: the flag drops before anything is acked, but those acks still measure the request size
	bbr.OnNewSendBurst()
	if bbr.appLimited.Load() {
		t.Fatal("OnNewSendBurst must clear the flag")
	}

	now := nowMs()
	bbr.lastBtlBwDecay.Store(now - winMs - 1)
	bbr.updateBtlBw(64<<10, now)

	if got := bbr.btlbw.Load(); got != learned {
		t.Fatalf("ack right after an app-limited stretch aged btlbw: got=%d want=%d", got, int64(learned))
	}

	// past the grace window the same sample is a real measurement again
	later := now + 2*opts.DefaultRTTMs + 1
	bbr.lastBtlBwDecay.Store(later - winMs - 1)
	bbr.updateBtlBw(64<<10, later)

	if got := bbr.btlbw.Load(); got >= learned {
		t.Fatalf("sample past the grace window must age btlbw: got=%d", got)
	}
}

func approxI64(a, b, tol int64) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return d <= tol
}

func TestSendClock_OnSendAndSentAt(t *testing.T) {
	sc := NewSendClock(1024) // power of two
	seq := uint32(42)

	now := time.Now().UnixMilli()
	sc.OnSend(seq, now)

	got, ok := sc.SentAt(seq)
	if !ok {
		t.Fatalf("SentAt(%d) ok=false, want true", seq)
	}
	// допускаем небольшую разницу (квант времени)
	if !approxI64(got, now, 3) {
		t.Fatalf("SentAt ms mismatch: got=%d want~=%d", got, now)
	}
}

func TestSendClock_CollisionOverwritesOld(t *testing.T) {
	sc := NewSendClock(8) // mask=7
	base := time.Now().UnixMilli()

	seq1 := uint32(10) // 10 & 7 = 2
	seq2 := uint32(18) // 18 & 7 = 2

	sc.OnSend(seq1, base+1)
	sc.OnSend(seq2, base+2)

	if _, ok := sc.SentAt(seq1); ok {
		t.Fatalf("expected collision overwrite for seq1=%d", seq1)
	}
	got2, ok2 := sc.SentAt(seq2)
	if !ok2 || got2 != base+2 {
		t.Fatalf("seq2 not found or bad ts: ok=%v got=%d want=%d", ok2, got2, base+2)
	}
}

func TestSendClock_RecentWindowVisibleAfterWrap(t *testing.T) {
	capPow2 := 16
	sc := NewSendClock(capPow2)
	start := time.Now().UnixMilli()

	for i := 0; i < 1000; i++ {
		sc.OnSend(uint32(i), start+int64(i))
	}
	for i := 1000 - capPow2; i < 1000; i++ {
		if _, ok := sc.SentAt(uint32(i)); !ok {
			t.Fatalf("recent seq=%d not found", i)
		}
	}
}

func TestSendClock_ConcurrentRaces(t *testing.T) {
	sc := NewSendClock(4096)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		base := time.Now().UnixMilli()
		for i := uint32(1); i < 50000; i++ {
			sc.OnSend(i, base+int64(i%5000))
		}
	}()

	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := uint32(1); i < 50000; i++ {
				sc.SentAt(i)
			}
		}()
	}

	wg.Wait()
}

func TestBBR_ActivityRestartsAfterIdle(t *testing.T) {
	for _, entry := range []string{"burst", "rtt", "delta"} {
		t.Run(entry, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bbr, tb := newBBR(t, 1<<20, BBRv2Options{MinRate: 32 << 10})
				bbr.ObserveRTT(20)
				bbr.state.Store(2)
				bbr.fullBW.Store(1 << 20)
				bbr.fullBWCount.Store(3)
				bbr.rateAcked.Store(64 << 10)
				_ = tb.ConsumeUpTo(1 << 20)
				time.Sleep(2 * time.Second)

				switch entry {
				case "burst":
					bbr.OnNewSendBurst()
				case "rtt":
					bbr.ObserveRTT(75)
				case "delta":
					bbr.ObserveDelta(1500, 1500)
				}

				if got := bbr.state.Load(); got != 0 {
					t.Fatalf("state after idle = %d, want Startup", got)
				}
				if bbr.fullBW.Load() != 0 || bbr.fullBWCount.Load() != 0 {
					t.Fatal("idle restart kept full-bandwidth detection")
				}
				if got := bbr.rateAcked.Load(); got != 0 {
					t.Fatalf("delivery-rate sample after idle = %d, want 0", got)
				}
				if got := tb.GetTokensLeft(); got <= 0 {
					t.Fatalf("idle restart did not prime packet pacing: bytes = %d", got)
				}

				// Confirmations observe RTT before their delivery sample.
				if entry != "rtt" {
					bbr.ObserveRTT(75)
				}
				bbr.ObserveDelta(1500, 1500)
				if got := bbr.minRTT.Load(); got != 75 {
					t.Fatalf("fresh flow min RTT = %d, want 75", got)
				}
			})
		})
	}
}

func TestBBR_RecentActivityDoesNotRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bbr, _ := newBBR(t, 1<<20, BBRv2Options{MinRate: 32 << 10, MinSampleMs: 1000})
		bbr.ObserveRTT(20)
		bbr.state.Store(2)
		bbr.fullBW.Store(1 << 20)
		bbr.fullBWCount.Store(3)
		bbr.rateAcked.Store(64 << 10)
		time.Sleep(100 * time.Millisecond)

		bbr.OnNewSendBurst()
		bbr.ObserveRTT(75)
		bbr.ObserveDelta(1500, 1500)
		if got := bbr.state.Load(); got != 2 {
			t.Fatalf("active flow state = %d, want ProbeBW", got)
		}
		if bbr.fullBW.Load() != 1<<20 || bbr.fullBWCount.Load() != 3 {
			t.Fatal("recent activity reset full-bandwidth detection")
		}
		if got := bbr.rateAcked.Load(); got != 64<<10 {
			t.Fatalf("active flow delivery sample = %d, want 64 KiB", got)
		}
		if got := bbr.minRTT.Load(); got != 20 {
			t.Fatalf("active flow min RTT = %d, want 20", got)
		}
	})
}

func TestBBRInitialFlight(t *testing.T) {
	for _, test := range []struct {
		name                       string
		rtt, elapsed, total, acked int64
		wantRate                   int64
	}{
		{"initial", 5, 25, 64 << 10, 64 << 10, 2 << 20},
		{"compressed", 5, 25, 256 << 10, 256 << 10, 2 << 20},
		{"short", 5, 24, 64 << 10, 64 << 10, 1 << 20},
		{"no-rtt", 0, 25, 64 << 10, 64 << 10, 1 << 20},
		{"long-rtt", 20, 25, 64 << 10, 64 << 10, 1 << 20},
		{"small", 5, 25, 63 << 10, 63 << 10, 1 << 20},
		{"loss", 5, 25, 96 << 10, 64 << 10, 1 << 20},
		{"moderate-loss", 5, 25, 70 << 10, 64 << 10, 1 << 20},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b, _ := newBBR(t, 1<<20, BBRv2Options{MinSampleMs: 50, HighLoss: 0.2})
				b.fastStart = true
				b.ObserveRTT(test.rtt)
				time.Sleep(time.Duration(test.elapsed) * time.Millisecond)
				b.ObserveDelta(test.total, test.acked)
				if got := b.btlbw.Load(); got != test.wantRate {
					t.Fatalf("first bandwidth %d, want %d", got, test.wantRate)
				}
				if test.wantRate == 1<<20 && b.pacingRate.Load() != 1<<20 {
					t.Fatal("insufficient feedback changed pacing early")
				}
				if test.wantRate > 1<<20 {
					if b.pacingRate.Load() <= 1<<20 {
						t.Fatal("initial feedback did not accelerate pacing")
					}
					time.Sleep(25 * time.Millisecond)
					b.ObserveDelta(256<<10, 256<<10)
					if got := b.btlbw.Load(); got != test.wantRate {
						t.Fatalf("second sample arrived early: %d", got)
					}
				}
			})
		})
	}
}

func TestBBRAppLimitedCanRaiseEstimate(t *testing.T) {
	c, _ := newBBR(t, 1<<20, appLimitedOpts())
	c.SetAppLimited(true)
	for i := range 5 {
		c.updateBtlBw(12<<20, nowMs()+int64(i))
	}
	if c.btlbw.Load() != 12<<20 || c.fullBWCount.Load() != 0 || c.fullBW.Load() != 0 {
		t.Fatal("app-limited samples should only raise the bandwidth estimate")
	}
}

func TestBBRIdleDiscardsPartialSample(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newBBR(t, 1<<20, BBRv2Options{MinSampleMs: 50})
		c.fastStart = true
		c.ObserveRTT(5)
		c.ObserveDelta(64<<10, 64<<10)
		time.Sleep(time.Second)
		c.OnNewSendBurst()
		c.ObserveRTT(5)
		time.Sleep(30 * time.Millisecond)
		c.ObserveDelta(1024, 1024)
		if c.btlbw.Load() != 1<<20 || c._recv.Load() != 1024 || c._total.Load() != 1024 {
			t.Fatal("the first post-idle window included old delivery feedback")
		}
	})
}
