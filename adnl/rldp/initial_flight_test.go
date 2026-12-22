package rldp

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xssnick/tonutils-go/tl"
)

func TestInitialFlightLimit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		adjust func(*RLDP, *activeTransferPart)
		want   int
	}{
		{"clean", func(*RLDP, *activeTransferPart) {}, 96},
		{"probe bandwidth", func(r *RLDP, _ *activeTransferPart) { r.rateCtrl.state.Store(2) }, 96},
		{"large budget", func(r *RLDP, _ *activeTransferPart) { r.rateCtrl.pacingRate.Store(500 << 20) }, 128},
		{"slow", func(r *RLDP, _ *activeTransferPart) { r.rateCtrl.pacingRate.Store(1 << 20) }, 32},
		{"different symbol size", func(_ *RLDP, p *activeTransferPart) { p.fecSymbolSize = 1024 }, 72},
		{"inflight cap", func(r *RLDP, _ *activeTransferPart) { r.rateCtrl.hiInflight.Store(40 * 768) }, 40},
		{"only source", func(_ *RLDP, p *activeTransferPart) { p.fecSymbolsCount, p.fastSeqnoTill = 60, 62 }, 60},
		{"small transfer", func(_ *RLDP, p *activeTransferPart) { p.fecSymbolsCount, p.fastSeqnoTill = 1, 2 }, 2},
		{"other transfer", func(r *RLDP, _ *activeTransferPart) { r.activeTransfers["second"] = &activeTransfer{} }, 32},
		{"legacy", func(r *RLDP, _ *activeTransferPart) { r.useV2.Store(false) }, 32},
		{"no RTT", func(r *RLDP, _ *activeTransferPart) { r.rateCtrl.minRTTProvisional.Store(true) }, 32},
		{"no delivery", func(r *RLDP, _ *activeTransferPart) { r.rateCtrl.lastSampleTot.Store(0) }, 32},
		{"loss", func(r *RLDP, _ *activeTransferPart) { r.rateCtrl.lastSampleLos.Store(8192) }, 32},
		{"queueing", func(r *RLDP, _ *activeTransferPart) { r.rateCtrl.ObserveRTT(25) }, 32},
		{"drain", func(r *RLDP, _ *activeTransferPart) { r.rateCtrl.state.Store(1) }, 32},
		{"probe RTT", func(r *RLDP, _ *activeTransferPart) { r.rateCtrl.state.Store(3) }, 32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInertClient()
			r.useV2.Store(true)
			r.rateCtrl, r.rateLimit = newBBR(t, 96*768*1000, BBRv2Options{})
			r.rateCtrl.ObserveRTT(5)
			r.rateCtrl.lastSampleTot.Store(256 << 10)
			r.activeTransfers["first"] = &activeTransfer{}
			p := &activeTransferPart{fecSymbolsCount: 343, fastSeqnoTill: 354, fecSymbolSize: 768}
			tc.adjust(r, p)
			if got := r.initialFlightLimit(p, r.useV2.Load()); got != tc.want {
				t.Fatalf("limit = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestWarmInitialFlightUsesAvailableTokens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newInertClient()
		r.useV2.Store(true)
		r.rateCtrl, r.rateLimit = newBBR(t, 96*768*1000, BBRv2Options{})
		r.rateCtrl.ObserveRTT(5)
		time.Sleep(50 * time.Millisecond)
		r.rateCtrl.ObserveDelta(256<<10, 256<<10)

		data := make([]byte, 256<<10)
		tx := &activeTransfer{id: make([]byte, 32), timeoutAt: time.Now().Add(time.Second).UnixMilli(), data: data, totalSize: uint64(len(data))}
		if ok, err := tx.prepareNextPart(); err != nil || !ok {
			t.Fatalf("prepare part: ok=%v err=%v", ok, err)
		}
		r.activeTransfers[string(tx.id)] = tx
		p := tx.getCurrentPart()
		if r.initialFlightLimit(p, true) <= 48 {
			t.Fatal("did not expand after clean feedback")
		}
		r.rateLimit.SetCapacityBytes(int64(48 * p.fecSymbolSize))
		r.rateLimit.AddTokens(int64(48 * p.fecSymbolSize))
		var count uint32
		r.adnl = MockADNL{sendCustomMessage: func(_ context.Context, m tl.Serializable) error {
			if seq := m.(MessagePartV2).Seqno; seq != count {
				t.Fatalf("seq %d want %d", seq, count)
			}
			count++
			return nil
		}}
		if err := r.sendFastSymbols(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		if count != 48 || p.seqno != count || r.rateLimit.GetTokensLeft() != 0 || !p.recoveryReady.Load() {
			t.Fatalf("count %d, seq %d, remaining %d, recovery %v", count, p.seqno, r.rateLimit.GetTokensLeft(), p.recoveryReady.Load())
		}
		time.Sleep(2 * time.Second)
		r.rateCtrl.OnNewSendBurst()
		if got := r.initialFlightLimit(p, true); got != maxInitialFastSymbols {
			t.Fatalf("idle restart limit = %d", got)
		}
	})
}
