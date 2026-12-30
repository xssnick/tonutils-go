package cell

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"testing"
)

func checkCompact(t *testing.T, data []byte, opts BOCParseOptions) {
	t.Helper()
	src := bytes.Clone(data)
	slow, e := FromBOCMultiRootWithOptions(src, opts)
	if e == nil && len(slow) != 1 {
		e = fmt.Errorf("boc should contain exactly one root, got %d", len(slow))
	}
	c, err := FromBOCWithOptions(src, opts)
	if fmt.Sprintf("%T %v", err, err) != fmt.Sprintf("%T %v", e, e) || (c == nil) != (err != nil) || !bytes.Equal(src, data) {
		t.Fatalf("input %x error %v expected %v", data, err, e)
	}
	if err != nil {
		return
	}
	root := slow[0]
	if !opts.NoCopyPayload {
		clear(src)
	}
	if c.HashKey() != root.HashKey() || c.Depth() != root.Depth() || !bytes.Equal(c.ToBOC(), root.ToBOC()) {
		t.Fatalf("different graph for %x %v", data, opts)
	}
}

func TestCompactOrdinaryBOC(t *testing.T) {
	var p [128]byte
	for i := range p {
		p[i] = byte(i*159 + 103)
	}
	for n := uint(0); n < 1024; n++ {
		leaf := BeginCell().MustStoreSlice(p[:], n).EndCell()
		for _, flag := range []bool{false, true} {
			raw := leaf.ToBOCWithOptions(BOCSerializeOptions{WithCRC32C: flag})
			checkCompact(t, raw, BOCParseOptions{})
			checkCompact(t, raw, BOCParseOptions{NoCopyPayload: true})
		}
	}
	node := BeginCell().EndCell()
	shared := BeginCell().MustStoreUInt(5, 3).EndCell()
	for i := 1; i < 257; i++ {
		node = BeginCell().MustStoreUInt(uint64(i), 10).MustStoreRef(node).MustStoreRef(shared).EndCell()
		switch i {
		case 1, 2, 3, 7, 15, 32, 63, 64, 127, 128, 250, 253, 254, 255, 256:
		default:
			continue
		}
		for _, option := range []BOCSerializeOptions{{}, {WithCRC32C: true}, {WithIndex: true}, {WithTopHash: true}} {
			raw := node.ToBOCWithOptions(option)
			for _, opts := range []BOCParseOptions{{}, {MaxCells: i}, {NoCopyPayload: true}, {TrustedHashes: true}, {Lazy: true}} {
				checkCompact(t, raw, opts)
			}
		}
	}
}

func TestCompactBOCReaderParity(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(73, 7).EndCell()
	parent := BeginCell().MustStoreUInt(54, 6).MustStoreRef(leaf).EndCell()
	for _, root := range []*Cell{leaf, parent} {
		for _, crc := range []bool{false, true} {
			raw := root.ToBOCWithOptions(BOCSerializeOptions{WithCRC32C: crc})
			for n := 0; n < len(raw); n++ {
				checkCompact(t, raw[:n], BOCParseOptions{MaxCells: 16})
			}
			checkCompact(t, append(bytes.Clone(raw), 0), BOCParseOptions{})
			for pos := 5; pos < len(raw); pos++ {
				for bit := 0; bit < 8; bit++ {
					v := bytes.Clone(raw)
					v[pos] ^= 1 << bit
					checkCompact(t, v, BOCParseOptions{MaxCells: 16})
					if crc && pos < len(v)-4 {
						binary.LittleEndian.PutUint32(v[len(v)-4:], crc32.Checksum(v[:len(v)-4], castTable))
						checkCompact(t, v, BOCParseOptions{NoCopyPayload: true, MaxCells: 16})
					}
				}
			}
		}
	}
}

func TestCompactSharedLibrary(t *testing.T) {
	// The generic parser requires 3*count-1 bytes even for unused cells.
	checkCompact(t, []byte{0xb5, 0xee, 0x9c, 0x72, 1, 1, 2, 1, 0, 4, 0, 0, 0, 0, 0}, BOCParseOptions{})
	lib := []byte{0xb5, 0xee, 0x9c, 0x72, 1, 1, 2, 1, 0, 39, 0, 2, 0, 1, 1, 8, 66, 2}
	lib = append(lib, make([]byte, 32)...)
	for _, borrow := range []bool{false, true} {
		opts := BOCParseOptions{NoCopyPayload: borrow}
		c, err := FromBOCWithOptions(lib, opts)
		if err != nil || c.refs[0] != c.refs[1] || c.refs[0].GetType() != LibraryCellType {
			t.Fatalf("shared library: %v", err)
		}
		checkCompact(t, lib, opts)
		for i := range 256 {
			bad := bytes.Clone(lib)
			bad[17] = byte(i)
			checkCompact(t, bad, opts)
		}
		for i := range 256 {
			bad := bytes.Clone(lib)
			bad[15] = byte(i)
			checkCompact(t, bad, opts)
		}
	}
}
