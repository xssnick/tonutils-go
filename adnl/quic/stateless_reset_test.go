package quic

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// powerlessConn is the socket of a host that lost its power: once dark, nothing
// that its gateway still sends leaves it.
type powerlessConn struct {
	net.PacketConn
	dark atomic.Bool
}

func (c *powerlessConn) WriteTo(data []byte, to net.Addr) (int, error) {
	if c.dark.Load() {
		return len(data), nil
	}
	return c.PacketConn.WriteTo(data, to)
}

// doublingConn sends what it sends to a second address too once doubled, as somebody
// could who sees the packets of a connection.
type doublingConn struct {
	net.PacketConn
	second  net.Addr
	doubled atomic.Bool
}

func (c *doublingConn) WriteTo(data []byte, to net.Addr) (int, error) {
	if c.doubled.Load() {
		if _, err := c.PacketConn.WriteTo(data, c.second); err != nil {
			return 0, err
		}
	}
	return c.PacketConn.WriteTo(data, to)
}

// echoGateway serves conn with key until the test ends or somebody closes it, which served
// tells of.
func echoGateway(t *testing.T, key ed25519.PrivateKey, conn net.PacketConn) (g *Gateway, served <-chan error) {
	t.Helper()
	g, err := NewGateway(key)
	if err != nil {
		t.Fatal(err)
	}
	g.SetConnectionHandler(func(peer *Peer) error {
		peer.SetQueryHandler(func(_ context.Context, payload []byte) ([]byte, error) { return payload, nil })
		return nil
	})

	done := make(chan error, 1)
	go func() { done <- g.Serve(conn) }()
	t.Cleanup(func() {
		_ = g.Close()
		_ = conn.Close()
	})

	// A gateway that dials before it serves dials from a socket of its own.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err = g.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	return g, done
}

func listenUDP(t *testing.T, addr string) net.PacketConn {
	t.Helper()
	conn, err := net.ListenPacket("udp4", addr)
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// echoes asks over the path and requires the answer.
func echoes(t *testing.T, path *Peer) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if answer, err := path.Query(ctx, []byte("ping"), 0); err != nil || !bytes.Equal(answer, []byte("ping")) {
		t.Fatalf("answer %q, %v", answer, err)
	}
}

func dialEcho(t *testing.T, from *Gateway, to ed25519.PublicKey, addr string) *Peer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path, err := from.DialDefault(ctx, to, addr)
	if err != nil {
		t.Fatal(err)
	}
	echoes(t, path)
	return path
}

// A host that loses its power closes no connection, and its peers go on sending into those
// of before. Once it is back it answers them with a stateless reset, so they drop such a
// connection at once and not after the idle timeout, whoever dialed it.
func TestGatewayResetsConnectionsOfItsFormerProcess(t *testing.T) {
	for name, hostDials := range map[string]bool{"the peer dialed": false, "the host dialed": true} {
		t.Run(name, func(t *testing.T) {
			hostKey := mustKey(t)
			conn := &powerlessConn{PacketConn: listenUDP(t, "127.0.0.1:0")}
			former, served := echoGateway(t, hostKey, conn)

			peerConn := listenUDP(t, "127.0.0.1:0")
			peer, _ := echoGateway(t, mustKey(t), peerConn)
			if hostDials {
				dialEcho(t, former, peer.PublicKey(), peerConn.LocalAddr().String())
			} else {
				dialEcho(t, peer, former.PublicKey(), conn.LocalAddr().String())
			}
			path := peer.Peer(peer.PublicKey(), former.PublicKey())
			lost := make(chan struct{})
			path.SetDisconnectHandler(func(*Peer) { close(lost) })
			echoes(t, path)

			conn.dark.Store(true)
			_ = former.Close()
			_ = conn.Close()
			<-served
			echoGateway(t, hostKey, listenUDP(t, conn.LocalAddr().String()))

			// Far less than the idle timeout of a connection.
			deadline := time.After(5 * time.Second)
			for waiting := true; waiting; {
				ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
				_, _ = path.Query(ctx, []byte("ping"), 0)
				cancel()
				select {
				case <-lost:
					waiting = false
				case <-deadline:
					t.Fatal("the peer still holds the connection of before")
				default:
				}
			}
			dialEcho(t, peer, former.PublicKey(), conn.LocalAddr().String())
		})
	}
}

// Servers at several addresses may have one identity. What a peer sends to one of them,
// another one does not know, and its resets must not end the connection.
func TestGatewayResetsNoConnectionOfAnotherServerOfItsIdentity(t *testing.T) {
	key := mustKey(t)
	conn, other := listenUDP(t, "127.0.0.1:0"), listenUDP(t, "127.0.0.1:0")
	host, _ := echoGateway(t, key, conn)
	echoGateway(t, key, other)

	peerConn := &doublingConn{PacketConn: listenUDP(t, "127.0.0.1:0"), second: other.LocalAddr()}
	peer, _ := echoGateway(t, mustKey(t), peerConn)
	path := dialEcho(t, peer, host.PublicKey(), conn.LocalAddr().String())
	path.SetDisconnectHandler(func(*Peer) { t.Error("another server ended the connection") })
	peerConn.doubled.Store(true)
	for range 100 {
		echoes(t, path)
	}
	path.SetDisconnectHandler(nil)

	// Whoever knows the key of a server can end its connections, so it comes from a secret.
	if addr := conn.LocalAddr(); *host.server.statelessResetKey(addr) == *peer.server.statelessResetKey(addr) {
		t.Error("another identity has the same key")
	}
}
