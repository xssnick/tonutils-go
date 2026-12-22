package adnl

import (
	"context"
	"crypto/ed25519"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/xssnick/tonutils-go/tl"
)

// BenchmarkADNLQueuedCustomMessage includes queue handoff and the native UDP
// writer, including its batch implementation on systems that support it.
func BenchmarkADNLQueuedCustomMessage(b *testing.B) {
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		b.Fatal(err)
	}
	defer receiver.Close()

	manager := NewSingleNetReader(func(addr string) (net.PacketConn, error) {
		conn, err := net.ListenPacket("udp4", addr)
		if err != nil {
			return nil, err
		}
		return NewSyncConn(conn, 128), nil
	})
	g := NewGatewayWithNetManager(ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize)), manager)
	if err = g.StartServer("127.0.0.1:0"); err != nil {
		b.Fatal(err)
	}
	defer g.Close()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		b.Fatal(err)
	}
	p, err := g.RegisterClient(receiver.LocalAddr().String(), pub)
	if err != nil {
		b.Fatal(err)
	}
	a := p.(*peerConn).client.(*ADNL)
	ch := &Channel{adnl: a, key: g.key}
	if err := ch.setup(pub); err != nil {
		b.Fatal(err)
	}
	atomic.StorePointer(&a.channelPtr, unsafe.Pointer(ch))
	for _, n := range []int{64, 836} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			var payload tl.Serializable = tl.Raw(make([]byte, n))
			b.ReportAllocs()
			b.SetBytes(int64(n))
			b.ResetTimer()
			for range b.N {
				if err := a.SendCustomMessage(context.Background(), payload); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
