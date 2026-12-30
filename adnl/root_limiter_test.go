package adnl

import (
	"crypto/ed25519"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/xssnick/tonutils-go/adnl/keys"
)

func rootLimiterTestAddr(ip byte, port int) net.Addr {
	return &net.UDPAddr{IP: net.IPv4(192, 0, 2, ip), Port: port}
}

func TestRootLimiterPacketBudgetPerIP(t *testing.T) {
	var limiter rootLimiter
	now := time.Now()
	for i := range rootPacketBurst {
		if !limiter.takePacket(rootLimiterTestAddr(1, 1000+i), now) {
			t.Fatalf("packet %d of the burst was refused", i)
		}
	}
	if limiter.takePacket(rootLimiterTestAddr(1, 1), now) {
		t.Fatal("another port of the same IP got its own budget")
	}
	if !limiter.takePacket(rootLimiterTestAddr(2, 1), now) {
		t.Fatal("an exhausted source affected another IP")
	}

	now = now.Add(rootPacketPeriod)
	if !limiter.takePacket(rootLimiterTestAddr(1, 1), now) {
		t.Fatal("the budget did not refill")
	}
	if limiter.takePacket(rootLimiterTestAddr(1, 1), now) {
		t.Fatal("one period refilled more than one packet")
	}
}

func TestRootLimiterPeerIDsPerIP(t *testing.T) {
	var limiter rootLimiter
	now := time.Now()
	addr := rootLimiterTestAddr(1, 1)
	for i := range maxRootPeersPerSource {
		if !limiter.admitPeer(addr, [32]byte{byte(i)}, now) {
			t.Fatalf("peer id %d was refused", i)
		}
	}

	fresh := [32]byte{maxRootPeersPerSource}
	if limiter.admitPeer(addr, fresh, now) {
		t.Fatal("too many peer ids were admitted")
	}
	if !limiter.admitPeer(addr, [32]byte{0}, now) {
		t.Fatal("a known peer id was refused")
	}
	if !limiter.admitPeer(rootLimiterTestAddr(2, 1), fresh, now) {
		t.Fatal("the peer limit affected another IP")
	}
	if !limiter.admitPeer(addr, fresh, now.Add(rootPeersWindow)) {
		t.Fatal("the peer window did not end")
	}
}

func TestRootLimiterTableIsBounded(t *testing.T) {
	var limiter rootLimiter
	now := time.Now()
	for i := range maxRootSources + 10 {
		addr := &net.UDPAddr{IP: net.IPv4(10, byte(i>>16), byte(i>>8), byte(i)), Port: 1}
		if !limiter.takePacket(addr, now) {
			t.Fatal("a new source was refused")
		}
	}
	if len(limiter.sources) != maxRootSources {
		t.Fatalf("table holds %d sources, want %d", len(limiter.sources), maxRootSources)
	}

	limiter.expire(now.Add(rootPacketPeriod))
	if len(limiter.sources) != maxRootSources {
		t.Fatal("a source was forgotten before its budget refilled")
	}
	limiter.expire(now.Add(rootPacketPeriod + time.Nanosecond))
	if len(limiter.sources) != 0 {
		t.Fatalf("%d refilled sources were retained", len(limiter.sources))
	}

	addr := rootLimiterTestAddr(1, 1)
	limiter.admitPeer(addr, [32]byte{1}, now)
	limiter.expire(now.Add(rootPeersWindow - time.Nanosecond))
	if len(limiter.sources) != 1 {
		t.Fatal("a source was forgotten before its peer window ended")
	}
	limiter.expire(now.Add(rootPeersWindow))
	if len(limiter.sources) != 0 {
		t.Fatal("a source was retained after its peer window")
	}
}

func TestGatewayLimitsRootPacketsPerIP(t *testing.T) {
	for name, workers := range map[string]int{"shared reader": 1, "ordered roots": 4} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				manager := &receiveBenchManager{input: make(chan *UDPPacket, 256)}
				g := NewGatewayWithNetManager(receiveBenchKey(1000), manager)
				if err := g.StartClient(workers); err != nil {
					t.Fatal(err)
				}
				defer g.Close()

				send := func(from net.Addr, wire []byte) {
					packet := &UDPPacket{from: from, data: wire, n: len(wire)}
					manager.pending.Add(1)
					manager.queues.destination(packet) <- packet
				}
				sendFresh := func(from net.Addr) {
					pub, key, err := ed25519.GenerateKey(nil)
					if err != nil {
						t.Fatal(err)
					}
					send(from, buildEncryptedRootPacket(t, g.key, key, key, &PacketContent{
						Rand1: []byte{1}, Rand2: []byte{2}, From: &keys.PublicKeyED25519{Key: pub},
						Seqno: int64Ptr(1), Messages: []any{MessageNop{}},
					}))
				}

				for range maxRootPeersPerSource + 5 {
					sendFresh(rootLimiterTestAddr(1, 1))
				}
				manager.pending.Wait()
				if peers := len(g.GetActivePeers()); peers != maxRootPeersPerSource {
					t.Fatalf("one IP registered %d peers, want %d", peers, maxRootPeersPerSource)
				}

				sendFresh(rootLimiterTestAddr(2, 1))
				manager.pending.Wait()
				if peers := len(g.GetActivePeers()); peers != maxRootPeersPerSource+1 {
					t.Fatal("a peer from another IP was not registered")
				}

				var delivered atomic.Int64
				peer := receiveBenchConnect(t, g, 3, &delivered)
				sendKnown := func(seqno int64) {
					wire, err := peer.root.createPacket(seqno, MessageCustom{Data: TestMsg{Data: []byte{1}}})
					if err != nil {
						t.Fatal(err)
					}
					send(peer.address, wire)
				}
				for i := range rootPacketBurst + 5 {
					sendKnown(int64(i + 1))
				}
				manager.pending.Wait()
				if got := delivered.Load(); got != rootPacketBurst {
					t.Fatalf("delivered %d root packets, want %d", got, rootPacketBurst)
				}

				time.Sleep(rootPacketPeriod)
				sendKnown(rootPacketBurst + 6)
				manager.pending.Wait()
				if got := delivered.Load(); got != rootPacketBurst+1 {
					t.Fatal("the source did not recover")
				}
			})
		})
	}
}
