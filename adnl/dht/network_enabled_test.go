package dht

import (
	"context"
	"crypto/ed25519"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/xssnick/tonutils-go/adnl"
	"github.com/xssnick/tonutils-go/tl"
)

func TestDHTSkipsWorkWhileGatewayIsPaused(t *testing.T) {
	gateway := &adnl.Gateway{}
	client := &Client{gateway: gateway}
	server := &Server{Client: client}
	gateway.SetNetworkEnabled(false)
	check := func(err error) {
		t.Helper()
		if !errors.Is(err, adnl.ErrNetworkDisabled) {
			t.Fatalf("paused DHT operation returned %v", err)
		}
	}
	_, _, err := client.FindValue(t.Context(), nil)
	check(err)
	_, _, err = server.FindValue(t.Context(), nil)
	check(err)
	_, _, err = client.Store(t.Context(), nil, nil, 0, nil, nil, 0, nil)
	check(err)
	_, _, err = server.Store(t.Context(), nil, nil, 0, nil, nil, 0, nil)
	check(err)
	check(server.handleQuery(nil, nil))

	gateway.SetNetworkEnabled(true)
	if !client.networkEnabled() || !server.networkEnabled() {
		t.Fatal("DHT stayed paused after gateway resumed")
	}
}

type pausableGateway struct {
	MockGateway
	paused atomic.Bool
}

func (g *pausableGateway) NetworkEnabled() bool                     { return !g.paused.Load() }
func (g *pausableGateway) WaitNetworkEnabled(context.Context) error { return nil }

func TestDHTRefreshIgnoresFailuresOfLocalPause(t *testing.T) {
	for _, pause := range []bool{true, false} {
		gateway := &pausableGateway{}
		gateway.setReg(func(string, ed25519.PublicKey) (adnl.Peer, error) {
			return MockADNL{query: func(context.Context, tl.Serializable, tl.Serializable) error {
				// The network goes down while the query is in flight.
				gateway.paused.Store(pause)
				return context.DeadlineExceeded
			}}, nil
		})
		client, err := NewClient(gateway, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()

		var nodes []*dhtNode
		for i := range 8 {
			desc, err := newCorrectNode(192, 0, 2, byte(1+i), int32(17555+i))
			if err != nil {
				t.Fatal(err)
			}
			node, err := client.addNodeWithStatus(desc, true)
			if err != nil {
				t.Fatal(err)
			}
			atomic.StoreInt64(&node.lastPingAt, 0)
			nodes = append(nodes, node)
		}

		(&Server{Client: client}).refreshNodes()

		want := uint32(1)
		if pause {
			want = 0
		}
		for _, node := range nodes {
			if missed := atomic.LoadUint32(&node.missedPings); missed != want {
				t.Fatalf("pause %v: node has %d missed pings, want %d", pause, missed, want)
			}
		}
	}
}
