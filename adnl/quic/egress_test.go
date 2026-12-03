package quic

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	quicgo "github.com/xssnick/quic-go-ton"
)

func TestEgressLimitsKeepReservedPeersIndependentAcrossBothDirections(t *testing.T) {
	limits := DefaultLimits()
	limits.Egress = EgressLimits{
		OrdinaryConnectionBytes: egressStreamOverhead + 1024,
		OrdinaryTotalBytes:      egressStreamOverhead + 3072,
		ReservedConnectionBytes: 2 * egressStreamOverhead,
	}
	g, err := NewGatewayWithLimits(limits, mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	answer := bytes.Repeat([]byte{9}, 4096)
	g.SetConnectionHandler(func(peer *Peer) error {
		peer.SetQueryHandler(func(context.Context, []byte) ([]byte, error) {
			return answer, nil
		})
		return nil
	})
	first, reverseFirst := receivePartitionRemote(t, ctx, g)
	second, reverseSecond := receivePartitionRemote(t, ctx, g)
	reserved, reverseReserved := receivePartitionRemote(t, ctx, g)
	key := [32]byte(reserved.PeerKey())
	g.SetReceiveClassifier(func(peer [32]byte) ReceiveClass {
		if peer == key {
			return ReceiveReserved
		}
		return ReceiveOrdinary
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	reverseFirst.SetQueryHandler(func(ctx context.Context, payload []byte) ([]byte, error) {
		close(entered)
		select {
		case <-release:
			return payload, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	held := make(chan error, 1)
	go func() {
		_, err := first.Query(ctx, []byte("first"), 0)
		held <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("query did not reach the remote handler")
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	if err = second.SendOutboundMessageParts(ctx, []byte("prefix"), []byte("body")); !errors.Is(err, ErrEgressLimit) {
		t.Fatalf("segmented ordinary message bypassed the shared egress budget: %v", err)
	}
	if _, err = second.Query(ctx, nil, 0); !errors.Is(err, ErrEgressLimit) {
		t.Fatalf("ordinary query bypassed the shared egress budget: %v", err)
	}
	if _, err = reverseSecond.Query(ctx, nil, 0); err == nil {
		t.Fatal("ordinary reply bypassed the shared egress budget")
	}
	if _, err = reserved.Query(ctx, []byte("trusted send"), 0); err != nil {
		t.Fatalf("ordinary load starved a reserved send: %v", err)
	}
	if got, err := reverseReserved.Query(ctx, nil, 0); err != nil || !bytes.Equal(got, answer) {
		t.Fatalf("reserved reply returned %d bytes, %v", len(got), err)
	}

	close(release)
	select {
	case err := <-held:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("held query did not complete")
	}
	if _, err := second.Query(ctx, nil, 0); err != nil {
		t.Fatalf("completed query leaked egress capacity: %v", err)
	}
}

func TestEgressMovesConnectionChargesOnReclassification(t *testing.T) {
	limits := DefaultLimits()
	limits.Egress = EgressLimits{OrdinaryConnectionBytes: 17000, ReservedConnectionBytes: 34000, OrdinaryTotalBytes: 17000}
	admission := newReceiveAdmission(limits)
	conn := newReceiveConnection(limits, admission, [32]byte{1})
	var reserved atomic.Bool
	classifier := ReceiveClassifier(func(key [32]byte) ReceiveClass {
		if reserved.Load() && key[0] == 1 {
			return ReceiveReserved
		}
		return ReceiveOrdinary
	})
	admission.classifier.Store(&classifier)
	first, err := conn.reserveSend(10, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.reserveSend(10, true); !errors.Is(err, ErrEgressLimit) {
		t.Fatalf("ordinary stream-overhead cap: %v", err)
	}
	reserved.Store(true)
	second, err := conn.reserveSend(10, true)
	if err != nil || admission.egress.ordinary != 0 {
		t.Fatalf("old ordinary reservation stayed in the pool on promotion: %v", err)
	}
	if _, err := conn.reserveSend(2048, false); !errors.Is(err, ErrEgressLimit) {
		t.Fatalf("reserved per-connection cap: %v", err)
	}
	reserved.Store(false)
	if _, err := conn.reserveSend(1, false); !errors.Is(err, ErrEgressLimit) {
		t.Fatalf("downgraded connection retained its reserved allowance: %v", err)
	}
	first.release()
	second.release()
	if conn.sending != 0 || admission.egress.ordinary != 0 {
		t.Fatal("reclassification left stale connection or shared charges")
	}
}

func TestEgressPressureEvictsLargestUntilLowWatermark(t *testing.T) {
	limits := DefaultLimits()
	limits.Egress = EgressLimits{OrdinaryConnectionBytes: 100000, OrdinaryTotalBytes: 100000, ReservedConnectionBytes: 100000}
	admission := newReceiveAdmission(limits)
	g := &admission.egress
	g.sweeping = true // drive the same pressure worker synchronously after filling the pool
	var victims []byte
	var charges []sendReservation
	for i := byte(1); i <= 10; i++ {
		c := newReceiveConnection(limits, admission, [32]byte{i})
		c.closeForPressure = func() {
			c.closeEgress() // transport teardown must run outside the lock
			victims = append(victims, c.peer[0])
		}
		size := 9400
		if i == 1 {
			size = 10000
		}
		r, err := c.reserveSend(size, false)
		if err != nil {
			t.Fatal(err)
		}
		charges = append(charges, r)
	}
	g.sweep()
	if !bytes.Equal(victims, []byte{1, 10, 9}) {
		t.Fatalf("eviction order = %v", victims)
	}
	if g.ordinary > 75000 || len(g.holders) != 7 {
		t.Fatalf("remaining pool = %d, holders = %d", g.ordinary, len(g.holders))
	}
	if _, err := charges[0].conn.reserveSend(0, true); !errors.Is(err, ErrPeerClosed) {
		t.Fatalf("detached holder accepted a new send: %v", err)
	}
	for _, r := range charges {
		r.release()
	}
	if g.ordinary != 0 || len(g.holders) != 0 {
		t.Fatalf("late releases left pool = %d, holders = %d", g.ordinary, len(g.holders))
	}
}

func TestEgressPressureRechecksPromotionBeforeClosing(t *testing.T) {
	limits := DefaultLimits()
	limits.Egress = EgressLimits{OrdinaryConnectionBytes: 100000, OrdinaryTotalBytes: 100000, ReservedConnectionBytes: 100000}
	admission := newReceiveAdmission(limits)
	g := &admission.egress
	g.sweeping = true
	charges := make([]sendReservation, 0, 3)
	for i, size := range []int{40000, 33000, 20000} {
		c := newReceiveConnection(limits, admission, [32]byte{byte(i + 1)})
		c.closeForPressure = func() { t.Errorf("closed peer %d after promotion relieved pressure", c.peer[0]) }
		r, err := c.reserveSend(size, false)
		if err != nil {
			t.Fatal(err)
		}
		charges = append(charges, r)
	}
	var checked int
	classify := ReceiveClassifier(func(peer [32]byte) ReceiveClass {
		if peer[0] == 1 {
			checked++
			if checked >= 2 {
				return ReceiveReserved
			}
		}
		return ReceiveOrdinary
	})
	admission.classifier.Store(&classify)
	g.sweep()
	if checked != 2 || g.ordinary != charges[1].bytes+charges[2].bytes {
		t.Fatalf("promoted peer checks = %d, ordinary pool = %d", checked, g.ordinary)
	}
	for _, r := range charges {
		r.conn.closeEgress()
		r.release()
	}
	if g.ordinary != 0 {
		t.Fatalf("pool after close and late release = %d", g.ordinary)
	}
}

func TestLiveEgressPressureClosesQUICWith503(t *testing.T) {
	for _, direction := range []string{"inbound", "outbound"} {
		t.Run(direction, func(t *testing.T) {
			limits := DefaultLimits()
			limits.Egress = EgressLimits{OrdinaryConnectionBytes: 20000, OrdinaryTotalBytes: 18000, ReservedConnectionBytes: 32000}
			g, err := NewGatewayWithLimits(limits, mustKey(t))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = g.Close() })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var localPeer, remotePeer *Peer
			if direction == "outbound" {
				localPeer, remotePeer = receivePartitionRemote(t, ctx, g)
			} else {
				accepted := make(chan *Peer, 1)
				g.SetConnectionHandler(func(p *Peer) error { accepted <- p; return nil })
				addr := startGateway(t, g)
				remote, err := NewGateway(mustKey(t))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = remote.Close() })
				remotePeer, err = remote.DialDefault(ctx, g.PublicKey(), addr)
				if err != nil {
					t.Fatal(err)
				}
				select {
				case localPeer = <-accepted:
				case <-ctx.Done():
					t.Fatal("inbound peer was not admitted")
				}
			}
			remotePeer.SetQueryHandler(func(ctx context.Context, _ []byte) ([]byte, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})
			transport := remotePeer.client()
			_, err = localPeer.Query(ctx, []byte("held query"), 0)
			if err == nil || ctx.Err() != nil {
				t.Fatalf("ordinary query was not shed: %v", err)
			}
			select {
			case <-transport.conn.Context().Done():
			case <-ctx.Done():
				t.Fatal("eviction did not close the remote transport")
			}
			var application *quicgo.ApplicationError
			if !errors.As(context.Cause(transport.conn.Context()), &application) || application.ErrorCode != 503 {
				t.Fatalf("QUIC close cause = %v", context.Cause(transport.conn.Context()))
			}
		})
	}
}
