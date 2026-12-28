package cell

import (
	"encoding/binary"
	"fmt"
	"sync"

	"github.com/pierrec/lz4/v4"
)

// None of these buffers contain pointers to cells or to user-provided data.
// The graph with cell pointers belongs to BOCScratch and is cleared there.
type compressionScratch struct {
	payloads   []compressionPayload
	roots      []int
	starts     []int
	parents    []uint32
	order      []uint32
	rank       []uint32
	degree     []byte
	raw        []byte
	compressed []byte
}

var compressionPool sync.Pool

func acquireCompressionScratch() *compressionScratch {
	if s, _ := compressionPool.Get().(*compressionScratch); s != nil {
		return s
	}
	return new(compressionScratch)
}

func (s *compressionScratch) release() {
	// Keep the working set of normal blocks, not the largest possible input.
	const maxCells = bocScratchMaxRetainedCells
	if cap(s.payloads) > maxCells || cap(s.roots) > bocScratchMaxRetainedRoots ||
		cap(s.starts) > maxCells+2 || cap(s.parents) > 4*maxCells ||
		cap(s.order) > maxCells || cap(s.rank) > maxCells || cap(s.degree) > maxCells ||
		cap(s.raw) > 1<<20 || cap(s.compressed) > lz4.CompressBlockBound(1<<20) {
		return
	}
	compressionPool.Put(s)
}

// Each pass overwrites the requested range. Callers accumulating into a
// buffer (prefix sums, bitwise OR) must clear it first.
func compressionBuffer[T any](buf *[]T, n int) []T {
	if cap(*buf) < n {
		*buf = make([]T, n)
	} else {
		*buf = (*buf)[:n]
	}
	return *buf
}

// Only the exact-sized packet escapes. A caller may retain it through any
// number of later compressions.
func (s *compressionScratch) packet(data []byte, algo CompressionAlgorithm) ([]byte, error) {
	dst := compressionBuffer(&s.compressed, lz4.CompressBlockBound(len(data)))
	n, err := lz4.CompressBlock(data, dst, nil)
	if err != nil {
		return nil, fmt.Errorf("lz4 compression failed: %w", err)
	}
	if n <= 0 {
		return nil, fmt.Errorf("lz4 compression failed")
	}

	out := make([]byte, 1+kDecompressedSizeBytes+n)
	out[0] = byte(algo)
	binary.BigEndian.PutUint32(out[1:], uint32(len(data)))
	copy(out[1+kDecompressedSizeBytes:], dst[:n])
	return out, nil
}

// The graph, metadata and hash queue live only for one decode. Keep them
// separate from Cells and their payloads, which are owned by the caller.
type decompressionScratch struct {
	raw      []byte
	roots    []int
	payloads []decompressionPayload
	refsCnt  []int
	graph    [][4]int
	depth    []uint16
	nodes    []*Cell
	pending  []*Cell
	preset   []bool
}

var decompressionPool sync.Pool

func acquireDecompressionScratch() *decompressionScratch {
	if s, _ := decompressionPool.Get().(*decompressionScratch); s != nil {
		return s
	}
	return new(decompressionScratch)
}

func (s *decompressionScratch) release() {
	// All per-cell buffers are sized from the same validated node count.
	// payloads is the first allocation, even on an early return.
	if cap(s.raw) > 1<<20 || cap(s.payloads) > bocScratchMaxRetainedCells ||
		cap(s.roots) > bocScratchMaxRetainedRoots {
		return
	}
	clear(s.nodes)
	clear(s.pending)
	s.nodes = s.nodes[:0]
	s.pending = s.pending[:0]
	decompressionPool.Put(s)
}
