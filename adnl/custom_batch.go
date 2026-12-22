package adnl

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xssnick/tonutils-go/tl"
)

// CustomMessageBatchSender sends independent messages, in order. It returns
// the number accepted before any error. The slice and its contents are
// borrowed only until the method returns. Peer implementations need not
// support batching.
type CustomMessageBatchSender interface {
	SendCustomMessages(ctx context.Context, messages []tl.Serializable) (int, error)
}

// SupportsBatchMessagePointers reports that SendCustomMessages accepts
// pointers to TL structs in place of values. ADNL serializes the complete
// batch before returning, including on the single-packet fallback path.
func (*ADNL) SupportsBatchMessagePointers() bool { return true }

func (p *peerConn) SupportsBatchMessagePointers() bool {
	_, ok := p.client.(*ADNL)
	return ok
}

func (p *peerConn) SendCustomMessages(ctx context.Context, messages []tl.Serializable) (int, error) {
	if sender, ok := p.client.(CustomMessageBatchSender); ok {
		return sender.SendCustomMessages(ctx, messages)
	}
	return sendIndividually(ctx, p.client, messages)
}

func sendIndividually(ctx context.Context, peer Peer, messages []tl.Serializable) (int, error) {
	for i, msg := range messages {
		if err := ctx.Err(); err != nil {
			return i, err
		}
		if err := peer.SendCustomMessage(ctx, msg); err != nil {
			return i, err
		}
	}
	return len(messages), nil
}

type customBatch struct {
	packets [udpBatchSize]syncPacket
	padding [udpBatchSize * 32]byte
}

var customBatchPool = sync.Pool{New: func() any { return new(customBatch) }}

// SendCustomMessages queues up to one UDP batch at a time. Each datagram
// retains its own sequence number, random padding, checksum and encryption.
func (a *ADNL) SendCustomMessages(ctx context.Context, messages []tl.Serializable) (int, error) {
	w, ok := a.writer.(*clientConn)
	if len(messages) < 2 || !ok || w.queue == nil || w.queue.batch == nil {
		return sendIndividually(ctx, a, messages)
	}

	batch := customBatchPool.Get().(*customBatch)
	defer customBatchPool.Put(batch)
	sent := 0
	for sent < len(messages) {
		if err := ctx.Err(); err != nil {
			return sent, err
		}
		n, err := batch.send(ctx, a, w, messages[sent:min(sent+udpBatchSize, len(messages))])
		sent += n
		if err != nil {
			return sent, err
		}
	}
	return sent, nil
}

func (b *customBatch) send(ctx context.Context, a *ADNL, w *clientConn, msgs []tl.Serializable) (int, error) {
	// Choose padding lengths once per batch to allow UDP_SEGMENT. The
	// contents of both padding fields are fresh for every packet.
	if _, err := rand.Read(b.padding[:32*len(msgs)]); err != nil {
		return 0, err
	}
	n1 := 7 + 8*int(b.padding[0]&1)
	n2 := 7 + 8*int(b.padding[16]&1)
	suffixSize := 16 + 1 + n2
	var buildErr error
	n := 0
	for i, msg := range msgs {
		buf := getPacketBuild(64)
		pad := b.padding[i*32:][:32]
		writeChannelPrefix(buf, pad[1:1+n1])
		from := buf.Len()
		if err := appendCustomMessage(buf, msg); err != nil {
			putPacketBuild(buf)
			buildErr = fmt.Errorf("failed to send custom message: %w", err)
			break
		}
		b.packets[i] = syncPacket{owner: buf, buf: buf.Bytes()[from:]}
		n++
		// Avoid staging a whole batch of multipart messages.
		if buf.Len()+suffixSize > MaxMTU {
			break
		}
	}
	if n == 0 {
		return 0, buildErr
	}
	packets := b.packets[:n]
	defer func() {
		for i := range packets {
			packets[i].release()
		}
	}()
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// Never run a TL serializer or wait for a queue slot under lifecycleMx.
	// Root recovery consumes a retry deadline, so leave idle peers to the
	// ordinary path, including its handshake and fragmentation checks.
	a.lifecycleMx.RLock()
	ch := (*Channel)(atomic.LoadPointer(&a.channelPtr))
	last := atomic.LoadInt64(&a.lastReceivedPacket)
	if ch == nil || !ch.ready.Load() || ch.wantConfirm.Load() ||
		(last > 0 && time.Since(time.Unix(0, last)) >= idleReinitSilence) ||
		packets[n-1].owner.Len()+suffixSize > MaxMTU {
		a.lifecycleMx.RUnlock()
		for i, p := range packets {
			if err := ctx.Err(); err != nil {
				return i, err
			}
			if err := a.sendCustomMessage(ctx, p.buf); err != nil {
				return i, err
			}
		}
		return n, buildErr
	}

	seq := atomic.AddInt64(&a.seqno, int64(n)) - int64(n)
	confirm := atomic.LoadInt64(&a.confirmSeqno)
	size := 0
	for i := range packets {
		p := &packets[i]
		pad := b.padding[i*32:][:32]
		writeChannelSuffix(p.owner, seq+int64(i)+1, confirm, pad[17:17+n2])
		data, err := ch.sealPacket(p.owner, len(p.buf), p)
		if err != nil {
			a.lifecycleMx.RUnlock()
			return 0, fmt.Errorf("failed to create channel packet: %w", err)
		}
		size += len(data)
		p.buf = data
	}
	a.lifecycleMx.RUnlock()

	if err := w.writePackets(ctx, packets); err != nil {
		if err == context.Canceled || err == context.DeadlineExceeded {
			return 0, err
		}
		return 0, a.packetWriteError(err)
	}
	clear(packets) // the queue now owns the buffers
	packets = nil  // skip the deferred release loop
	now := time.Now()
	a.stats.outboundPackets.Add(uint64(n))
	a.stats.outboundBytes.Add(uint64(size))
	storeLatestTime(&a.stats.outboundLastPacketAt, now)
	atomic.StoreInt64(&a.respondWithNopAfter, now.Add(respondWithNopDelay).UnixNano())
	return n, buildErr
}

func appendCustomMessage(buf *bytes.Buffer, msg tl.Serializable) error {
	buf.Write(binary.LittleEndian.AppendUint32(buf.AvailableBuffer(), _MessageCustomID))
	return serializeBoxedPayload(buf, msg)
}
