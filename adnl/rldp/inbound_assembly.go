package rldp

import (
	"sync/atomic"

	"github.com/xssnick/raptorq"
)

// Bound eager allocations across all clients. When the budget is busy,
// receive parts individually and allocate the final buffer on completion.
const maxAssemblyBytes = 64 << 20

var pendingAssemblyBytes atomic.Int64

// Called for the first part only, with stream.mx held. The peer specifies
// totalSize. Reserve at most one window of parts and reject impossible
// source counts before allocating the message.
func (s *decoderStream) reserveAssembly(dataSize, symbolSize uint32) {
	if s.totalSize > maxAssemblyBytes || s.totalSize > uint64(dataSize)*maxActiveStreamParts {
		return
	}

	maxK := raptorq.ParamsTable[len(raptorq.ParamsTable)-1].KPadded
	if uint64(dataSize) > uint64(symbolSize)*uint64(maxK) {
		return
	}

	n := int64(s.totalSize)
	if pendingAssemblyBytes.Add(n) > maxAssemblyBytes {
		pendingAssemblyBytes.Add(-n)
		return
	}
	s.assembly = make([]byte, n)
}

// Only the reservation is returned. A successful TL parse can retain the
// underlying bytes indefinitely, so the buffer must never be pooled.
func (s *decoderStream) releaseAssembly() {
	if s.assembly != nil {
		pendingAssemblyBytes.Add(-int64(len(s.assembly)))
		s.assembly = nil
	}
}
