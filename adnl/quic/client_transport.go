package quic

import (
	"context"
	"fmt"
	"net"

	quicgo "github.com/xssnick/quic-go-ton"
)

// clientTransport is the single client-only UDP transport owned by a Gateway
// that dialed before entering server mode.
type clientTransport struct {
	pc        net.PacketConn
	tr        *quicgo.Transport
	quicConf  *quicgo.Config
	maxObject int64
}

func (g *Gateway) newClientTransport() (*clientTransport, error) {
	pc, err := net.ListenPacket("udp", ":0")
	if err != nil {
		return nil, fmt.Errorf("quic: open client UDP socket: %w", err)
	}

	return &clientTransport{
		pc:        pc,
		tr:        &quicgo.Transport{Conn: g.filterPacketConn(pc)},
		quicConf:  defaultQUICConfig(g.limits),
		maxObject: g.limits.MaxObjectSize,
	}, nil
}

func (t *clientTransport) dialIdentity(ctx context.Context, addr string, local Identity, expectedPeer adnlID) (*Client, error) {
	return dialOn(ctx, t.tr, t.quicConf, addr, local, expectedPeer, t.maxObject)
}

func (t *clientTransport) close() error {
	trErr := t.tr.Close()
	pcErr := t.pc.Close()
	if trErr != nil {
		return trErr
	}
	return pcErr
}
