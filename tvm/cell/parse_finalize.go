package cell

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
)

// ParallelBOCMinCells sets the minimum number of cells in a parsed BoC before
// hash finalization is spread across CPU cores. Set it to 0 or a negative
// value to always finalize sequentially.
var ParallelBOCMinCells = 16384

const bocFinalizeMinCellsPerWorker = 128

func finalizeParsedCells(cells []Cell, rootsIndex []uint32, stored []storedHashesDepths, options BOCParseOptions) ([]*Cell, []Cell, error) {
	prewireParsedExtraHashes(cells)

	var err error
	if threshold := ParallelBOCMinCells; threshold > 0 && len(cells) >= threshold && runtime.GOMAXPROCS(0) > 1 {
		err = finalizeCellsParallel(cells, stored, options)
	} else {
		err = finalizeSequentialBOC(cells, stored, options)
	}
	if err != nil {
		return nil, nil, err
	}

	roots := make([]*Cell, len(rootsIndex))
	for i, idx := range rootsIndex {
		roots[i] = &cells[idx]
	}
	return roots, cells, nil
}

// prewireParsedExtraHashes pre-allocates extra hash storage for every cell
// that will need it in two batch allocations instead of two small allocations
// per cell during hash finalization. Pruned cells keep higher-level hashes in
// their payload and never use the extra storage.
//
// The storage is packed. A cell with level mask m computes popcount(m)+1
// hashes and keeps the ones above level 0 in extraHashes, so it uses exactly
// popcount(m) of the three slots — one for the level-1 cells that make up the
// entire spine of a Merkle proof. Each cell's extraHashes therefore points at
// a window of one shared slab that is precisely that long, rather than at its
// own [3]Hash: the windows overlap in the type of the pointer but never in the
// bytes a cell touches. That holds because every reader and writer of the
// slots derives its index from the cell's own level mask, which the parser set
// from the descriptor byte and finalization never changes: calculateHashes and
// applyTrustedStoredHashesDepths write slots 0..popcount(m)-1 and getHash reads
// the same range (applyTrustedStoredHashesDepths writes only hash0 on a pruned
// cell, and a pruned cell gets no window here). The two spare trailing slots
// keep the *[3]Hash conversion of the last window inside the slab. Copies of a
// cell's metadata — cloneCellMeta, CloneDetached, the merkle-update tables —
// read a window whole, and what they read past the cell's own slots is bytes
// they never look at again by the same index rule.
//
// Measured on a received mainnet candidate (23k cells, 15k of them above
// level 0), the slab is 0.5 MB instead of 1.4 MB.
func prewireParsedExtraHashes(cells []Cell) {
	extra, slots := 0, 0
	for i := range cells {
		c := &cells[i]
		if c.flags&cellFlagLevelMaskMask == 0 {
			continue
		}
		if c.resolveType() != PrunedCellType {
			extra++
			slots += c.getLevelMask().getHashIndex()
		}
	}
	if extra == 0 {
		return
	}

	metas := make([]cellMeta, extra)
	hashes := make([]Hash, slots+extraHashWindowSpare)
	k, off := 0, 0
	for i := range cells {
		c := &cells[i]
		// The counting pass resolved the type of every cell with levels.
		if c.flags&cellFlagLevelMaskMask == 0 || c.typ == cellTypeCachePruned {
			continue
		}
		metas[k].extraHashes = extraHashWindow(hashes, off)
		c.meta = &metas[k]
		off += c.getLevelMask().getHashIndex()
		k++
	}
}

// extraHashWindowSpare is how many slots a packed extra-hash slab carries past
// its last window, so that the window can be viewed as a *[3]Hash whatever its
// real length. A level mask is at most three bits, so a window is at most
// three slots and needs at most two of slack.
const extraHashWindowSpare = 2

// extraHashWindow is the *[3]Hash view of the packed window starting at off.
// The slab must extend at least three slots past off; see extraHashWindowSpare.
func extraHashWindow(slab []Hash, off int) *[3]Hash {
	return (*[3]Hash)(slab[off : off+3])
}

// extraHashSlots is how many of a cell's extraHashes slots it uses: one per
// significant level above zero. It is the window length of the packed layout
// and the number of slots a copy of the metadata has to carry over.
func (c *Cell) extraHashSlots() int {
	return c.getLevelMask().getHashIndex()
}

func finalizeParsedCell(c *Cell, storedMeta *storedHashesDepths, options BOCParseOptions, buf *cellHashBuf) error {
	if options.TrustedHashes && storedMeta != nil {
		if err := applyTrustedStoredHashesDepths(c, *storedMeta); err != nil {
			return err
		}
	} else {
		if err := c.calculateHashesWith(buf); err != nil {
			return err
		}
		if storedMeta != nil {
			if err := validateStoredHashesDepths(c, *storedMeta); err != nil {
				return err
			}
		}
	}
	return validateLoadedCell(c)
}

func finalizeCellsSequential(cells []Cell, stored []storedHashesDepths, options BOCParseOptions) error {
	var buf cellHashBuf
	storedIdx := len(stored) - 1
	for idx := len(cells) - 1; idx >= 0; idx-- {
		var storedMeta *storedHashesDepths
		if storedIdx >= 0 && stored[storedIdx].cellIndex == idx {
			storedMeta = &stored[storedIdx]
			storedIdx--
		}
		if err := finalizeParsedCell(&cells[idx], storedMeta, options, &buf); err != nil {
			return fmt.Errorf("invalid cell #%d: %w", idx, err)
		}
	}
	return nil
}

