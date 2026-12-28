package cell

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"testing"
)

// BOCScratch.Serialize and the option-taking parser retain the full paths.
func TestSmallBOCCrossCheck(t *testing.T) {
	var scratch BOCScratch
	data := bytes.Repeat([]byte{0xab}, 128)
	for n := uint(0); n <= 1023; n++ {
		leaf := BeginCell().MustStoreSlice(data, n).EndCell()
		parent := BeginCell().MustStoreSlice(data, (n*11)%1024).MustStoreRef(leaf).EndCell()
		for _, c := range []*Cell{leaf, parent} {
			for _, crc := range []bool{false, true} {
				opts := BOCSerializeOptions{WithCRC32C: crc}
				want, err := scratch.Serialize([]*Cell{c}, opts)
				if err != nil {
					t.Fatal(err)
				}
				got, err := c.ToBOCWithOptionsErr(opts)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatal(n, crc, err)
				}
				prefix := bytes.Repeat([]byte{0xcd}, 300)
				dst, err := c.AppendBOCWithOptions(prefix[:3], opts)
				if err != nil || !bytes.Equal(dst[:3], []byte{0xcd, 0xcd, 0xcd}) || !bytes.Equal(dst[3:], want) {
					t.Fatal("append", n, crc, err)
				}
				parsed, err := FromBOC(got)
				if err != nil || parsed.HashKey() != c.HashKey() {
					t.Fatal("read", n, crc, err)
				}
				clear(got)
				if !bytes.Equal(parsed.ToBOCWithOptions(opts), want) {
					t.Fatal("source retained", n, crc)
				}
			}
		}
	}
}

func TestSmallBOCGeneralCases(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(7, 3).EndCell()
	one := BeginCell().MustStoreRef(leaf).EndCell()
	shared := BeginCell().MustStoreRef(one).MustStoreRef(one).EndCell()
	traced := one.WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) {}}))
	var scratch BOCScratch
	for _, root := range []*Cell{leaf, one, shared, traced, nil} {
		for mask := 0; mask < 32; mask++ {
			opt := BOCSerializeOptions{WithCRC32C: mask&1 != 0, WithIndex: mask&2 != 0, WithCacheBits: mask&4 != 0, WithTopHash: mask&8 != 0, WithIntHashes: mask&16 != 0}
			roots := []*Cell{root}
			want, e1 := scratch.Serialize(roots, opt)
			got, e2 := ToBOCWithOptionsErr(roots, opt)
			if !bytes.Equal(got, want) || fmt.Sprint(e1) != fmt.Sprint(e2) {
				t.Fatal(mask, e1, e2)
			}
		}
	}
}

func checkSmallRead(t *testing.T, data []byte) {
	t.Helper()
	a, ea := FromBOC(data)
	b, eb := FromBOCWithOptions(data, BOCParseOptions{})
	if fmt.Sprint(ea) != fmt.Sprint(eb) || (ea == nil && (a.HashKey() != b.HashKey() || !bytes.Equal(a.ToBOC(), b.ToBOC()))) {
		t.Fatalf("input %x: %v / %v", data, ea, eb)
	}
}

func TestSmallBOCDamaged(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(5, 3).EndCell()
	root := BeginCell().MustStoreUInt(90, 7).MustStoreRef(leaf).EndCell()
	for _, c := range []*Cell{leaf, root} {
		for _, crc := range []bool{false, true} {
			raw := c.ToBOCWithOptions(BOCSerializeOptions{WithCRC32C: crc})
			for i := range raw {
				checkSmallRead(t, raw[:i])
				for bit := byte(1); bit != 0; bit <<= 1 {
					b := bytes.Clone(raw)
					b[i] ^= bit
					checkSmallRead(t, b)
					if crc && i < len(b)-4 {
						binary.LittleEndian.PutUint32(b[len(b)-4:], crc32.Checksum(b[:len(b)-4], castTable))
						checkSmallRead(t, b)
					}
				}
			}
			checkSmallRead(t, append(raw, 1))
		}
	}
	old := MaxBOCCells
	defer func() { MaxBOCCells = old }()
	MaxBOCCells = 1
	checkSmallRead(t, root.ToBOC())
}

func FuzzSmallBOCParity(f *testing.F) {
	c := BeginCell().MustStoreUInt(1, 1).EndCell()
	f.Add(c.ToBOC())
	f.Add(BeginCell().MustStoreRef(c).EndCell().ToBOCWithOptions(BOCSerializeOptions{}))
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) <= maxSmallBOCBytes && readSmallBOC(b) != nil {
			checkSmallRead(t, b)
		}
	})
}
