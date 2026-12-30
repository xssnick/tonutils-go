package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

// Build fresh BOC cells in topological order, with all eight alignments,
// repeated refs, consecutive dependencies and independent runs.
func parsedCellsFixture(seed uint64) []Cell {
	rng := rand.New(rand.NewPCG(seed, 17))
	cells := make([]Cell, 1024)
	for i := range cells {
		c := &cells[i]
		c.bitsSz = uint16((i*71 + int(seed)) % 1024)
		c.data = make([]byte, (c.bitsSz+7)/8)
		for j := range c.data {
			c.data[j] = byte(rng.Uint32())
		}
		if r := c.bitsSz % 8; r != 0 {
			c.data[len(c.data)-1] &= 0xff << (8 - r)
			c.data[len(c.data)-1] |= 0x80 >> r
		}
		if i+1 == len(cells) {
			break
		}
		n := rng.IntN(5)
		c.flags = uint8(n) << cellFlagRefsNumShift
		for j := range n {
			c.refs[j] = &cells[i+1+rng.IntN(len(cells)-i-1)]
		}
		if n > 0 && i%4 == 0 {
			c.refs[0] = &cells[i+1]
		}
	}
	return cells
}

func TestFastParsedCells(t *testing.T) {
	for seed := range uint64(12) {
		want := parsedCellsFixture(seed)
		if err := finalizeCellsSequential(want, nil, BOCParseOptions{}); err != nil {
			t.Fatal(err)
		}
		var meta []storedHashesDepths
		for _, i := range []int{0, 1, 63, 512, 640, 641, 1021, 1023} {
			meta = append(meta, storedHashesDepths{cellIndex: i, data: binary.BigEndian.AppendUint16(want[i].hash0[:], want[i].depth0)})
		}
		for _, trusted := range []bool{false, true} {
			for _, stored := range [][]storedHashesDepths{nil, meta} {
				got := parsedCellsFixture(seed)
				if err := finalizeSequentialBOC(got, stored, BOCParseOptions{TrustedHashes: trusted}); err != nil {
					t.Fatal(err)
				}
				for i, w := range want {
					g := got[i]
					if w.hash0 != g.hash0 || w.depth0 != g.depth0 || w.typ != g.typ {
						t.Fatalf("seed %d, cell %d, trusted=%t, stored=%d", seed, i, trusted, len(stored))
					}
				}
			}
		}
	}
}

func TestParsedValidationOrder(t *testing.T) {
	for _, name := range []string{"special", "mask", "depth", "stored", "trusted", "ancestor"} {
		t.Run(name, func(t *testing.T) {
			finish := func(fast bool) ([]Cell, error) {
				cells := parsedCellsFixture(7)
				c := &cells[507]
				var stored []storedHashesDepths
				var opts BOCParseOptions
				switch name {
				case "special":
					*c = Cell{flags: cellFlagSpecial}
				case "mask":
					c.flags |= 1 << cellFlagLevelMaskShift
				case "depth":
					cells = make([]Cell, maxDepth+2)
					for i := range len(cells) - 1 {
						cells[i].refs[0] = &cells[i+1]
						cells[i].flags = 1 << cellFlagRefsNumShift
					}
				case "stored", "trusted":
					opts.TrustedHashes = name == "trusted"
					for _, i := range []int{4, 506, 507, 1022} {
						stored = append(stored, storedHashesDepths{cellIndex: i, data: append(make([]byte, hashSize), 0, 7)})
					}
				case "ancestor":
					// A valid pruned child with a non-zero mask requires
					// the ordinary parent to take the general path.
					child := &cells[509]
					*child = Cell{bitsSz: (2 + hashSize + depthSize) * 8, data: make([]byte, 2+hashSize+depthSize), flags: cellFlagSpecial | 1<<cellFlagLevelMaskShift}
					child.data[0], child.data[1] = byte(PrunedCellType), 1
					cells[508] = Cell{}
					*c = Cell{flags: 1 << cellFlagRefsNumShift}
					c.refs[0] = child
				}
				prewireParsedExtraHashes(cells)
				if fast {
					return cells, finalizeSequentialBOC(cells, stored, opts)
				}
				return cells, finalizeCellsSequential(cells, stored, opts)
			}
			want, old := finish(false)
			got, err := finish(true)
			if (old == nil) != (name == "trusted") || fmt.Sprint(old) != fmt.Sprint(err) || errors.Is(old, ErrCellDepthLimit) != errors.Is(err, ErrCellDepthLimit) {
				t.Fatalf("old %v, new %v", old, err)
			}
			if err == nil {
				for i := range want {
					if got[i].hash0 != want[i].hash0 || got[i].depth0 != want[i].depth0 {
						t.Fatalf("cell %d: stored metadata mismatch", i)
					}
				}
			}
		})
	}
}

