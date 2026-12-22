package adnl

import (
	"bytes"
	"context"
	"errors"
	"net"
	"runtime"
	"sync"
	"time"
)

const (
	udpBatchSize   = 32
	udpBatchTarget = 8
	udpBatchWait   = 50 * time.Microsecond
)

type morePacketsKey struct{}

// WithMorePackets hints that another custom message will follow immediately.
// Use the original context on the last send of a burst. The native Linux UDP
// writer may briefly wait for more datagrams, even if the burst ends early.
// Each call still enqueues its own packet and reports its own errors.
func WithMorePackets(ctx context.Context) context.Context {
	if runtime.GOOS != "linux" {
		return ctx
	}
	return context.WithValue(ctx, morePacketsKey{}, true)
}

// One reader and one writer own the batch descriptors. Receive buffers are
// separate pooled packets: publishing one transfers it to the gateway until
// NetManager.Free, while the descriptor slot is refilled with another buffer.
type packetBatchConn interface {
	readBatch(packets []*UDPPacket) (int, error)
	writeBatch(packets []syncPacket) (int, error)
}

func readUDPPackets(ctx context.Context, conn net.PacketConn, batch packetBatchConn, pool *sync.Pool, deliver func([]*UDPPacket) int) {
	var slots [udpBatchSize]*UDPPacket
	count := 1
	if batch != nil {
		count = len(slots)
	}
	packets := slots[:count]

	defer func() {
		for _, p := range packets {
			if p != nil {
				p.from = nil
				p.n = 0
				pool.Put(p)
			}
		}
	}()

	for {
		for i, p := range packets {
			if p == nil {
				packets[i] = pool.Get().(*UDPPacket)
			}
		}

		var n int
		var err error
		if batch != nil {
			n, err = batch.readBatch(packets)
		} else {
			p := packets[0]
			p.n, p.from, err = conn.ReadFrom(p.data)
			if err == nil {
				n = 1
			}
		}

		for i := 0; i < n; {
			if packets[i].n < 64 {
				i++
				continue
			}
			// Only the accepted prefix changes ownership. A full queue
			// drops the head without consuming packets for another route.
			accepted := deliver(packets[i:n])
			clear(packets[i : i+accepted])
			i += max(1, accepted)
		}

		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			if Logger != nil {
				Logger("failed to read packet:", err)
			}
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// Only gateways with a separate root queue can accept grouped channel
// traffic. Public NetManager readers still receive individual datagrams.
type udpRoute struct {
	queue chan *UDPPacket
	group bool
}

func (r udpRoute) publish(packets []*UDPPacket) int {
	first := packets[0]
	n := 1
	// Dispatch a GRO run to one worker without waiting for further reads.
	// UDP can merge traffic for different ADNL channels on the same socket.
	// Under backlog revert to singles, limiting extra queued buffers to
	// at most one queue capacity or 32 runs, whichever is smaller.
	if r.group && first.groMore && len(r.queue) < min(udpBatchSize, cap(r.queue)/udpBatchSize) {
		for n < len(packets) && packets[n-1].groMore {
			p := packets[n]
			if p.n != first.n || !bytes.Equal(first.data[:32], p.data[:32]) {
				break
			}
			packets[n-1].next = p
			n++
		}
	}
	select {
	case r.queue <- first:
		return n
	default:
		for _, p := range packets[:n-1] {
			p.next = nil
		}
		return 0
	}
}
