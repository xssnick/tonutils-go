//go:build linux

package adnl

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"slices"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
)

type offloadSocket struct {
	udpBatchSocket
	write func([]ipv4.Message) (int, error)
}

func (s offloadSocket) WriteBatch(ms []ipv4.Message, flags int) (int, error) {
	return s.write(ms)
}

func TestUDPGSOSegmentsAndPartialFallback(t *testing.T) {
	a := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1000}
	a2 := *a
	b := &net.UDPAddr{IP: a.IP, Port: 1001}
	var packets []syncPacket
	for i, size := range []int{900, 900, 892, 904, 904, 904, 908} {
		dst := a
		if i == 1 {
			dst = &a2
		} else if i >= 5 {
			dst = b
		}
		packets = append(packets, syncPacket{addr: dst, buf: bytes.Repeat([]byte{byte(i)}, size)})
	}

	call := 0
	batch := &udpPacketBatchConn{gso: true}
	batch.conn = offloadSocket{write: func(ms []ipv4.Message) (int, error) {
		call++
		if call == 1 {
			if len(ms) != 4 || ms[0].Addr != a || ms[1].Addr != a || ms[2].Addr != b || ms[3].Addr != b {
				t.Fatalf("invalid GSO grouping: %d messages", len(ms))
			}
			for i, count := range []int{3, 2, 1, 1} {
				if len(ms[i].Buffers) != count {
					t.Fatalf("message %d: %d segments", i, len(ms[i].Buffers))
				}
				if count == 1 {
					if ms[i].OOB != nil {
						t.Fatal("plain packet with UDP_SEGMENT")
					}
					continue
				}
				h, data, _, err := unix.ParseOneSocketControlMessage(ms[i].OOB)
				if err != nil || h.Level != unix.IPPROTO_UDP || h.Type != unix.UDP_SEGMENT ||
					len(data) != 2 || int(binary.NativeEndian.Uint16(data)) != len(ms[i].Buffers[0]) {
					t.Fatalf("invalid UDP_SEGMENT: %v, data %x, err %v", h, data, err)
				}
			}
			// Completed the first 3 datagrams, failed the next GSO message.
			return 1, &net.OpError{Op: "write", Err: unix.EIO}
		}
		if call != 2 || len(ms) != 4 {
			t.Fatalf("retry #%d: %d messages", call, len(ms))
		}
		for i, m := range ms {
			if m.OOB != nil || len(m.Buffers) != 1 || !bytes.Equal(m.Buffers[0], packets[3+i].buf) {
				t.Fatalf("bad fallback packet %d", i)
			}
		}
		return 2, nil
	}}

	n, err := batch.writeBatch(packets)
	if n != 5 || err != nil || call != 2 || batch.gso {
		t.Fatalf("partial write: n=%d err=%v calls=%d gso=%v", n, err, call, batch.gso)
	}
	for i := range batch.tx {
		if batch.txBuffers[i] != nil || batch.tx[i].Buffers != nil || batch.tx[i].Addr != nil || batch.tx[i].OOB != nil {
			t.Fatal("writer retained a buffer after fallback")
		}
	}
}

func TestUDPGSORouteErrorKeepsSegmentation(t *testing.T) {
	small := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
	other := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2}
	pair := func(dst *net.UDPAddr) []syncPacket {
		p := syncPacket{addr: dst, buf: make([]byte, 1400)}
		return []syncPacket{p, p}
	}

	for _, tc := range []struct {
		err  error
		keep bool
	}{
		{unix.EINVAL, true},
		{unix.EMSGSIZE, true},
		{unix.EIO, false},
		{unix.EOPNOTSUPP, false},
	} {
		var sizes []int
		b := &udpPacketBatchConn{gso: true}
		b.conn = offloadSocket{write: func(ms []ipv4.Message) (int, error) {
			sizes = append(sizes, len(ms))
			if ms[0].Addr == small && ms[0].OOB != nil {
				return -1, &net.OpError{Op: "write", Err: tc.err}
			}
			return len(ms), nil
		}}
		for _, dst := range []*net.UDPAddr{small, other} {
			if n, err := b.writeBatch(pair(dst)); n != 2 || err != nil {
				t.Fatalf("%v: sent %d, err %v", tc.err, n, err)
			}
		}

		// One rejected aggregate, two plain datagrams, then the other peer.
		want := []int{1, 2, 2}
		if tc.keep {
			want[2] = 1
		}
		if !slices.Equal(sizes, want) || b.gso != tc.keep {
			t.Fatalf("%v: batches %v, gso %v, want %v, %v", tc.err, sizes, b.gso, want, tc.keep)
		}
	}
}

func TestUDPGSOFailureAndBounds(t *testing.T) {
	dst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
	p := syncPacket{addr: dst, buf: make([]byte, 33000)}
	if udpSegmentCount([]syncPacket{p, p}) != 1 {
		t.Fatal("aggregate exceeds IP length")
	}
	p.buf = p.buf[:100]
	if udpSegmentCount([]syncPacket{p, {addr: dst}}) != 1 {
		t.Fatal("empty datagram must not disappear")
	}

	calls := 0
	b := &udpPacketBatchConn{gso: true}
	b.conn = offloadSocket{write: func(ms []ipv4.Message) (int, error) {
		calls++
		return -1, net.ErrClosed
	}}
	if n, err := b.writeBatch([]syncPacket{p, p}); n != 0 || !errors.Is(err, net.ErrClosed) || calls != 1 {
		t.Fatalf("closed socket was retried: %d, %v, calls %d", n, err, calls)
	}
}

