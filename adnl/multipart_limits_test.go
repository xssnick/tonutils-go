package adnl

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/tl"
)

func multipartTestGateway(t *testing.T) *Gateway {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	g := NewGateway(key)
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func multipartTestPart(id uint32, size int32) MessagePart {
	hash := make([]byte, 32)
	binary.LittleEndian.PutUint32(hash, id)
	return MessagePart{Hash: hash, TotalSize: size, Data: []byte{1}}
}

func requireMultipartUsage(t *testing.T, g *Gateway, messages, bytes int) {
	t.Helper()
	g.multipart.mu.Lock()
	defer g.multipart.mu.Unlock()
	if g.multipart.messages != messages || g.multipart.bytes != bytes {
		t.Fatalf("retained multipart messages/bytes = %d/%d, want %d/%d", g.multipart.messages, g.multipart.bytes, messages, bytes)
	}
}

type invalidMultipartCase struct {
	name string
	part MessagePart
}

func TestMultipartRejectsInvalidFragmentsBeforeRetention(t *testing.T) {
	g := multipartTestGateway(t)
	peer := g.initADNL()
	defer peer.Close()
	cases := []invalidMultipartCase{
		{"empty", MessagePart{Hash: make([]byte, 32), TotalSize: HugePacketMaxSz}},
		{"negative offset", MessagePart{Hash: make([]byte, 32), TotalSize: HugePacketMaxSz, Offset: -1, Data: []byte{1}}},
		{"past end", MessagePart{Hash: make([]byte, 32), TotalSize: HugePacketMaxSz, Offset: HugePacketMaxSz, Data: []byte{1}}},
		{"oversize", multipartTestPart(1, HugePacketMaxSz+1)},
		{"zero size", multipartTestPart(2, 0)},
		{"short hash", MessagePart{Hash: []byte{1}, TotalSize: 10, Data: []byte{1}}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if _, err := g.multipart.add(peer, test.part, time.Now()); err == nil || errors.Is(err, errMultipartIncomplete) {
				t.Fatalf("invalid fragment accepted: %v", err)
			}
			requireMultipartUsage(t, g, 0, 0)
		})
	}
}

func TestMultipartPeerAndGatewayBudgets(t *testing.T) {
	t.Run("peer count", func(t *testing.T) {
		g := multipartTestGateway(t)
		peer := g.initADNL()
		defer peer.Close()
		for i := 0; i < maxIncompleteMultipartMessages; i++ {
			if _, err := g.multipart.add(peer, multipartTestPart(uint32(i), 2), time.Now()); !errors.Is(err, errMultipartIncomplete) {
				t.Fatal(err)
			}
		}
		if _, err := g.multipart.add(peer, multipartTestPart(1000, 2), time.Now()); err == nil || errors.Is(err, errMultipartIncomplete) {
			t.Fatal("peer count budget bypassed", err)
		}
		requireMultipartUsage(t, g, maxIncompleteMultipartMessages, 2*maxIncompleteMultipartMessages)
	})
	t.Run("peer bytes", func(t *testing.T) {
		g := multipartTestGateway(t)
		peer := g.initADNL()
		defer peer.Close()
		for i := 0; i < 8; i++ {
			if _, err := g.multipart.add(peer, multipartTestPart(uint32(i), 8192), time.Now()); !errors.Is(err, errMultipartIncomplete) {
				t.Fatal(err)
			}
		}
		if _, err := g.multipart.add(peer, multipartTestPart(1000, 2), time.Now()); err == nil || errors.Is(err, errMultipartIncomplete) {
			t.Fatal("peer byte budget bypassed", err)
		}
		requireMultipartUsage(t, g, 8, maxPeerMultipartBytes)
	})
	t.Run("gateway bytes", func(t *testing.T) {
		g := multipartTestGateway(t)
		now := time.Now()
		first := g.initADNL()
		for i := 0; i < 128; i++ {
			peer := first
			if i > 0 {
				peer = g.initADNL()
			}
			for j := 0; j < 8; j++ {
				if _, err := g.multipart.add(peer, multipartTestPart(uint32(j), 8192), now); !errors.Is(err, errMultipartIncomplete) {
					t.Fatal(err)
				}
			}
		}
		// A full gateway still reassembles a message of another peer.
		fresh := g.initADNL()
		part := multipartTestPart(0, 2)
		if _, err := g.multipart.add(fresh, part, now); !errors.Is(err, errMultipartIncomplete) {
			t.Fatal("full gateway refused a new message", err)
		}
		requireMultipartUsage(t, g, 1024, maxGatewayMultipartBytes-8192+2)
		if len(g.multipart.peers[first].messages) != 7 {
			t.Fatal("the oldest message was not evicted")
		}
		part.Offset = 1
		if _, err := g.multipart.add(fresh, part, now); err != nil {
			t.Fatal(err)
		}
		requireMultipartUsage(t, g, 1023, maxGatewayMultipartBytes-8192)
		g.multipart.expire(now.Add(multipartLifetime))
		requireMultipartUsage(t, g, 0, 0)
		if _, err := g.multipart.add(fresh, multipartTestPart(0, 2), now.Add(multipartLifetime)); !errors.Is(err, errMultipartIncomplete) {
			t.Fatal("budget did not recover", err)
		}
	})
	t.Run("gateway count", func(t *testing.T) {
		g := multipartTestGateway(t)
		now := time.Now()
		for i := 0; i < maxGatewayMultipartMessages/maxIncompleteMultipartMessages; i++ {
			peer := g.initADNL()
			for j := 0; j < maxIncompleteMultipartMessages; j++ {
				if _, err := g.multipart.add(peer, multipartTestPart(uint32(j), 2), now); !errors.Is(err, errMultipartIncomplete) {
					t.Fatal(err)
				}
			}
		}
		if _, err := g.multipart.add(g.initADNL(), multipartTestPart(0, 2), now); !errors.Is(err, errMultipartIncomplete) {
			t.Fatal("full gateway refused a new message", err)
		}
		requireMultipartUsage(t, g, maxGatewayMultipartMessages, 2*maxGatewayMultipartMessages)
	})
	t.Run("evicts own oldest", func(t *testing.T) {
		g := multipartTestGateway(t)
		now := time.Now()
		owner := g.initADNL()
		if _, err := g.multipart.add(owner, multipartTestPart(0, 8192), now); !errors.Is(err, errMultipartIncomplete) {
			t.Fatal(err)
		}
		for g.multipart.bytes < maxGatewayMultipartBytes {
			peer := g.initADNL()
			for j := 0; j < 8 && g.multipart.bytes < maxGatewayMultipartBytes; j++ {
				if _, err := g.multipart.add(peer, multipartTestPart(uint32(j), 8192), now); !errors.Is(err, errMultipartIncomplete) {
					t.Fatal(err)
				}
			}
		}
		if _, err := g.multipart.add(owner, multipartTestPart(1, 8192), now); !errors.Is(err, errMultipartIncomplete) {
			t.Fatal(err)
		}
		requireMultipartUsage(t, g, 1024, maxGatewayMultipartBytes)
		owner.Close()
		requireMultipartUsage(t, g, 1023, maxGatewayMultipartBytes-8192)
	})
}

