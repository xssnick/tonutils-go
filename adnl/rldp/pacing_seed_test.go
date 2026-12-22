package rldp

import (
	"context"
	"math"
	"testing"
	"testing/synctest"
	"time"
)

type pacingHintPeer struct {
	MockADNL
	rate int64
}

func (p pacingHintPeer) RLDPInitialRateBytesPerSecond() int64 { return p.rate }

func TestPacingSeedDuringConstruction(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	peer := pacingHintPeer{MockADNL{closerCtx: ctx}, 4 * InitialRateBytesSec}
	legacy := NewClient(peer)
	v2 := NewClientV2(peer)
	defer legacy.Close()
	defer v2.Close()
	if legacy.rateLimit.GetRate() != InitialRateBytesSec || v2.rateLimit.GetRate() != peer.rate {
		t.Fatalf("initial rates v1=%d v2=%d", legacy.rateLimit.GetRate(), v2.rateLimit.GetRate())
	}
	if got, want := v2.rateLimit.GetTokensLeft(), legacy.rateLimit.GetTokensLeft(); got != want {
		t.Fatalf("larger starting burst: got %d, want %d", got, want)
	}
	if v2.rateCtrl.CurrentMinRTT() != -1 || v2.rateCtrl.deliveryRate.Load() != 0 || v2.rateCtrl.btlbw.Load() != peer.rate {
		t.Fatal("unexpected initial delivery or RTT model")
	}
}

func TestPacingSeedLimits(t *testing.T) {
	const start = 1 << 20
	for _, tc := range []struct{ hint, limit, want int64 }{
		{-1, 0, start}, {0, 0, start}, {start / 2, 0, start}, {3 * start, 0, 3 * start},
		{math.MaxInt64, 0, 8 * start}, {5 * start, 2 * start, 2 * start},
	} {
		c, b := newBBR(t, start, BBRv2Options{InitialRate: start, MaxRate: tc.limit, MinSampleMs: 50})
		c.seedPacing(tc.hint)
		if b.GetRate() != tc.want || c.pacingRate.Load() != tc.want || c.hiInflight.Load() != rateToInflight(tc.want, c.opts.DefaultRTTMs) {
			t.Fatalf("hint %+v: limiter %d, pacing %d, inflight %d", tc, b.GetRate(), c.pacingRate.Load(), c.hiInflight.Load())
		}
		c.ObserveRTT(20)
		observeBBRWindow(c, 256<<10, 128<<10, 100)
		if b.GetRate() >= tc.want {
			t.Fatalf("loss did not reduce seeded rate %d", tc.want)
		}
	}
}

func TestPacingSeedAfterIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := newBBR(t, 1<<20, BBRv2Options{})
		c.ObserveRTT(20)
		time.Sleep(50 * time.Millisecond)
		c.ObserveDelta(256<<10, 256<<10)
		if c.stats().DeliveryRateBytesPerSecond == 0 {
			t.Fatal("missing initial delivery sample")
		}
		time.Sleep(time.Second)
		c.OnNewSendBurst()
		c.ObserveRTT(20)
		c.ObserveDelta(1024, 1024)
		if c.stats().DeliveryRateBytesPerSecond != 0 {
			t.Fatal("a single ACK revived the pre-idle delivery sample")
		}
		time.Sleep(50 * time.Millisecond)
		c.ObserveDelta(128<<10, 128<<10)
		if c.stats().DeliveryRateBytesPerSecond == 0 {
			t.Fatal("missing fresh delivery sample")
		}
	})
}
