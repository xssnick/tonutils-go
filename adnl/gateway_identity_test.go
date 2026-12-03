package adnl

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
)

func TestGatewayRegisterClientIdentityThenAddress(t *testing.T) {
	_, local, _ := ed25519.GenerateKey(rand.Reader)
	key, _, _ := ed25519.GenerateKey(rand.Reader)
	g := NewGateway(local)
	g.SetAddressList(nil)
	defer closeGatewayPeersForTest(g)
	peer, err := g.RegisterClientIdentity(key)
	if err != nil {
		t.Fatal(err)
	}
	if peer.RemoteAddr() != "" {
		t.Fatal(peer.RemoteAddr())
	}
	if err = peer.SendNop(context.Background()); !errors.Is(err, ErrNoUDPAddress) {
		t.Fatalf("send without UDP: %v", err)
	}
	route, err := g.RegisterClient("127.0.0.1:3307", key)
	if err != nil || route != peer || route.RemoteAddr() != "127.0.0.1:3307" {
		t.Fatalf("updated route %v, error %v", route, err)
	}
	same, err := g.RegisterClientIdentity(key)
	if err != nil || same.RemoteAddr() != route.RemoteAddr() {
		t.Fatalf("lost UDP endpoint: %v", err)
	}
}
