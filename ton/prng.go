package ton

import (
	"crypto/sha512"
	"encoding/binary"
	"math/bits"
)

type ValidatorSetPRNG struct {
	// The first 32 bytes are a big-endian counter. The shard, workchain and
	// catchain sequence number stay fixed for the entire stream.
	input [48]byte
	hash  [sha512.Size]byte
	pos   int
}

func NewValidatorSetPRNG(shard int64, workchain int32, catchainSeqno uint32, seed []byte) *ValidatorSetPRNG {
	if len(seed) != 0 && len(seed) != 32 {
		panic("invalid seed len")
	}

	r := new(ValidatorSetPRNG)
	copy(r.input[:32], seed)
	binary.BigEndian.PutUint64(r.input[32:], uint64(shard))
	binary.BigEndian.PutUint32(r.input[40:], uint32(workchain))
	binary.BigEndian.PutUint32(r.input[44:], catchainSeqno)
	return r
}

func (r *ValidatorSetPRNG) NextUint64() uint64 {
	if r.pos == 0 {
		r.hash = sha512.Sum512(r.input[:])
		for i := 31; i >= 0; i-- {
			r.input[i]++
			if r.input[i] != 0 {
				break
			}
		}
	}

	pos := r.pos
	r.pos = (pos + 8) % len(r.hash)
	return binary.BigEndian.Uint64(r.hash[pos:])
}

func (r *ValidatorSetPRNG) NextRanged(rg uint64) uint64 {
	// The protocol uses the top 64 bits of the full product, including for
	// an empty range, which still consumes one word.
	hi, _ := bits.Mul64(r.NextUint64(), rg)
	return hi
}
