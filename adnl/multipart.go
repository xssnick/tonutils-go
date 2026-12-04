package adnl

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// Incomplete messages reserve their declared payload before allocation. Both
// byte and entry budgets are shared by every peer of one gateway, including
// peers that have not established a channel yet.
const (
	maxIncompleteMultipartMessages = 16
	maxPeerMultipartBytes          = 64 << 10
	maxGatewayMultipartBytes       = 8 << 20
	maxGatewayMultipartMessages    = 4096
	multipartLifetime              = 7 * time.Second
	multipartSweepInterval         = time.Second
)

var errMultipartIncomplete = errors.New("multipart message incomplete")

type multipartPeer struct {
	messages map[[32]byte]*partitionedMessage
	bytes    int
}

type multipartReceiver struct {
	mu        sync.Mutex
	peers     map[*ADNL]*multipartPeer
	bytes     int
	messages  int
	nextSweep time.Time
	closed    bool
}

// add returns only complete messages. An incomplete but valid fragment returns
// errMultipartIncomplete; it remains charged until completion, expiry or close.
func (r *multipartReceiver) add(owner *ADNL, part MessagePart, now time.Time) (*partitionedMessage, error) {
	if len(part.Hash) != 32 || part.TotalSize <= 0 || part.TotalSize > HugePacketMaxSz ||
		part.Offset < 0 || len(part.Data) == 0 || int64(part.Offset)+int64(len(part.Data)) > int64(part.TotalSize) {
		return nil, errors.New("invalid multipart fragment")
	}
	hash := [32]byte(part.Hash)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || owner.closerCtx.Err() != nil {
		return nil, errors.New("multipart receiver closed")
	}
	r.expireLocked(now)
	peer := r.peers[owner]
	var message *partitionedMessage
	if peer != nil {
		message = peer.messages[hash]
	}
	if message != nil && len(message.buf) != int(part.TotalSize) {
		r.removeLocked(owner, peer, hash)
		return nil, errors.New("multipart message size changed")
	}
	if message == nil {
		if peer != nil && len(peer.messages) >= maxIncompleteMultipartMessages {
			return nil, errors.New("too many incomplete messages")
		}
		size := int(part.TotalSize)
		if peer != nil && peer.bytes+size > maxPeerMultipartBytes {
			return nil, errors.New("peer multipart byte budget exceeded")
		}
		if r.messages >= maxGatewayMultipartMessages || r.bytes+size > maxGatewayMultipartBytes {
			return nil, errors.New("gateway multipart budget exceeded")
		}
		// All input and resource checks precede the buffer and table allocations.
		message = newPartitionedMessage(part.TotalSize)
		message.startedAt = now
		if peer == nil {
			peer = &multipartPeer{messages: make(map[[32]byte]*partitionedMessage)}
			if r.peers == nil {
				r.peers = make(map[*ADNL]*multipartPeer)
			}
			r.peers[owner] = peer
		}
		peer.messages[hash] = message
		peer.bytes += size
		r.bytes += size
		r.messages++
	}
	complete, err := message.AddPart(part.Offset, part.Data)
	if err != nil {
		r.removeLocked(owner, peer, hash)
		return nil, fmt.Errorf("add multipart fragment: %w", err)
	}
	if !complete {
		return nil, errMultipartIncomplete
	}
	// Complete payloads move to the bounded receive workers, not a retained table.
	r.removeLocked(owner, peer, hash)
	return message, nil
}

func (r *multipartReceiver) removeLocked(owner *ADNL, peer *multipartPeer, hash [32]byte) {
	message := peer.messages[hash]
	delete(peer.messages, hash)
	size := len(message.buf)
	peer.bytes -= size
	r.bytes -= size
	r.messages--
	if len(peer.messages) == 0 {
		delete(r.peers, owner)
	}
}

func (r *multipartReceiver) expire(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expireLocked(now)
}

func (r *multipartReceiver) expireLocked(now time.Time) {
	// A full table must not turn every rejected fragment into a global scan.
	if now.Before(r.nextSweep) {
		return
	}
	r.nextSweep = now.Add(multipartSweepInterval)
	for owner, peer := range r.peers {
		for hash, message := range peer.messages {
			if !now.Before(message.startedAt.Add(multipartLifetime)) {
				r.removeLocked(owner, peer, hash)
			}
		}
	}
}

func (r *multipartReceiver) drop(owner *ADNL) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if peer := r.peers[owner]; peer != nil {
		r.bytes -= peer.bytes
		r.messages -= len(peer.messages)
		delete(r.peers, owner)
	}
}

func (r *multipartReceiver) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	r.peers = nil
	r.bytes, r.messages = 0, 0
}
