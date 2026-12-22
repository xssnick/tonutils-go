package rldp

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/xssnick/tonutils-go/adnl"
)

func TestPartDeliveryIntervals(t *testing.T) {
	c, _ := newBBR(t, 1<<20, BBRv2Options{MinSampleMs: 50})
	c.ObserveRTT(5)
	var p partDelivery
	p.observe(c, 1000, 995, 1, 1, 768)
	p.observe(c, 1002, 997, 201, 201, 768)
	p.observe(c, 1004, 999, 50, 50, 768)
	p.observe(c, 1008, 1003, 201, 202, 768)
	p.observe(c, 1009, 1004, 211, 201, 768)
	p.observe(c, 1012, 1003, 201, 201, 768)
	if c.partRate.Load() != 0 {
		t.Fatal("short, sparse, malformed, lossy or queued sample accepted")
	}
	p.observe(c, 1015, 1010, 201, 201, 768)
	want := int64(200 * 768 * 1000 / 15)
	if c.partRate.Load() != want {
		t.Fatalf("rate %d, want %d", c.partRate.Load(), want)
	}
	c.partRate.Store(0)
	p.observe(c, 1020, 1015, 321, 321, 768)
	if c.partRate.Load() != 0 {
		t.Fatal("one block supplied multiple samples")
	}
	p = partDelivery{}
	p.observe(c, 2010, 2000, 1, 1, 768)
	p.observe(c, 2020, 2015, 201, 201, 768)
	if c.partRate.Load() != want {
		t.Fatal("ACK compression distorted the send span")
	}
}

func TestPartDeliveryLimits(t *testing.T) {
	for _, tc := range []struct {
		name              string
		state             int32
		recv, limit, want int64
	}{
		{"clean", 0, 64 << 10, 8 << 20, 2 << 20},
		{"rate-limit", 0, 64 << 10, 1536 << 10, 1536 << 10},
		{"loss", 0, 48 << 10, 8 << 20, 1 << 20},
		{"probe-rtt", 3, 64 << 10, 8 << 20, 1 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c, _ := newBBR(t, 1<<20, BBRv2Options{MinSampleMs: 50, MaxRate: tc.limit, HighLoss: 0.2})
				c.ObserveRTT(5)
				c.state.Store(tc.state)
				c.partRate.Store(60 << 20)
				time.Sleep(50 * time.Millisecond)
				c.ObserveDelta(64<<10, tc.recv)
				if c.btlbw.Load() != tc.want || c.pacingRate.Load() > tc.limit || c.partRate.Load() != 0 {
					t.Fatalf("bw=%d pace=%d sample=%d", c.btlbw.Load(), c.pacingRate.Load(), c.partRate.Load())
				}
				if tc.name == "loss" && c.pacingRate.Load() >= 1<<20 {
					t.Fatal("failed to back off on loss")
				}
				c.partRate.Store(90 << 20)
				time.Sleep(time.Second)
				c.OnNewSendBurst()
				if c.partRate.Load() != 0 {
					t.Fatal("carried a sample across idle")
				}
			})
		})
	}
}

func TestPartDeliveryGaps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newInertClient()
		c.rateCtrl, c.rateLimit = newBBR(t, 1<<20, BBRv2Options{MinSampleMs: 50})
		id := make([]byte, 32)
		tx := &activeTransfer{id: id}
		tx.currentPart.Store(&activeTransferPart{fecSymbolSize: 768, sendClock: NewSendClock(256)})
		c.activeTransfers[string(id)] = tx
		for _, v := range [][2]uint32{{15, 10}, {20, 20}, {31, 25}, {31, 31}, {12, 10}, {40, 40}} {
			err := c.handleMessage(&adnl.MessageCustom{Data: ConfirmV2{TransferID: id, MaxSeqno: v[0], ReceivedCount: v[1]}})
			if err != nil {
				t.Fatal(err)
			}
		}
		if c.rateCtrl._total.Load() != 40*768 || c.rateCtrl._recv.Load() != 40*768 {
			t.Fatalf("reordered ACK accounting: total=%d recv=%d", c.rateCtrl._total.Load(), c.rateCtrl._recv.Load())
		}
	})
}
