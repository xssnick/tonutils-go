package adnl

import (
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/tl"
)

// Inject complete, encrypted datagrams at the same NetManager queue read by
// Gateway in production. Free signals that processing is complete. The source
// socket and sender's encryption are outside the measurement.
type receiveBenchManager struct {
	input   chan *UDPPacket
	pending sync.WaitGroup
	queues  gatewayPacketQueues
}

func (m *receiveBenchManager) InitConnection(g *Gateway, addr string) error {
	return m.initWithRootPackets(g, addr, nil)
}
func (m *receiveBenchManager) initWithRootPackets(g *Gateway, _ string, roots chan *UDPPacket) error {
	m.queues = gatewayPacketQueues{identity: g.id, packets: m.input, roots: roots}
	return nil
}
func (m *receiveBenchManager) Close()                                   {}
func (m *receiveBenchManager) CloseConnection(*Gateway)                 {}
func (m *receiveBenchManager) GetReaderChan(*Gateway) <-chan *UDPPacket { return m.input }
func (m *receiveBenchManager) WritePacket(_ *Gateway, p []byte, _ net.Addr) (int, error) {
	return len(p), nil
}
func (m *receiveBenchManager) Free(*UDPPacket) { m.pending.Done() }

func receiveBenchKey(id int) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte(fmt.Sprintf("adnl-receive-benchmark/%d", id)))
	return ed25519.NewKeyFromSeed(seed[:])
}

type receiveBenchPeer struct {
	inbound *peerConn
	root    *ADNL
	channel *Channel
	address *net.UDPAddr
}

func receiveBenchConnect(b testing.TB, gateway *Gateway, id int, delivered *atomic.Int64) receiveBenchPeer {
	b.Helper()
	priv := receiveBenchKey(id)
	pub := priv.Public().(ed25519.PublicKey)
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 10000 + id}
	peerID, err := tl.Hash(keys.PublicKeyED25519{Key: pub})
	if err != nil {
		b.Fatal(err)
	}
	registered, err := gateway.registerClient(addr, pub, string(peerID))
	if err != nil {
		b.Fatal(err)
	}
	registered.SetCustomMessageHandler(func(*MessageCustom) error { delivered.Add(1); return nil })
	rx := registered.client.(*ADNL)
	tx := NewGateway(priv).initADNL()
	tx.peerID = gateway.GetID()
	tx.peerKey = gateway.key.Public().(ed25519.PublicKey)
	tx.peerKeyX25519, err = keys.Ed25519PubToX25519(tx.peerKey)
	if err != nil {
		b.Fatal(err)
	}
	atomic.StoreInt32(&rx.dstReinit, tx.reinitTime)
	atomic.StoreInt32(&tx.dstReinit, rx.reinitTime)
	out := &Channel{adnl: tx, key: receiveBenchKey(100 + id)}
	in := &Channel{adnl: rx, key: receiveBenchKey(200 + id)}
	if err := out.setup(in.key.Public().(ed25519.PublicKey)); err != nil {
		b.Fatal(err)
	}
	if err := in.setup(out.key.Public().(ed25519.PublicKey)); err != nil {
		b.Fatal(err)
	}
	atomic.StorePointer(&rx.channelPtr, unsafe.Pointer(in))
	gateway.mx.Lock()
	gateway.processors[string(in.id)] = &srvProcessor{processor: in.process, channel: in, closer: rx.Close}
	gateway.mx.Unlock()
	if gateway.onChannelOpen != nil {
		gateway.onChannelOpen(in)
	}
	return receiveBenchPeer{inbound: registered, root: tx, channel: out, address: addr}
}

func BenchmarkGatewayReceive(b *testing.B) {
	for _, traffic := range []string{"root", "channel", "mixed", "channel-full", "channel-single"} {
		for _, workers := range []int{1, 4} {
			b.Run(fmt.Sprintf("%s/workers=%d", traffic, workers), func(b *testing.B) {
				manager := &receiveBenchManager{input: make(chan *UDPPacket, 256)}
				g := NewGatewayWithNetManager(receiveBenchKey(1000), manager)
				if err := g.StartClient(workers); err != nil {
					b.Fatal(err)
				}
				defer g.Close()
				var delivered atomic.Int64
				peerCount := 16
				if traffic == "channel-single" {
					peerCount = 1
				}
				peers := make([]receiveBenchPeer, peerCount)
				for i := range peers {
					peers[i] = receiveBenchConnect(b, g, i, &delivered)
				}
				// Root packets are limited per source IP, so spread them.
				sources := make([]*net.UDPAddr, 1<<14)
				for i := range sources {
					sources[i] = &net.UDPAddr{IP: net.IPv4(10, 0, byte(i>>8), byte(i)), Port: 1}
				}
				payload := 128
				if traffic == "channel-full" || traffic == "channel-single" {
					payload = 1280
				}
				message := MessageCustom{Data: TestMsg{Data: make([]byte, payload)}}
				b.SetBytes(int64(payload))
				var wireBytes int64
				b.ReportAllocs()
				b.ResetTimer()
				b.StopTimer()
				for base := 0; base < b.N; base += 4096 {
					packets := make([]UDPPacket, min(4096, b.N-base))
					for i := range packets {
						n := base + i
						p := &peers[n%len(peers)]
						seq := int64(n/len(peers) + 1)
						from := p.address
						var wire []byte
						var err error
						if traffic == "root" || traffic == "mixed" && (n/len(peers))%8 == 0 {
							from = sources[n%len(sources)]
							wire, err = p.root.createPacket(seq, message)
						} else {
							wire, err = p.channel.createPacket(seq, message)
						}
						if err != nil {
							b.Fatal(err)
						}
						if len(wire) > MaxMTU {
							b.Fatalf("wire datagram exceeds the ADNL MTU: %d", len(wire))
						}
						wireBytes += int64(len(wire))
						packets[i] = UDPPacket{from: from, data: wire, n: len(wire)}
					}
					manager.pending.Add(len(packets))
					b.StartTimer()
					for i := range packets {
						manager.queues.destination(&packets[i]) <- &packets[i]
					}
					manager.pending.Wait()
					b.StopTimer()
				}
				if got := delivered.Load(); got != int64(b.N) {
					b.Fatalf("delivered %d/%d packets", got, b.N)
				}
				b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "packets/s")
				b.ReportMetric(float64(wireBytes)/b.Elapsed().Seconds()/1e6, "wire-MB/s")
			})
		}
	}
}
