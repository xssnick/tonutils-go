package rldp

import (
	"errors"
	"sync"

	"github.com/xssnick/raptorq"
)

// repairEncoder borrows the payload it was created or reset with.
type repairEncoder interface {
	ResetView(data []byte) error
	GenSymbolInto(dst []byte, id uint32) error
	// GenRepairSymbolsInto always starts at the first repair ID.
	GenRepairSymbolsInto(dst []byte) error
}

type idleEncoder struct {
	size       int
	symbolSize uint32
	enc        repairEncoder
}

// Bound both the number of retained matrices and their total input size
// across all peers. Reset requires the exact same block and symbol sizes.
type encoderPool struct {
	mx    sync.Mutex
	idle  [16]idleEncoder
	count int
	bytes int
}

const maxIdleEncoderBytes = 8 << 20

var outboundEncoders encoderPool

func (pool *encoderPool) take(size int, symbolSize uint32) repairEncoder {
	pool.mx.Lock()
	defer pool.mx.Unlock()

	for i := pool.count - 1; i >= 0; i-- {
		e := pool.idle[i]
		if e.size == size && e.symbolSize == symbolSize {
			pool.count--
			pool.idle[i] = pool.idle[pool.count]
			pool.idle[pool.count] = idleEncoder{}
			pool.bytes -= size
			return e.enc
		}
	}
	return nil
}

func (pool *encoderPool) put(size int, symbolSize uint32, enc repairEncoder) {
	if size > maxIdleEncoderBytes {
		return
	}

	pool.mx.Lock()
	defer pool.mx.Unlock()

	for pool.count == len(pool.idle) || pool.bytes+size > maxIdleEncoderBytes {
		pool.bytes -= pool.idle[0].size
		pool.count--
		copy(pool.idle[:], pool.idle[1:pool.count+1])
		pool.idle[pool.count] = idleEncoder{}
	}
	pool.idle[pool.count] = idleEncoder{size, symbolSize, enc}
	pool.count++
	pool.bytes += size
}

// Each symbol passed to an ADNL implementation must stay valid even if it
// queues the message. Give repairs distinct slices of a batch
// allocation. Only the immutable payload is shared with the encoder.
type symbolBatch struct {
	end    uint32
	prefix []byte // immutable repairs starting at K for this send only
	buf    []byte // storage for individually generated repairs
}

func (b *symbolBatch) next(id, size uint32) []byte {
	if len(b.buf) == 0 {
		b.buf = make([]byte, int(min(b.end-id, 32))*int(size))
	}
	dst := b.buf[:size:size]
	b.buf = b.buf[size:]
	return dst
}

var errPartRetired = errors.New("outbound part retired")

func (p *activeTransferPart) symbol(id uint32, batch *symbolBatch) ([]byte, error) {
	if p.payload == nil {
		// Round-robin has its own source repetition rules.
		return p.roundRobin.GenSymbol(id), nil
	}

	size := p.fecSymbolSize
	if id < p.fecSymbolsCount {
		start := int(id) * int(size)
		end := start + int(size)
		if end <= len(p.payload) {
			return p.payload[start:end:end], nil
		}

		// The tail can be the only non-aligned source in this part.
		dst := make([]byte, size)
		copy(dst, p.payload[start:])
		return dst, nil
	}

	// Only repair symbols need the RaptorQ solve. Complete, cancellation or
	// timeout may retire this part while the sender holds a snapshot of it.
	p.encoderMx.Lock()
	data, err := p.repairSymbol(id, batch)
	p.encoderMx.Unlock()

	if p.retired() {
		// releaseEncoder does not wait for a solve in progress. When it gave up
		// on the lock above, the encoder is ours to return.
		p.releaseEncoder()
	}
	return data, err
}

func (p *activeTransferPart) retired() bool {
	return p.transfer.terminal.Load() || p.transfer.getCurrentPart() != p
}

// repairSymbol must be called with encoderMx held.
func (p *activeTransferPart) repairSymbol(id uint32, batch *symbolBatch) ([]byte, error) {
	if p.retired() {
		return nil, errPartRetired
	}

	size := p.fecSymbolSize
	if p.encoder == nil {
		enc, err := acquireRepairEncoder(p.payload, size)
		if err != nil {
			return nil, err
		}
		p.encoder = enc

		// The pacing grant is known up to batch.end. Prepare at most one
		// transport batch, and only on the first use of this part's encoder.
		// A partial write or retry must resume at the requested ID.
		if id == p.fecSymbolsCount {
			prefix := make([]byte, int(min(batch.end-id, 32))*int(size))
			if err := enc.GenRepairSymbolsInto(prefix); err != nil {
				return nil, err
			}
			batch.prefix = prefix
		}
	}

	if off := uint64(id-p.fecSymbolsCount) * uint64(size); off < uint64(len(batch.prefix)) {
		end := off + uint64(size)
		return batch.prefix[off:end:end], nil
	}

	dst := batch.next(id, size)
	if err := p.encoder.GenSymbolInto(dst, id); err != nil {
		return nil, err
	}
	return dst, nil
}

func acquireRepairEncoder(payload []byte, size uint32) (repairEncoder, error) {
	if enc := outboundEncoders.take(len(payload), size); enc != nil {
		return enc, enc.ResetView(payload)
	}
	return raptorq.NewRaptorQ(size).CreateEncoderView(payload)
}

// releaseEncoder must be called after the part is retired. It runs under the
// receive path, so it never waits for a solve that nobody needs anymore: the
// holder of the lock checks for retirement once it is done.
func (p *activeTransferPart) releaseEncoder() {
	if p.payload == nil || !p.encoderMx.TryLock() {
		return
	}
	enc := p.encoder
	p.encoder = nil
	p.encoderMx.Unlock()
	if enc == nil {
		return
	}

	// The borrowed part could pin the whole multipart buffer in the pool,
	// exceeding its input budget even with a capacity-limited slice.
	if uint64(len(p.payload)) < p.transfer.totalSize {
		return
	}
	outboundEncoders.put(len(p.payload), p.fecSymbolSize, enc)
}
