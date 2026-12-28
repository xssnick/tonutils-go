package ton

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"math"
	"math/big"
	"testing"
)

func TestValidatorSetPRNGStream(t *testing.T) {
	// Generate the reference with a streaming hash and arbitrary-precision
	// arithmetic. Include wraparound, negative shard IDs and zero ranges.
	for _, tc := range []struct {
		shard     int64
		workchain int32
		seq       uint32
		seed      []byte
	}{
		{math.MinInt64, -1, 0x11223344, nil},
		{0, 0, 0, []byte{}},
		{0x4000000000000000, 1, math.MaxUint32, bytes.Repeat([]byte{0xff}, 32)},
		{-7, math.MinInt32, 17, bytes.Repeat([]byte{0x42, 0xff}, 16)},
	} {
		seed := bytes.Clone(tc.seed)
		r := NewValidatorSetPRNG(tc.shard, tc.workchain, tc.seq, seed)
		clear(seed)
		var suffix [16]byte
		binary.BigEndian.PutUint64(suffix[:8], uint64(tc.shard))
		binary.BigEndian.PutUint32(suffix[8:12], uint32(tc.workchain))
		binary.BigEndian.PutUint32(suffix[12:], tc.seq)
		counter := new(big.Int).SetBytes(tc.seed)
		mask := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
		ranges := []uint64{0, 1, 2, 7, math.MaxUint32, 1 << 63, 1<<63 + 1, math.MaxUint64}
		for i := range 257 {
			h := sha512.New()
			h.Write(counter.FillBytes(make([]byte, 32)))
			h.Write(suffix[:])
			words := h.Sum(nil)
			for j, limit := range ranges {
				x := binary.BigEndian.Uint64(words[j*8:])
				if (j+i)%5 == 0 {
					if got := r.NextUint64(); got != x {
						t.Fatalf("block %d word %d: %x want %x", i, j, got, x)
					}
					continue
				}
				product := new(big.Int).Mul(new(big.Int).SetUint64(x), new(big.Int).SetUint64(limit))
				want := product.Rsh(product, 64).Uint64()
				if got := r.NextRanged(limit); got != want {
					t.Fatalf("block %d word %d range %d: %x want %x", i, j, limit, got, want)
				}
			}
			counter.Add(counter, big.NewInt(1)).And(counter, mask)
		}
	}
}

func TestValidatorSetPRNGCopy(t *testing.T) {
	var r ValidatorSetPRNG
	r.NextUint64()
	fork := r
	var seq [32]uint64
	for i := range seq {
		seq[i] = r.NextUint64()
	}
	for i, want := range seq {
		if got := fork.NextUint64(); got != want {
			t.Fatalf("word %d: %x want %x", i, got, want)
		}
	}
}
