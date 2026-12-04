package adnl

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/tl"
)

func TestGatewayRootOrderWithParallelChannelWorkers(t *testing.T) {
	sender, key := testADNLWithPeer(t)
	manager := NewSingleNetReader(func(address string) (net.PacketConn, error) {
		return net.ListenPacket("udp4", address)
	})
	server := NewGatewayWithNetManager(key, manager)
	if err := server.StartServer("127.0.0.1:0", 4); err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered := make(chan struct{})
	done := make(chan byte, 16)
	otherDelivered := make(chan struct{})
	resume := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	signer := sender.ourKey.Public().(ed25519.PublicKey)
	short, err := tl.Hash(keys.PublicKeyED25519{Key: signer})
	if err != nil {
		t.Fatal(err)
	}
	registrationStarted := sync.OnceFunc(func() { close(entered) })
	server.SetConnectionHandler(func(peer Peer) error {
		if peer.GetPubKey().Equal(signer) {
			registrationStarted()
			select {
			case <-resume:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		peer.SetCustomMessageHandler(func(message *MessageCustom) error {
			value := message.Data.(TestMsg).Data[0]
			if value == 255 {
				close(otherDelivered)
				return nil
			}
			done <- value
			return nil
		})
		return nil
	})

	channelID := [32]byte{99}
	channelEntered := make(chan struct{}, 2)
	server.mx.Lock()
	server.processors[string(channelID[:])] = &srvProcessor{processor: func([]byte) error {
		channelEntered <- struct{}{}
		select {
		case <-resume:
		case <-ctx.Done():
		}
		return nil
	}}
	server.mx.Unlock()
	conn, err := net.Dial("udp4", manager.conn.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	migrated, err := net.Dial("udp4", manager.conn.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()

	for i := range 12 {
		message := MessageCustom{Data: TestMsg{Data: []byte{byte(i)}}}
		var packet []byte
		if i%2 == 0 {
			packet, err = sender.createPacket(int64(i+1), message)
			if err != nil {
				t.Fatal(err)
			}
		} else {
			// A peer can refer to the identity established by its first root
			// packet using only the authenticated ADNL short ID thereafter.
			_, outerKey, keyErr := ed25519.GenerateKey(nil)
			if keyErr != nil {
				t.Fatal(keyErr)
			}
			packet = buildEncryptedRootPacket(t, key, sender.ourKey, outerKey, &PacketContent{
				Rand1: []byte{1, 2, 3}, Rand2: []byte{4, 5, 6}, FromIDShort: short,
				Seqno: int64Ptr(int64(i + 1)), Messages: []any{message},
			})
		}
		source := conn
		if i%2 == 1 {
			source = migrated
		}
		if _, err = source.Write(packet); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("first authenticated root packet did not reach its handler")
			}
		}
	}
	for range 2 {
		if _, err := conn.Write(append(channelID[:], make([]byte, 32)...)); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		select {
		case <-channelEntered:
		case <-ctx.Done():
			t.Fatal("established channel traffic stalled behind root traffic")
		}
	}
	// A different signing identity can share the UDP endpoint while the
	// first identity's registration callback is still installing handlers.
	other, _ := testADNLWithPeer(t)
	other.peerKey, other.peerID, other.peerKeyX25519 = sender.peerKey, sender.peerID, sender.peerKeyX25519
	packet, err := other.createPacket(1, MessageCustom{Data: TestMsg{Data: []byte{255}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = conn.Write(packet); err != nil {
		t.Fatal(err)
	}
	select {
	case <-otherDelivered:
	case <-ctx.Done():
		t.Fatal("another signing identity stalled behind the first handler")
	}
	unblock()
	for i := range 12 {
		select {
		case actual := <-done:
			if int(actual) != i {
				t.Fatalf("root delivery %d carried packet %d", i, actual)
			}
		case <-ctx.Done():
			t.Fatalf("only %d of 12 root messages reached the registered handler", i)
		}
	}
}

func TestGatewayBlockedRootPeerKeepsEstablishedChannelAvailable(t *testing.T) {
	manager := &receiveBenchManager{input: make(chan *UDPPacket, 16)}
	g := NewGatewayWithNetManager(receiveBenchKey(1000), manager)
	const perPeerLimit = 2
	g.SetAddressList(nil)
	roots := make(chan *UDPPacket, 16)
	if err := manager.initWithRootPackets(g, "", roots); err != nil {
		t.Fatal(err)
	}
	go g.listenPackets(manager.input, true)
	go g.listenRoots(roots, 4, perPeerLimit)
	defer g.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var count atomic.Int64
	slow := receiveBenchConnect(t, g, 1, &count)
	other := receiveBenchConnect(t, g, 2, &count)
	entered, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	slow.inbound.SetCustomMessageHandler(func(*MessageCustom) error {
		if count.Add(1) == 1 {
			close(entered)
			select {
			case <-resume:
			case <-ctx.Done():
			}
		}
		return nil
	})
	delivered := make(chan byte, 2)
	other.inbound.SetCustomMessageHandler(func(msg *MessageCustom) error {
		delivered <- msg.Data.(TestMsg).Data[0]
		return nil
	})
	send := func(p receiveBenchPeer, seq int64, value byte, channel bool) {
		msg := MessageCustom{Data: TestMsg{Data: []byte{value}}}
		var wire []byte
		var err error
		if channel {
			wire, err = p.channel.createPacket(seq, msg)
		} else {
			wire, err = p.root.createPacket(seq, msg)
		}
		if err != nil {
			t.Fatal(err)
		}
		manager.pending.Add(1)
		packet := &UDPPacket{from: p.address, data: wire, n: len(wire)}
		select {
		case manager.queues.destination(packet) <- packet:
		case <-ctx.Done():
			t.Fatal("shared UDP intake stalled behind one peer")
		}
	}
	send(slow, 1, 0, false)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first root was not delivered")
	}
	for i := range perPeerLimit {
		send(slow, int64(i+2), 0, false)
	}
	send(other, 1, 1, false)
	send(other, 2, 2, true)
	var seen [3]bool
	for range 2 {
		select {
		case value := <-delivered:
			seen[value] = true
		case <-ctx.Done():
			t.Fatal("independent peer stalled behind the full root queue")
		}
	}
	if !seen[1] || !seen[2] {
		t.Fatal("independent root and established channel must both be delivered")
	}
	unblock()
	manager.pending.Wait()
	if n := count.Load(); n != perPeerLimit {
		t.Fatalf("delivered %d queued roots, want %d", n, perPeerLimit)
	}
}

type completedPacketReader struct {
	receiveBenchManager
	freed chan *UDPPacket
}

func (r *completedPacketReader) Free(p *UDPPacket) { r.freed <- p }

func TestGatewayRootQueueTotalLimit(t *testing.T) {
	manager := &completedPacketReader{
		receiveBenchManager: receiveBenchManager{input: make(chan *UDPPacket, 3)},
		freed:               make(chan *UDPPacket, 3),
	}
	g := NewGatewayWithNetManager(receiveBenchKey(1000), manager)
	g.SetAddressList(nil)
	go g.listenRoots(manager.input, 2, 1)
	defer g.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered, resume := make(chan struct{}, 2), make(chan struct{})
	defer close(resume)
	var count atomic.Int64
	for i := range 3 {
		peer := receiveBenchConnect(t, g, i+1, &count)
		if i < 2 {
			peer.inbound.SetCustomMessageHandler(func(*MessageCustom) error {
				entered <- struct{}{}
				select {
				case <-resume:
				case <-ctx.Done():
				}
				return nil
			})
		}
		wire, err := peer.root.createPacket(1, MessageCustom{Data: TestMsg{Data: []byte{0}}})
		if err != nil {
			t.Fatal(err)
		}
		packet := &UDPPacket{from: peer.address, data: wire, n: len(wire)}
		manager.input <- packet
		if i < 2 {
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("root did not occupy its worker")
			}
		} else {
			select {
			case freed := <-manager.freed:
				if freed != packet || count.Load() != 0 {
					t.Fatal("the total root limit must reject the newest packet")
				}
			case <-ctx.Done():
				t.Fatal("total root limit did not release the excess packet")
			}
		}
	}
}

func TestGatewayMultiReaderRoutesRootAndChannel(t *testing.T) {
	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	manager := NewMultiNetReader(conn)
	defer manager.Close()
	server := NewGatewayWithNetManager(receiveBenchKey(1000), manager)
	server.SetConnectionHandler(func(peer Peer) error {
		peer.SetQueryHandler(func(q *MessageQuery) error {
			return peer.Answer(t.Context(), q.ID, q.Data)
		})
		return nil
	})
	addr := conn.LocalAddr().String()
	if err := server.StartServer(addr, 4); err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	client := NewGateway(receiveBenchKey(1))
	if err := client.StartClient(4); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	peer, err := client.RegisterClient(addr, server.GetPublicKey())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, size := range []int{1, 1280} {
		payload := bytes.Repeat([]byte{byte(size%251 + 1)}, size)
		var reply TestMsg
		if err := peer.Query(ctx, TestMsg{Data: payload}, &reply); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(reply.Data, payload) {
			t.Fatalf("incorrect %d-byte response", size)
		}
		// The first round trip exchanges create/confirm over the root
		// address. Both gateways must install the reciprocal channel
		// processor before the second round trip sends the large payload.
		for _, gate := range []*Gateway{server, client} {
			gate.mx.RLock()
			n := len(gate.processors)
			gate.mx.RUnlock()
			if n != 1 {
				t.Fatalf("gateway installed %d channels, want 1", n)
			}
		}
	}
}

type sharedPacketReader struct{ NetManager }

func TestGatewaySharedReaderWaitsForPeerRegistration(t *testing.T) {
	manager := &receiveBenchManager{input: make(chan *UDPPacket, 4)}
	sender, key := testADNLWithPeer(t)
	g := NewGatewayWithNetManager(key, sharedPacketReader{manager})
	if err := g.StartClient(4); err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	var delivered atomic.Int64
	g.SetConnectionHandler(func(p Peer) error {
		close(entered)
		select {
		case <-resume:
		case <-ctx.Done():
			return ctx.Err()
		}
		p.SetCustomMessageHandler(func(*MessageCustom) error {
			delivered.Add(1)
			return nil
		})
		return nil
	})

	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1234}
	for i := range 2 {
		wire, err := sender.createPacket(int64(i+1), MessageCustom{Data: TestMsg{Data: []byte{byte(i)}}})
		if err != nil {
			t.Fatal(err)
		}
		manager.pending.Add(1)
		manager.input <- &UDPPacket{from: addr, data: wire, n: len(wire)}
		if i == 0 {
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("initial peer registration stalled")
			}
		}
	}

	processed := make(chan struct{})
	id := [32]byte{99}
	g.mx.Lock()
	g.processors[string(id[:])] = &srvProcessor{processor: func([]byte) error {
		close(processed)
		return nil
	}}
	g.mx.Unlock()
	manager.pending.Add(1)
	manager.input <- &UDPPacket{from: addr, data: id[:], n: len(id)}
	select {
	case <-processed:
	case <-ctx.Done():
		t.Fatal("shared reader stopped handling established channels during registration")
	}
	unblock()
	manager.pending.Wait()
	if got := delivered.Load(); got != 2 {
		t.Fatalf("registered callback received %d messages, want 2", got)
	}
}
