package cell

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"runtime"
	"testing"
)

type bocPreflightReader struct {
	name string
	open func([]byte) io.Reader
}

var bocPreflightReaders = []bocPreflightReader{
	{name: "direct", open: func(data []byte) io.Reader { return NewBOCNoCopyReader(data) }},
	{name: "bytes-reader", open: func(data []byte) io.Reader { return bytes.NewReader(data) }},
	{name: "bytes-buffer", open: func(data []byte) io.Reader { return bytes.NewBuffer(data) }},
}

func bocDeclaredBodyOnly(cells, roots int) []byte {
	// A three-byte cell counter permits the default maximum cell count.
	boc := []byte{0xb5, 0xee, 0x9c, 0x72, 3, 4}
	for _, value := range []int{cells, roots, 0} {
		boc = append(boc, byte(value>>16), byte(value>>8), byte(value))
	}
	return binary.BigEndian.AppendUint32(boc, uint32(cells*5-3))
}

func TestBOCTruncatedCountsDoNotAllocateDeclaredStorage(t *testing.T) {
	type declaredCounts struct {
		name  string
		cells int
		roots int
	}
	for _, counts := range []declaredCounts{
		{name: "cells", cells: 1 << 20, roots: 1},
		{name: "roots", cells: 1 << 14, roots: 1 << 14},
	} {
		boc := bocDeclaredBodyOnly(counts.cells, counts.roots)
		if counts.roots == 1 {
			boc = append(boc, 0, 0, 0)
		}
		for _, reader := range bocPreflightReaders {
			for _, opts := range []BOCParseOptions{{}, {NoCopyPayload: true}, {Lazy: true}} {
				t.Run(fmt.Sprintf("%s/%s/lazy-%t/no-copy-%t", counts.name, reader.name, opts.Lazy, opts.NoCopyPayload), func(t *testing.T) {
					parse := func() {
						_, _, err := FromBOCMultiRootReader(reader.open(boc), opts)
						if !errors.Is(err, io.ErrUnexpectedEOF) {
							t.Fatalf("expected truncated body error, got %v", err)
						}
					}
					runtime.GC()
					parse()
					var before, after runtime.MemStats
					runtime.ReadMemStats(&before)
					const attempts = 4
					for i := 0; i < attempts; i++ {
						parse()
					}
					runtime.ReadMemStats(&after)
					if allocated := (after.TotalAlloc - before.TotalAlloc) / attempts; allocated > 32<<10 {
						t.Fatalf("truncated %d-byte BOC allocated %d bytes per parse", len(boc), allocated)
					}
				})
			}
		}
	}
}

func TestBOCDeclaredBodyPreflight(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(0xab, 8).EndCell()
	root := BeginCell().MustStoreRef(leaf).EndCell()
	for mode := 0; mode < 8; mode++ {
		opts := BOCSerializeOptions{WithIndex: mode&1 != 0, WithCRC32C: mode&2 != 0, WithCacheBits: mode&4 != 0}
		if opts.WithCacheBits && !opts.WithIndex {
			continue
		}
		boc := root.ToBOCWithOptions(opts)
		for _, reader := range bocPreflightReaders {
			t.Run(fmt.Sprintf("mode-%d/%s", mode, reader.name), func(t *testing.T) {
				bodyStart := 6 + 3*int(boc[4]&7) + int(boc[5])
				for length := bodyStart; length < len(boc); length++ {
					var sink bocRefGraphSink
					_, _, err := FromBOCMultiRootReader(reader.open(boc[:length]), BOCParseOptions{refGraphSink: &sink})
					if !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatalf("length %d: expected truncated body error, got %v", length, err)
					}
					if sink.graph != nil || sink.rootIndexes != nil {
						t.Fatalf("length %d: allocated reference graph before checking body", length)
					}
				}
				roots, _, err := FromBOCMultiRootReader(reader.open(boc), BOCParseOptions{})
				if err != nil || len(roots) != 1 || !bytes.Equal(roots[0].Hash(), root.Hash()) {
					t.Fatalf("complete BOC did not round-trip: %v", err)
				}
			})
		}
	}
}

type bocIncrementalReader struct {
	reader *bytes.Reader
}

func (r *bocIncrementalReader) Read(p []byte) (int, error) {
	return r.reader.Read(p[:min(len(p), 3)])
}

func TestBOCPreflightPreservesIncrementalAndLegacyReaders(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(0xab, 8).EndCell()
	root := BeginCell().MustStoreRef(leaf).EndCell()
	readers := append([]bocPreflightReader{}, bocPreflightReaders...)
	readers = append(readers,
		bocPreflightReader{name: "incremental", open: func(data []byte) io.Reader {
			return &bocIncrementalReader{reader: bytes.NewReader(data)}
		}},
		bocPreflightReader{name: "buffered-incremental", open: func(data []byte) io.Reader {
			return bufio.NewReaderSize(&bocIncrementalReader{reader: bytes.NewReader(data)}, 16)
		}},
	)
	for _, withCRC := range []bool{false, true} {
		generic := root.ToBOCWithOptions(BOCSerializeOptions{WithIndex: true, WithCRC32C: withCRC})
		magic := bocIdxMagic
		if withCRC {
			magic = bocIdxCRC32CMagic
		}
		for _, legacy := range []bool{false, true} {
			boc := generic
			if legacy {
				boc = convertIndexedSingleRootBOCToLegacy(t, generic, magic)
			}
			for _, reader := range readers {
				for _, opts := range []BOCParseOptions{{}, {NoCopyPayload: true}, {Lazy: true}} {
					t.Run(fmt.Sprintf("crc-%t/legacy-%t/%s/lazy-%t/no-copy-%t", withCRC, legacy, reader.name, opts.Lazy, opts.NoCopyPayload), func(t *testing.T) {
						roots, _, err := FromBOCMultiRootReader(reader.open(boc), opts)
						if err != nil || len(roots) != 1 || !bytes.Equal(roots[0].Hash(), root.Hash()) {
							t.Fatalf("complete BOC did not round-trip: %v", err)
						}
					})
				}
			}
		}
	}
}