func TestMultipartCompletionFailureExpiryAndCloseReleaseBudget(t *testing.T) {
	g := multipartTestGateway(t)
	peer := g.initADNL()
	defer peer.Close()
	data := []byte("valid fragmented payload")
	hash := sha256.Sum256(data)
	part := MessagePart{Hash: hash[:], TotalSize: int32(len(data)), Data: data[:4]}
	now := time.Now()
	if _, err := g.multipart.add(peer, part, now); !errors.Is(err, errMultipartIncomplete) {
		t.Fatal(err)
	}
	// Retries and out-of-order fragments do not acquire another reservation.
	if _, err := g.multipart.add(peer, part, now); !errors.Is(err, errMultipartIncomplete) {
		t.Fatal(err)
	}
	requireMultipartUsage(t, g, 1, len(data))
	part.Offset, part.Data = 4, data[4:]
	message, err := g.multipart.add(peer, part, now)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := message.Build(hash[:])
	if err != nil || !bytes.Equal(actual, data) {
		t.Fatalf("completed message: %q %v", actual, err)
	}
	requireMultipartUsage(t, g, 0, 0)
	part.Offset, part.Data = 0, data[:4]
	if _, err = g.multipart.add(peer, part, now); !errors.Is(err, errMultipartIncomplete) {
		t.Fatal(err)
	}
	changed := part
	changed.TotalSize++
	if _, err = g.multipart.add(peer, changed, now); err == nil || errors.Is(err, errMultipartIncomplete) {
		t.Fatal("conflicting size accepted")
	}
	requireMultipartUsage(t, g, 0, 0)
	if _, err = g.multipart.add(peer, part, now); !errors.Is(err, errMultipartIncomplete) {
		t.Fatal(err)
	}
	g.multipart.expire(now.Add(multipartLifetime))
	requireMultipartUsage(t, g, 0, 0)
	if _, err = g.multipart.add(peer, part, now.Add(multipartLifetime)); !errors.Is(err, errMultipartIncomplete) {
		t.Fatal(err)
	}
	peer.Close()
	requireMultipartUsage(t, g, 0, 0)
	if _, err = g.multipart.add(peer, part, now); err == nil || errors.Is(err, errMultipartIncomplete) {
		t.Fatal("closed peer accepted fragment")
	}
	fresh := g.initADNL()
	if _, err = g.multipart.add(fresh, part, now.Add(multipartLifetime)); !errors.Is(err, errMultipartIncomplete) {
		t.Fatal(err)
	}
	if err = g.Close(); err != nil {
		t.Fatal(err)
	}
	requireMultipartUsage(t, g, 0, 0)
	if _, err = g.multipart.add(fresh, part, now); err == nil || errors.Is(err, errMultipartIncomplete) {
		t.Fatal("closed gateway accepted fragment")
	}
}

