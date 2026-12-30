package liteclient

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

type sizeRecordingConn struct {
	net.Conn
	data    io.Reader
	largest int
}

func (c *sizeRecordingConn) Read(p []byte) (int, error) {
	c.largest = max(c.largest, len(p))
	return c.data.Read(p)
}

func TestReadDataGrowsWithReceivedBytes(t *testing.T) {
	const declared = 16 << 20

	silent := &sizeRecordingConn{data: bytes.NewReader(make([]byte, 1000))}
	if _, err := readData(silent, testNoopStream{}, declared); err != io.EOF {
		t.Fatalf("got error %v, want EOF", err)
	}
	if silent.largest > 128<<10 {
		t.Fatalf("reserved %d bytes for 1000 received", silent.largest)
	}

	for _, size := range []int{0, 1000, 128 << 10, 128<<10 + 1, 700_001} {
		want := make([]byte, size)
		for i := range want {
			want[i] = byte(i * 31 >> 3)
		}
		conn := &sizeRecordingConn{data: bytes.NewReader(append(bytes.Clone(want), 1, 2, 3))}
		got, err := readData(conn, testNoopStream{}, uint32(size))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("packet of %d bytes was damaged", size)
		}
	}
}

func TestServerClosesConnectionWithoutCompletePacket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server, client := net.Pipe()
		defer client.Close()

		ctx, cancel := context.WithCancel(t.Context())
		sc := &ServerClient{
			conn:      server,
			wCrypt:    testNoopStream{},
			rCrypt:    testNoopStream{},
			sendQueue: make(chan packetBuffer, 4),
			ctx:       ctx,
			cancel:    cancel,
		}
		defer sc.releaseQueuedPackets()
		done := make(chan struct{})
		go func() {
			NewServer(nil).serve(sc)
			close(done)
		}()

		// Every complete packet, such as a ping, extends the connection.
		for range 3 {
			time.Sleep(serverClientReadTimeout - time.Second)
			ping, err := buildPacketSerialized(TCPPing{RandomID: 1})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = client.Write(ping.data); err != nil {
				t.Fatalf("connection with pings was closed: %v", err)
			}
			ping.release()
		}
		synctest.Wait()

		// A declared size with only a part of the data does not.
		time.Sleep(serverClientReadTimeout / 2)
		if _, err := client.Write([]byte{0, 0, 1, 0, 1, 2, 3}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(serverClientReadTimeout/2 - time.Second)
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("connection was closed before the timeout")
		default:
		}

		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("connection without a complete packet stayed open")
		}
	})
}
