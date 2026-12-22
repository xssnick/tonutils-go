package rldp

import (
	"bytes"
	"testing"
	"time"

	"github.com/xssnick/tonutils-go/tl"
)

// Measure source generation through boxed TL serialization without network,
// crypto, or bandwidth pacing. Both variants write to the same sized buffer.
func BenchmarkSymbolBatchSerialize(b *testing.B) {
	const count = 32
	size := count * int(DefaultSymbolSize)
	tx := &activeTransfer{
		id:        make([]byte, 32),
		data:      make([]byte, size),
		totalSize: uint64(size),
		timeoutAt: time.Now().Add(time.Minute).UnixMilli(),
	}
	if ok, err := tx.prepareNextPart(); err != nil || !ok {
		b.Fatalf("prepare part: %v, %v", ok, err)
	}
	var buf bytes.Buffer
	buf.Grow(int(DefaultSymbolSize) + 128)
	peer := symbolBatchPeer{submit: func(msgs []tl.Serializable) (int, error) {
		for i, msg := range msgs {
			buf.Reset()
			if _, err := tl.Serialize(msg, true, &buf); err != nil {
				return i, err
			}
		}
		return len(msgs), nil
	}}
	for _, tc := range []struct {
		name string
		peer ADNL
	}{
		{"value", peer},
		{"pointer", pointerBatchPeer{peer}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			c := newInertClient()
			c.adnl = tc.peer
			ctx, part := b.Context(), tx.getCurrentPart()
			b.ReportAllocs()
			b.SetBytes(int64(size))
			for b.Loop() {
				if n, err := c.sendSymbols(ctx, part, 0, count, nowMs(), true); err != nil || n != count {
					b.Fatalf("sent %d, %v", n, err)
				}
			}
		})
	}
}