func TestUDPGROSplitAcrossReads(t *testing.T) {
	b := &udpGROBatch{count: 3, err: net.ErrClosed}
	dst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
	for i, payload := range []string{"aaaabbbbcc", "dd", "eeeee"} {
		b.bufs[i][0] = []byte(payload)
		b.msgs[i] = ipv4.Message{Addr: dst, N: len(payload)}
	}
	oob := b.oob[0][:unix.CmsgSpace(4)]
	h := (*unix.Cmsghdr)(unsafe.Pointer(&oob[0]))
	h.SetLen(unix.CmsgLen(4))
	h.Level, h.Type = unix.IPPROTO_UDP, unix.UDP_GRO
	binary.NativeEndian.PutUint32(oob[unix.CmsgLen(0):], 4)
	b.msgs[0].OOB, b.msgs[0].NN = oob, len(oob)

	// The same aggregate spans reads, followed by a normal and an oversized
	// datagram. No read may refer into the scratch space after publishing.
	for i, expected := range []string{"aaaa", "bbbb", "cc", "dd", ""} {
		slots := batchTestReceiveSlots(1, 4)
		n, err := b.read(nil, slots)
		if n != 1 || (i < 4 && err != nil) || (i == 4 && !errors.Is(err, net.ErrClosed)) ||
			slots[0].groMore != (i < 2) || slots[0].from != dst || string(slots[0].data[:slots[0].n]) != expected {
			t.Fatalf("read %d: n=%d, err=%v, payload=%q", i, n, err, slots[0].data[:slots[0].n])
		}
		clear(slots[0].data)
	}
	if string(b.bufs[0][0]) != "aaaabbbbcc" {
		t.Fatal("receiver modified GRO scratch")
	}

	for _, flag := range []int{unix.MSG_TRUNC, unix.MSG_CTRUNC} {
		if udpGROSize(&ipv4.Message{Flags: flag, N: 1024}) != 0 {
			t.Fatalf("truncated message accepted: %d", flag)
		}
	}
	for _, size := range []uint32{0, 11} {
		binary.NativeEndian.PutUint32(oob[unix.CmsgLen(0):], size)
		if udpGROSize(&b.msgs[0]) != 0 {
			t.Fatalf("invalid UDP_GRO size accepted: %d", size)
		}
	}
}

func TestSyncConnReadFromPreservesUDPBoundaries(t *testing.T) {
	sender := listenBatchTestUDP(t, "udp4", "127.0.0.1:0")
	socket := listenBatchTestUDP(t, "udp4", "127.0.0.1:0")
	receiver := NewSyncConn(socket, 4)
	t.Cleanup(func() { _ = receiver.Close() })
	tx := newPacketBatchConn(sender)
	var packets []syncPacket
	for i := range 3 {
		packets = append(packets, syncPacket{addr: socket.LocalAddr(), buf: bytes.Repeat([]byte{byte(i)}, 900)})
	}
	if n, err := tx.writeBatch(packets); n != len(packets) || err != nil {
		t.Fatalf("write: %d, %v", n, err)
	}
	buf := make([]byte, 4096)
	for _, pkt := range packets {
		n, _, err := receiver.ReadFrom(buf)
		if err != nil || !bytes.Equal(buf[:n], pkt.buf) {
			t.Fatalf("standalone ReadFrom returned %d bytes: %v", n, err)
		}
	}
}

func BenchmarkUDPBatchOffload(b *testing.B) {
	for _, sizes := range []struct {
		name string
		step int
	}{{"Uniform", 0}, {"Variable", 8}} {
		for _, mode := range []string{"mmsg", "GSO", "GSO_GRO"} {
			b.Run(sizes.name+"/"+mode, func(b *testing.B) {
				sender := listenBatchTestUDP(b, "udp4", "127.0.0.1:0")
				receiver := listenBatchTestUDP(b, "udp4", "127.0.0.1:0")
				tx := newPacketBatchConn(sender).(*udpPacketBatchConn)
				rx := newPacketBatchConn(receiver).(*udpPacketBatchConn)
				if mode == "mmsg" {
					tx.gso = false
				} else if !tx.gso {
					b.Skip("UDP_SEGMENT unavailable")
				}
				rx.reader = nil
				if mode == "GSO_GRO" {
					rx.gro = enableUDPGRO(receiver)
					if rx.gro == nil {
						b.Skip("UDP_GRO unavailable")
					}
				}

				deadline := time.Now().Add(time.Minute)
				_ = sender.SetDeadline(deadline)
				_ = receiver.SetDeadline(deadline)
				_ = receiver.SetReadBuffer(1 << 20)
				slots := batchTestReceiveSlots(udpBatchSize, 2048)
				packets := make([]syncPacket, udpBatchSize)
				var total int64
				for i := range packets {
					size := 968 + sizes.step*([8]int{1, 2, 1, 1, 0, 2, 0, 1}[i%8])
					packets[i] = syncPacket{addr: receiver.LocalAddr(), buf: bytes.Repeat([]byte{byte(i)}, size)}
					total += int64(size)
				}
				b.SetBytes(total)
				b.ReportAllocs()
				for b.Loop() {
					for i := 0; i < len(packets); {
						n, err := tx.writeBatch(packets[i:])
						if err != nil || n == 0 {
							b.Fatalf("send: %d, %v", n, err)
						}
						i += n
					}
					for i := 0; i < len(packets); {
						n, err := rx.readBatch(slots)
						if err != nil || n == 0 {
							b.Fatalf("receive: %d, %v", n, err)
						}
						for _, p := range slots[:n] {
							if p.n != len(packets[i].buf) || p.data[0] != byte(i) {
								b.Fatalf("packet %d has wrong length or order", i)
							}
							i++
						}
					}
				}
				if mode != "mmsg" && !tx.gso {
					b.Skip("UDP_SEGMENT unavailable on loopback")
				}
			})
		}
	}
}
