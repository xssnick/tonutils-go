package adnl

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestGatewayResumeWakesOverdueMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &Gateway{}
		g.SetNetworkEnabled(false)
		woken := make(chan error, 2)
		go func() { woken <- g.WaitNetworkEnabled(t.Context()) }()
		go func() { woken <- g.WaitNetworkEnabled(t.Context()) }()
		synctest.Wait()
		g.SetNetworkEnabled(false)
		if len(woken) != 0 {
			t.Fatal("maintenance resumed before the network was enabled")
		}
		g.SetNetworkEnabled(true)
		for range 2 {
			if err := <-woken; err != nil {
				t.Fatal(err)
			}
		}
		g.SetNetworkEnabled(false)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := g.WaitNetworkEnabled(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled maintenance returned %v", err)
		}
	})
}

func TestGatewayPauseResumeUDP(t *testing.T) {
	serverKey, serverPrivate, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, clientPrivate, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	server, client := NewGateway(serverPrivate), NewGateway(clientPrivate)
	defer server.Close()
	defer client.Close()
	server.SetNetworkEnabled(false)
	if err := server.StartServer("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	if err := client.StartClient(); err != nil {
		t.Fatal(err)
	}
	addr := server.reader.(*SingleNetManager).conn.LocalAddr().String()
	peer, err := client.RegisterClient(addr, serverKey)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()

	expectDropped := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := peer.Ping(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ping to paused server: %v", err)
		}
	}
	expectDropped()
	server.mx.RLock()
	count := len(server.peers)
	server.mx.RUnlock()
	if count != 0 {
		t.Fatal("paused server registered a new peer")
	}
	server.SetNetworkEnabled(true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := peer.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	client.SetNetworkEnabled(false)
	if _, err := peer.Ping(ctx); !errors.Is(err, ErrNetworkDisabled) {
		t.Fatalf("ping from paused client: %v", err)
	}
	client.SetNetworkEnabled(true)
	server.SetNetworkEnabled(false)
	expectDropped()
	server.SetNetworkEnabled(true)
	if _, err := peer.Ping(ctx); err != nil {
		t.Fatalf("ping after resume: %v", err)
	}
}

func TestGatewayPauseRejectsBatchesAndDiscardsQueuedPackets(t *testing.T) {
	conn := newBatchTestPacketConn()
	queue := newBatchTestSyncConn(conn, &batchTestConn{}, 1)
	client := queuedBatchClient(queue, conn.LocalAddr())
	g := client.peer.server
	g.reader = &SingleNetManager{conn: queue}
	g.SetNetworkEnabled(false)
	packets := queuedBatchPackets(3)
	if err := client.writePackets(t.Context(), packets); !errors.Is(err, ErrNetworkDisabled) {
		t.Fatalf("paused UDP batch: %v", err)
	}
	if !queue.writeQueued(packets) {
		t.Fatal("isolation closed the shared socket")
	}
	for i := range packets {
		if packets[i].owner != nil || packets[i].buf != nil {
			t.Fatal("queued packet retained during isolation")
		}
	}
}