// Construct parsed, forward-only references without serializing and reordering
// the cells. This exercises consecutive dependencies and every body length.
func TestLazyComputedMetadata(t *testing.T) {
	for _, name := range []string{"mixed", "depth", "mask", "stored", "special"} {
		t.Run(name, func(t *testing.T) {
			cells := parsedCellsFixture(7)
			if name == "depth" {
				cells = make([]Cell, maxDepth+2)
				for i := range len(cells) - 1 {
					cells[i].refs[0] = &cells[i+1]
					cells[i].flags = 1 << cellFlagRefsNumShift
				}
			}
			ids := make(map[*Cell]uint16, len(cells))
			for i := range cells {
				ids[&cells[i]] = uint16(i)
			}
			l := lazyBOCLoader{cells: make([]bocPayloadCellInfo, len(cells)), refSzBytes: 2}

			var slots int
			for i := range cells {
				c := &cells[i]
				info := &l.cells[i]
				info.dsc1, info.dsc2 = c.descriptors(LevelMask{})
				info.tailBits = byte(c.bitsSz & 7)
				if i == 507 || i == 16 {
					switch name {
					case "mask":
						info.dsc1 |= 32
					case "stored":
						info.dsc1 |= 16
						l.payload = append(l.payload, make([]byte, hashSize+depthSize)...)
					case "special":
						info.dsc1, info.dsc2, info.tailBits = 8, 0, 0
					}
				}
				info.hashOffset = uint32(slots)
				slots += info.levelMask().getHashesCount()
				info.bodyOffset = len(l.payload)
				l.payload = append(l.payload, c.data...)
				for j := range c.refsCount() {
					l.payload = binary.BigEndian.AppendUint16(l.payload, ids[c.refs[j]])
				}
			}
			alloc := func() *lazyBOCComputedMeta {
				return &lazyBOCComputedMeta{hashes: make([]byte, slots*hashSize), depths: make([]uint16, slots)}
			}
			want, got := alloc(), alloc()
			old := l.computeMetaInOrder(want)
			err := l.computeLazySequential(got)
			if (old == nil) != (name == "mixed") || fmt.Sprint(old) != fmt.Sprint(err) || errors.Is(old, ErrCellDepthLimit) != errors.Is(err, ErrCellDepthLimit) {
				t.Fatalf("old %v, new %v", old, err)
			}
			if err == nil && (!bytes.Equal(want.hashes, got.hashes) || !slices.Equal(want.depths, got.depths)) {
				t.Fatal("lazy metadata mismatch")
			}
		})
	}
}

// Compare every significant level on randomized DAGs mixing pruned
// cells, shared simple children and higher masks. Exercise both stored
// metadata modes and exact validation errors.
func TestFastParsedProofLevels(t *testing.T) {
	fixture := func(seed uint64) []Cell {
		xs := parsedCellsFixture(seed)
		for i := len(xs) - 1; i >= 0; i-- {
			c := &xs[i]
			if i%7 == 0 || i == len(xs)-1 {
				mask := byte(1)
				if i%19 == 0 {
					mask = 3
				}
				if i%41 == 0 {
					mask = 2
				}
				n := (LevelMask{Mask: mask}).getHashIndex()
				body := make([]byte, 2+n*(hashSize+depthSize))
				body[0], body[1] = byte(PrunedCellType), mask
				for j := 2; j < 2+n*hashSize; j++ {
					body[j] = byte(i + 11*j)
				}
				for j := 0; j < n; j++ {
					binary.BigEndian.PutUint16(body[2+n*hashSize+2*j:], uint16((i+j)%12))
				}
				*c = Cell{flags: cellFlagSpecial | mask<<cellFlagLevelMaskShift, data: body, bitsSz: uint16(8 * len(body))}
			} else {
				c.setLevelMask(ordinaryLevelMask(c.rawRefs()))
			}
		}
		prewireParsedExtraHashes(xs)
		return xs
	}
	for seed := range uint64(9) {
		ref := fixture(seed)
		if err := finalizeCellsSequential(ref, nil, BOCParseOptions{}); err != nil {
			t.Fatal(err)
		}
		var stored []storedHashesDepths
		for i := 11; i < len(ref); i += 67 {
			c := &ref[i]
			if c.IsSpecial() {
				continue
			}
			z := storedHashesDepths{cellIndex: i}
			var depths []byte
			mask := c.getLevelMask()
			for j := 0; j <= mask.GetLevel(); j++ {
				if !mask.IsSignificant(j) {
					continue
				}
				z.data = append(z.data, c.getHash(j)...)
				depths = binary.BigEndian.AppendUint16(depths, c.getDepth(j))
			}
			z.data = append(z.data, depths...)
			stored = append(stored, z)
		}
		for _, trusted := range []bool{false, true} {
			for _, meta := range [][]storedHashesDepths{nil, stored} {
				xs := fixture(seed)
				if err := finalizeSequentialBOC(xs, meta, BOCParseOptions{TrustedHashes: trusted}); err != nil {
					t.Fatal(err)
				}
				for i := range ref {
					a, b := &ref[i], &xs[i]
					if a.typ != b.typ || a.depth0 != b.depth0 || a.hash0 != b.hash0 {
						t.Fatal(seed, i, "layout")
					}
					for j := 0; j <= 3; j++ {
						if a.getDepth(j) != b.getDepth(j) || !bytes.Equal(a.getHash(j), b.getHash(j)) {
							t.Fatal(seed, i, j)
						}
					}
				}
			}
		}
		for _, kind := range []string{"depth", "pruned", "level", "child"} {
			test := func(fast bool) error {
				xs := fixture(seed)
				x, y := &xs[1022], &xs[1023]
				if kind == "pruned" {
					y.data[1] = 2
				}
				if kind == "depth" {
					binary.BigEndian.PutUint16(y.data[2+hashSize:], uint16(maxDepth+1))
				}
				if kind == "child" {
					binary.BigEndian.PutUint16(y.data[2+hashSize:], uint16(maxDepth))
				}
				*x = Cell{}
				x.setRefsCount(1)
				x.refs[0] = y
				x.setLevelMask(LevelMask{Mask: 1})
				if kind == "level" {
					x.refs[0] = &Cell{}
				}
				prewireParsedExtraHashes(xs)
				if fast {
					return finalizeSequentialBOC(xs, nil, BOCParseOptions{})
				}
				return finalizeCellsSequential(xs, nil, BOCParseOptions{})
			}
			got, want := test(true), test(false)
			if got == nil || fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("%d: %s: %v vs %v", seed, kind, got, want)
			}
		}
	}
}
