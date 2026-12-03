package cell

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"math/bits"
	"math/rand"
	"testing"
)

// refCellMeta is a cell's level mask and its hash and depth at every level
// 0..3, recomputed with crypto/sha256 from the cell's data, type and children
// only, following the representation hash definition rather than
// calculateHashes.
type refCellMeta struct {
	mask   byte
	hashes [4]Hash
	depths [4]uint16
}

type refCellHasher map[*Cell]*refCellMeta

func (memo refCellHasher) meta(c *Cell) *refCellMeta {
	if m := memo[c]; m != nil {
		return m
	}

	refs := c.refsCount()
	children := make([]*refCellMeta, refs)
	for i := range children {
		children[i] = memo.meta(c.refs[i])
	}

	special := c.IsSpecial()
	var typ Type
	if special {
		typ = Type(c.data[0])
	}

	out := &refCellMeta{}
	switch {
	case !special:
		for _, ch := range children {
			out.mask |= ch.mask
		}
	case typ == PrunedCellType:
		out.mask = c.data[1]
	case typ == MerkleProofCellType:
		out.mask = children[0].mask >> 1
	case typ == MerkleUpdateCellType:
		out.mask = (children[0].mask | children[1].mask) >> 1
	}

	d1 := func(m byte) byte {
		d := byte(refs) + 32*m
		if special {
			d += 8
		}
		return d
	}
	d2 := byte(c.bitsSz/8) + byte((c.bitsSz+7)/8)
	n := (int(c.bitsSz) + 7) / 8
	body := append([]byte(nil), c.data[:n]...)
	if tail := c.bitsSz % 8; tail != 0 {
		body[n-1] &^= byte(0xFF) >> tail
		body[n-1] |= 1 << (7 - tail)
	}

	if typ == PrunedCellType {
		stored := bits.OnesCount8(out.mask)
		own := Hash(sha256.Sum256(append([]byte{d1(out.mask), d2}, body...)))
		for level := 0; level < 4; level++ {
			idx := bits.OnesCount8(out.mask & byte((1<<level)-1))
			if idx < stored {
				copy(out.hashes[level][:], c.data[2+idx*32:2+(idx+1)*32])
				out.depths[level] = binary.BigEndian.Uint16(c.data[2+stored*32+idx*2:])
			} else {
				out.hashes[level] = own
			}
		}
		memo[c] = out
		return out
	}

	isMerkle := typ == MerkleProofCellType || typ == MerkleUpdateCellType
	for level := 0; level < 4; level++ {
		if level > 0 && out.mask&(1<<(level-1)) == 0 {
			out.hashes[level], out.depths[level] = out.hashes[level-1], out.depths[level-1]
			continue
		}

		pre := []byte{d1(out.mask & byte((1<<level)-1)), d2}
		if level == 0 {
			pre = append(pre, body...)
		} else {
			pre = append(pre, out.hashes[level-1][:]...)
		}
		childLevel := level
		if isMerkle {
			childLevel++
		}
		var depth uint16
		for _, ch := range children {
			pre = binary.BigEndian.AppendUint16(pre, ch.depths[childLevel])
			depth = max(depth, ch.depths[childLevel]+1)
		}
		for _, ch := range children {
			pre = append(pre, ch.hashes[childLevel][:]...)
		}
		out.hashes[level] = sha256.Sum256(pre)
		out.depths[level] = depth
	}
	memo[c] = out
	return out
}

func (memo refCellHasher) require(t *testing.T, what string, c *Cell) {
	t.Helper()
	ref := memo.meta(c)
	for level := 0; level < 4; level++ {
		if got := c.HashKey(level); got != ref.hashes[level] {
			t.Fatalf("%s: level %d hash %x, reference %x", what, level, got, ref.hashes[level])
		}
		if got := c.Depth(level); got != ref.depths[level] {
			t.Fatalf("%s: level %d depth %d, reference %d", what, level, got, ref.depths[level])
		}
	}
}

// maxRandomTreeDepth keeps random trees clear of the cell depth limit.
const maxRandomTreeDepth = 400