func TestGatewayMultipartMaintenanceExpiresWithoutFurtherTraffic(t *testing.T) {
	g := multipartTestGateway(t)
	if err := g.StartServer(reserveUDPAddrForTest(t)); err != nil {
		t.Fatal(err)
	}
	peer := g.initADNL()
	defer peer.Close()
	if _, err := g.multipart.add(peer, multipartTestPart(1, 32), time.Now().Add(-multipartLifetime)); !errors.Is(err, errMultipartIncomplete) {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		g.multipart.mu.Lock()
		remaining := g.multipart.messages
		g.multipart.mu.Unlock()
		if remaining == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("gateway maintenance retained expired fragment without new traffic")
}

func TestGatewayMultipartRejectsEmptyFloodAndReassemblesRetries(t *testing.T) {
	g := multipartTestGateway(t)
	delivered := make(chan []byte, 4)
	g.SetConnectionHandler(func(peer Peer) error {
		peer.SetCustomMessageHandler(func(msg *MessageCustom) error {
			delivered <- msg.Data.(TestMsg).Data
			return nil
		})
		return nil
	})
	addr := reserveUDPAddrForTest(t)
	if err := g.StartServer(addr); err != nil {
		t.Fatal(err)
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	_, outer, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	socket, err := net.Dial("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	seq := int64(0)
	send := func(messages []any) {
		t.Helper()
		seq++
		wire := buildEncryptedRootPacket(t, g.key, key, outer, &PacketContent{
			Rand1: []byte{1, 2, 3, 4, 5, 6, 7}, From: &keys.PublicKeyED25519{Key: pub}, Messages: messages,
			Seqno: int64Ptr(seq), ConfirmSeqno: int64Ptr(0), Rand2: []byte{1, 2, 3, 4, 5, 6, 7},
		})
		if _, err := socket.Write(wire); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 64; i++ {
		part := multipartTestPart(uint32(i), HugePacketMaxSz)
		part.Data = nil
		part.Offset = -1
		send([]any{part})
	}
	want := bytes.Repeat([]byte{42}, 4000)
	wire, err := tl.Serialize(MessageCustom{Data: TestMsg{Data: want}}, true)
	if err != nil {
		t.Fatal(err)
	}
	parts := splitMessage(wire, 1024)
	send([]any{parts[len(parts)-1]})
	for i := len(parts) - 1; i >= 0; i-- {
		send([]any{parts[i]})
	}
	select {
	case got := <-delivered:
		if !bytes.Equal(got, want) {
			t.Fatal("fragmented message changed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fragmented message was not delivered")
	}
	requireMultipartUsage(t, g, 0, 0)
}

func TestMultipartConcurrentCompletionExpiryAndClose(t *testing.T) {
	g := multipartTestGateway(t)
	const peers = 32
	var started, done sync.WaitGroup
	started.Add(peers)
	done.Add(peers)
	proceed := make(chan struct{})
	failures := make(chan error, peers)
	for i := 0; i < peers; i++ {
		owner := g.initADNL()
		go func() {
			defer done.Done()
			defer owner.Close()
			payload := []byte{byte(i), 42}
			hash := sha256.Sum256(payload)
			part := MessagePart{Hash: hash[:], TotalSize: 2, Data: payload[:1]}
			_, err := g.multipart.add(owner, part, time.Now())
			if !errors.Is(err, errMultipartIncomplete) {
				failures <- err
			}
			started.Done()
			<-proceed
			for j := 1; j < 64; j++ {
				offset := j % 2
				part.Offset, part.Data = int32(offset), payload[offset:offset+1]
				message, err := g.multipart.add(owner, part, time.Now())
				if err == nil {
					if _, err = message.Build(hash[:]); err != nil {
						failures <- err
						return
					}
				} else if !errors.Is(err, errMultipartIncomplete) && err.Error() != "multipart receiver closed" {
					failures <- err
					return
				}
			}
		}()
	}
	started.Wait()
	requireMultipartUsage(t, g, peers, 2*peers)
	close(proceed)
	g.multipart.expire(time.Now().Add(multipartLifetime))
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	done.Wait()
	close(failures)
	for err := range failures {
		t.Errorf("concurrent multipart operation: %v", err)
	}
	requireMultipartUsage(t, g, 0, 0)
}
