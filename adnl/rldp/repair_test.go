package rldp

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xssnick/tonutils-go/adnl"
	"github.com/xssnick/tonutils-go/tl"
)

func TestRepairAfterInitialFlight(t *testing.T) {
	for _, tc := range []struct {
		name               string
		seq, received      uint32
		rtt, delay, budget int64
	}{
		{"no feedback", 0, 0, -1, 10, 2},
		{"initial redundancy covers loss", 100, 97, 40, 45, 2},
		{"limited sample", 20, 18, 20, 22, 2},
		{"large deficit", 100, 88, 100, 0, 11},
		{"long path", 100, 100, 500, 180, 2},
		{"out of range", 105, 0, 40, 45, 2},
		{"inconsistent counters", 100, 110, 40, 45, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := activeTransferPart{fecSymbolsCount: 100, lastConfirmSeqnoProcessed: tc.seq, lastConfirmRecvProcessed: tc.received, sendClock: NewSendClock(128)}
			now := nowMs()
			for id := range uint32(104) {
				p.sendClock.OnSend(id, now)
			}
			if got := p.repairDelay(104, tc.rtt); got != tc.delay {
				t.Fatalf("delay %d, want %d", got, tc.delay)
			}
			if got := p.repairBudget(104, 24, now, tc.rtt); got != tc.budget {
				t.Fatalf("budget %d, want %d", got, tc.budget)
			}
			if got := p.repairBudget(104, 1, now, tc.rtt); got != 1 {
				t.Fatalf("exceeded pacing grant: %d", got)
			}
			if got := p.repairBudget(104, 0, now, tc.rtt); got != 0 {
				t.Fatalf("spent empty budget: %d", got)
			}
		})
	}
}

func TestRepairBudgetCountsUnansweredTail(t *testing.T) {
	const rtt = 40
	p := activeTransferPart{fecSymbolsCount: 100, lastConfirmSeqnoProcessed: 60, lastConfirmRecvProcessed: 59, sendClock: NewSendClock(64)}
	sentAt := nowMs()
	for id := range uint32(104) {
		at := sentAt
		if id >= 90 {
			at += 30
		}
		p.sendClock.OnSend(id, at)
	}

	timeout := repairTimeout(rtt)
	for _, tc := range []struct {
		name        string
		now, budget int64
	}{
		{"in flight", sentAt + timeout, 2},
		{"first burst lost", sentAt + timeout + 1, 30 + 1 - 4 + 3},
		{"everything lost", sentAt + 30 + timeout + 1, 44 + 1 - 4 + 3},
	} {
		if got := p.repairBudget(104, 1000, tc.now, rtt); got != tc.budget {
			t.Fatalf("%s: budget %d, want %d", tc.name, got, tc.budget)
		}
	}
}

type delayedLink struct {
	MockADNL
	handler func(*adnl.MessageCustom) error
}

func (l *delayedLink) SetCustomMessageHandler(h func(*adnl.MessageCustom) error) { l.handler = h }

// Losing the end of the first flight must cost about one more round trip, not a
// slow trickle of probes that waits for the first confirmation of a repair.
func TestRepairRecoversLostTail(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lost  uint32
		limit time.Duration
	}{
		{"clean", 0, 60 * time.Millisecond},
		{"tail", 100, 180 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const oneWay = 50 * time.Millisecond
				ctx, cancel := context.WithCancel(t.Context())
				var a, b delayedLink
				a.closerCtx, b.closerCtx = ctx, ctx

				type packet struct {
					at  time.Time
					msg tl.Serializable
				}
				link := func(dst *delayedLink) func(tl.Serializable) {
					queue := make(chan packet, 1<<14)
					go func() {
						for {
							select {
							case <-ctx.Done():
								return
							case p := <-queue:
								time.Sleep(time.Until(p.at))
								_ = dst.handler(&adnl.MessageCustom{Data: p.msg})
							}
						}
					}()
					return func(m tl.Serializable) { queue <- packet{time.Now().Add(oneWay), m} }
				}
				toB, toA := link(&b), link(&a)

				var lossy atomic.Bool
				a.sendCustomMessage = func(_ context.Context, m tl.Serializable) error {
					if p, ok := m.(MessagePartV2); ok && lossy.Load() {
						k := p.FecType.GetSymbolsCount()
						if end := k + k/33 + 1; p.Seqno < end && p.Seqno >= end-tc.lost {
							return nil
						}
					}
					toB(m)
					return nil
				}
				b.sendCustomMessage = func(_ context.Context, m tl.Serializable) error {
					toA(m)
					return nil
				}

				sender, receiver := NewClientV2(&a), NewClientV2(&b)
				receiver.SetMaxUnexpectedTransferSize(2 << 20)
				received := make(chan struct{}, 1)
				receiver.SetOnMessage(func(_, _ []byte) error {
					received <- struct{}{}
					return nil
				})

				// Let the rate control learn the path before the measured transfer.
				var took time.Duration
				for i := range 4 {
					lossy.Store(i == 3)
					start := time.Now()
					if err := sender.SendMessage(ctx, make([]byte, 1<<20)); err != nil {
						t.Fatal(err)
					}
					<-received
					took = time.Since(start)
					time.Sleep(300 * time.Millisecond)
				}
				cancel()
				synctest.Wait()

				if took > tc.limit {
					t.Fatalf("transfer took %v, want at most %v", took, tc.limit)
				}
			})
		})
	}
}