// randomHashTree builds a random DAG of ordinary cells of every size (0..1023
// bits, 0..4 refs), library cells, pruned branches with every level mask, and
// Merkle proofs and updates over earlier cells, so every preimage shape and
// level is hashed. It returns all cells in creation order.
func randomHashTree(t testing.TB, rnd *rand.Rand, n int) []*Cell {
	t.Helper()

	pool := make([]*Cell, 0, n)
	pick := func() *Cell {
		for {
			// prefer recent cells so the DAG gets deep, not only wide
			var c *Cell
			if rnd.Intn(4) == 0 {
				c = pool[rnd.Intn(len(pool))]
			} else {
				c = pool[len(pool)-1-rnd.Intn(min(len(pool), 16))]
			}
			if c.getDepth(0) < maxRandomTreeDepth && c.getDepth(1) < maxRandomTreeDepth &&
				c.getDepth(2) < maxRandomTreeDepth && c.getDepth(3) < maxRandomTreeDepth {
				return c
			}
		}
	}
	randomBits := func(b *Builder, n uint) {
		for n > 0 {
			chunk := min(n, 64)
			if err := b.StoreUInt(rnd.Uint64()>>(64-chunk), chunk); err != nil {
				t.Fatal(err)
			}
			n -= chunk
		}
	}
	store := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	finalize := func(b *Builder, special bool) *Cell {
		c, err := finalizeCellFromBuilder(b, special)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	for len(pool) < n {
		b := BeginCell()
		kind := rnd.Intn(16)
		if len(pool) == 0 {
			kind = 0
		}
		switch kind {
		case 1:
			mask := byte(1 + rnd.Intn(7))
			stored := bits.OnesCount8(mask)
			store(b.StoreUInt(uint64(PrunedCellType), 8))
			store(b.StoreUInt(uint64(mask), 8))
			randomBits(b, uint(stored*256))
			for i := 0; i < stored; i++ {
				store(b.StoreUInt(uint64(rnd.Intn(maxRandomTreeDepth)), 16))
			}
			pool = append(pool, finalize(b, true))
		case 2:
			store(b.StoreUInt(uint64(LibraryCellType), 8))
			randomBits(b, 256)
			pool = append(pool, finalize(b, true))
		case 3:
			child := pick()
			store(b.StoreUInt(uint64(MerkleProofCellType), 8))
			store(b.StoreSlice(child.getHash(0), 256))
			store(b.StoreUInt(uint64(child.getDepth(0)), 16))
			store(b.StoreRef(child))
			pool = append(pool, finalize(b, true))
		case 4:
			left, right := pick(), pick()
			store(b.StoreUInt(uint64(MerkleUpdateCellType), 8))
			store(b.StoreSlice(left.getHash(0), 256))
			store(b.StoreSlice(right.getHash(0), 256))
			store(b.StoreUInt(uint64(left.getDepth(0)), 16))
			store(b.StoreUInt(uint64(right.getDepth(0)), 16))
			store(b.StoreRef(left))
			store(b.StoreRef(right))
			pool = append(pool, finalize(b, true))
		default:
			var size uint
			switch rnd.Intn(4) {
			case 0:
				size = uint(rnd.Intn(16))
			case 1:
				size = 1023 - uint(rnd.Intn(16))
			default:
				size = uint(rnd.Intn(1024))
			}
			randomBits(b, size)
			refs := 0
			if len(pool) > 0 {
				refs = rnd.Intn(5)
			}
			for i := 0; i < refs; i++ {
				store(b.StoreRef(pick()))
			}
			pool = append(pool, finalize(b, false))
		}
	}
	return pool
}

// coverCells builds a 4-ary tree of ordinary cells over cells, so one BoC root
// reaches all of them.
func coverCells(t testing.TB, cells []*Cell) *Cell {
	t.Helper()
	for len(cells) > 1 {
		next := make([]*Cell, 0, (len(cells)+3)/4)
		for i := 0; i < len(cells); i += 4 {
			b := BeginCell()
			for _, c := range cells[i:min(i+4, len(cells))] {
				if err := b.StoreRef(c); err != nil {
					t.Fatal(err)
				}
			}
			c, err := finalizeCellFromBuilder(b, false)
			if err != nil {
				t.Fatal(err)
			}
			next = append(next, c)
		}
		cells = next
	}
	return cells[0]
}

func walkCells(c *Cell, seen map[*Cell]bool, fn func(*Cell)) {
	if seen[c] {
		return
	}
	seen[c] = true
	fn(c)
	for i := 0; i < c.refsCount(); i++ {
		walkCells(c.refs[i], seen, fn)
	}
}

// walkLazyCells visits every distinct cell of a lazily parsed tree, loading
// each one through BeginParse. Lazy children are fresh placeholders on every
// load, so cells are told apart by their level 0 and level 3 hashes.
func walkLazyCells(t *testing.T, c *Cell, seen map[[2]Hash]bool, fn func(*Cell)) {
	t.Helper()
	key := [2]Hash{c.HashKey(0), c.HashKey(3)}
	if seen[key] {
		return
	}
	seen[key] = true
	fn(c)
	s, err := c.BeginParse()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < s.RefsNum(); i++ {
		ref, err := s.PeekRefCellAt(i)
		if err != nil {
			t.Fatal(err)
		}
		walkLazyCells(t, ref, seen, fn)
	}
}

func requireSameHashes(t *testing.T, what string, got, want *Cell) {
	t.Helper()
	for level := 0; level < 4; level++ {
		if got.HashKey(level) != want.HashKey(level) || got.Depth(level) != want.Depth(level) {
			t.Fatalf("%s: level %d hash %x depth %d, want %x depth %d", what, level, got.HashKey(level), got.Depth(level), want.HashKey(level), want.Depth(level))
		}
	}
}

// TestCellHashesMatchCryptoSHA256Reference checks built and parsed cells of
// random trees against hashes recomputed with crypto/sha256 over independently
// assembled preimages, through every hashing site: builder finalization,
// sequential and wave-parallel BoC finalization, the lazy BoC loader (also in
// parallel), BOCView and decompression.
func TestCellHashesMatchCryptoSHA256Reference(t *testing.T) {
	forEachSHA256Path(t, func(t *testing.T) {
		oldThreshold := ParallelBOCMinCells
		defer func() { ParallelBOCMinCells = oldThreshold }()

		sizes := []int{40, 300, 2000, 20000}
		if testing.Short() {
			sizes = sizes[:3]
		}
		for seed, size := range sizes {
			rnd := rand.New(rand.NewSource(int64(seed + 10)))
			pool := randomHashTree(t, rnd, size)
			ref := refCellHasher{}
			for _, c := range pool {
				ref.require(t, "built cell", c)
			}

			var level0 []*Cell
			for _, c := range pool {
				if c.getLevelMask().Mask == 0 {
					level0 = append(level0, c)
				}
			}
			roots := []*Cell{coverCells(t, pool), coverCells(t, level0)}
			for _, root := range roots {
				ref.require(t, "cover root", root)

				boc, err := root.ToBOCWithOptionsErr(BOCSerializeOptions{WithIndex: true, WithCacheBits: true})
				if err != nil {
					t.Fatal(err)
				}

				// every hash and depth of the tree, for paths that only expose
				// cells through their metadata
				want := map[Hash]uint16{}
				walkCells(root, map[*Cell]bool{}, func(c *Cell) {
					m := ref.meta(c)
					for level := 0; level < 4; level++ {
						want[m.hashes[level]] = m.depths[level]
					}
				})
				requireKnownMeta := func(what string, hashAt func(int) Hash, depthAt func(int) uint16) {
					t.Helper()
					for level := 0; level < 4; level++ {
						depth, ok := want[hashAt(level)]
						if !ok || depth != depthAt(level) {
							t.Fatalf("size %d: %s level %d: hash %x depth %d not in reference", size, what, level, hashAt(level), depthAt(level))
						}
					}
				}

				// 0 finalizes sequentially, 1 takes the wave-parallel paths
				for _, threshold := range []int{0, 1} {
					ParallelBOCMinCells = threshold
					for _, opts := range []BOCParseOptions{
						{AllowNonZeroLevelRoot: true},
						{AllowNonZeroLevelRoot: true, NoCopyPayload: true},
					} {
						parsed, err := FromBOCMultiRootWithOptions(bytes.Clone(boc), opts)
						if err != nil {
							t.Fatalf("size %d threshold %d: parse: %v", size, threshold, err)
						}
						parsedRef := refCellHasher{}
						walkCells(parsed[0], map[*Cell]bool{}, func(c *Cell) {
							parsedRef.require(t, "parsed cell", c)
						})
						requireSameHashes(t, "parsed root", parsed[0], root)
					}

					lazy, err := FromBOCMultiRootWithOptions(bytes.Clone(boc), BOCParseOptions{AllowNonZeroLevelRoot: true, Lazy: true})
					if err != nil {
						t.Fatalf("size %d threshold %d: lazy parse: %v", size, threshold, err)
					}
					requireSameHashes(t, "lazy root", lazy[0], root)
					walkLazyCells(t, lazy[0], map[[2]Hash]bool{}, func(c *Cell) {
						requireKnownMeta("lazy cell", func(l int) Hash { return c.HashKey(l) }, func(l int) uint16 { return c.Depth(l) })
					})
				}
				ParallelBOCMinCells = oldThreshold

				view, err := OpenBOCView(bytes.NewReader(boc), int64(len(boc)), BOCViewOptions{})
				if err != nil {
					t.Fatalf("size %d: view: %v", size, err)
				}
				for idx := uint32(0); idx < view.Cells(); idx++ {
					meta, err := view.CellMeta(idx)
					if err != nil {
						t.Fatal(err)
					}
					requireKnownMeta("view cell", meta.HashAtLevel, meta.DepthAtLevel)
				}
				rootMeta, err := view.CellMeta(view.Roots()[0])
				if err != nil {
					t.Fatal(err)
				}
				for level := 0; level < 4; level++ {
					if rootMeta.HashAtLevel(level) != root.HashKey(level) {
						t.Fatalf("size %d: view root level %d hash mismatch", size, level)
					}
				}

				if root.getLevelMask().Mask == 0 {
					compressed, err := CompressBOC([]*Cell{root}, CompressionImprovedStructureLZ4, nil)
					if err != nil {
						t.Fatal(err)
					}
					decompressed, err := DecompressBOC(compressed, 64<<20, nil)
					if err != nil {
						t.Fatalf("size %d: decompress: %v", size, err)
					}
					decompressedRef := refCellHasher{}
					walkCells(decompressed[0], map[*Cell]bool{}, func(c *Cell) {
						decompressedRef.require(t, "decompressed cell", c)
					})
					requireSameHashes(t, "decompressed root", decompressed[0], root)
				}
			}
		}
	})
}