// finalizeCellsParallel finalizes cells wave by wave: cells of the same
// subtree height never depend on each other's hashes, so each wave is hashed
// concurrently while children are always finalized a wave earlier.
func finalizeCellsParallel(cells []Cell, stored []storedHashesDepths, options BOCParseOptions) error {
	// Compute structural heights using depth0 as scratch space; finalization
	// overwrites depth0 of every cell with the real depth later. Refs always
	// point to higher indexes, so the reverse pass sees children first.
	var counts [maxDepth + 2]uint32
	maxHeight := uint16(0)
	for idx := len(cells) - 1; idx >= 0; idx-- {
		c := &cells[idx]
		var height uint16
		refCnt := c.refsCount()
		for r := 0; r < refCnt; r++ {
			if h := c.refs[r].depth0 + 1; h > height {
				height = h
			}
		}
		// cell depth is at least the structural height at every level, so
		// deeper chains cannot pass depth validation anyway
		if height > maxDepth {
			return fmt.Errorf("invalid cell #%d: %w", idx, ErrCellDepthLimit)
		}
		c.depth0 = height
		counts[height]++
		if height > maxHeight {
			maxHeight = height
		}
	}

	return runCellWavesParallel(len(cells), counts[:int(maxHeight)+2], runtime.GOMAXPROCS(0),
		func(i int) uint16 { return cells[i].depth0 },
		func(idx int, buf, high *cellHashBuf) error {
			if err := finalizeEagerCell(&cells[idx], storedMetaFor(stored, idx), options, buf, high); err != nil {
				return fmt.Errorf("invalid cell #%d: %w", idx, err)
			}
			return nil
		})
}

// runCellWavesParallel runs fn for every index in [0, n) wave by wave in
// increasing height order: indexes of the same height run concurrently while
// all lower waves are guaranteed to be finished. heightAt is fully consumed
// before the first fn call. Every worker passes fn its own hash preimage
// scratch, reused across the cells it processes.
func runCellWavesParallel(n int, waveEnds []uint32, workers int, heightAt func(i int) uint16, fn func(idx int, buf, high *cellHashBuf) error) error {
	// Each caller supplied the counts per height and a trailing zero.
	// Fill each bucket backwards from its exclusive end. This
	// leaves its start in the same slot and preserves input order.
	maxHeight := len(waveEnds) - 2
	var widest int
	var end uint32
	for h, width := range waveEnds {
		widest = max(widest, int(width))
		end += width
		waveEnds[h] = end
	}
	order := make([]uint32, n)
	for i := n - 1; i >= 0; i-- {
		h := heightAt(i)
		waveEnds[h]--
		order[waveEnds[h]] = uint32(i)
	}
	workers = min(workers, widest/bocFinalizeMinCellsPerWorker)
	if workers < 2 {
		var buf, aux cellHashBuf
		for _, idx := range order {
			if err := fn(int(idx), &buf, &aux); err != nil {
				return err
			}
		}
		return nil
	}

	// Each worker reuses two hash buffers. Finish a whole wave
	// before starting any of its parents, even when the first error races
	// another worker. The caller participates in the same wave.
	bufs := make([][2]cellHashBuf, workers)
	var failed atomic.Bool
	var firstErr error

	// One shared cursor per height. A worker can take another
	// short run while a neighbour is still processing its first.
	var next atomic.Uint64
	consume := func(wave []uint32, buf *[2]cellHashBuf) {
		const group = 64
		for {
			start := next.Add(group) - group
			if start >= uint64(len(wave)) {
				return
			}
			for _, idx := range wave[start:min(start+group, uint64(len(wave)))] {
				if failed.Load() {
					return
				}
				if err := fn(int(idx), &buf[0], &buf[1]); err != nil {
					if failed.CompareAndSwap(false, true) {
						firstErr = err
					}
					return
				}
			}
		}
	}
	waves := make(chan []uint32, workers-1)
	var waveDone, workersDone sync.WaitGroup
	workersDone.Add(workers - 1)
	for i := 1; i < workers; i++ {
		go func() {
			defer workersDone.Done()
			for wave := range waves {
				consume(wave, &bufs[i])
				waveDone.Done()
			}
		}()
	}
	defer func() {
		close(waves)
		workersDone.Wait()
	}()

	for h := 0; h <= maxHeight; h++ {
		wave := order[waveEnds[h]:waveEnds[h+1]]
		chunks := min(workers, len(wave)/bocFinalizeMinCellsPerWorker)
		if chunks < 2 {
			for _, idx := range wave {
				if err := fn(int(idx), &bufs[0][0], &bufs[0][1]); err != nil {
					return err
				}
			}
			continue
		}

		// Reset the shared cursor only after the previous barrier.
		next.Store(0)
		waveDone.Add(chunks - 1)
		for i := 1; i < chunks; i++ {
			waves <- wave
		}
		consume(wave, &bufs[0])
		waveDone.Wait()
		if failed.Load() {
			return firstErr
		}
	}
	return nil
}

// storedMetaFor finds serialized hash metadata for a cell index; stored is
// sorted by cellIndex ascending.
func storedMetaFor(stored []storedHashesDepths, idx int) *storedHashesDepths {
	if len(stored) == 0 {
		return nil
	}

	lo, hi := 0, len(stored)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if stored[mid].cellIndex < idx {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(stored) && stored[lo].cellIndex == idx {
		return &stored[lo]
	}
	return nil
}
