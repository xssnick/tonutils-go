package cell

import (
	"fmt"
	"sync"
)

// dictLoadManyParallelMinKeys is the smallest share of the keys worth a
// goroutine in Dictionary.LoadManyByBytes.
const dictLoadManyParallelMinKeys = 16

// dictLookup is one key of a batch of lookups with its place among the keys
// that the caller gave.
type dictLookup struct {
	key   []byte
	index int
}

// LoadManyByBytes looks many keys up in one merged pass over the tree. The
// keys descend together and part at the forks, so every node on the union of
// their paths is parsed once, where a loop of lookups walks one root-to-leaf
// path per key. The keys need no order, and the pass sorts nothing. A subtree that no key reaches is not parsed, so it stays out
// of the read set.
//
// visit is called once for every key that the dictionary holds, with the
// place of the key in keys and its value, and never for a key that it does
// not hold. The value is only valid during the call. A key may be given more
// than once. An error of visit ends the pass and is returned.
//
// parallelism is optional and defaults to 1. A larger value bounds the number
// of goroutines that walk disjoint subtrees at once, and visit is then called
// from them, for different keys at the same time. On one goroutine the keys
// are visited in their order in the dictionary, and a traced dictionary is
// read on one.
func (d *Dictionary) LoadManyByBytes(keys [][]byte, visit func(index int, value *Slice) error, parallelism ...int) error {
	if d == nil {
		return fmt.Errorf("dict is nil")
	}
	workers, err := augmentedBulkParallelism(parallelism)
	if err != nil {
		return err
	}
	if len(keys) == 0 || d.root == nil {
		return nil
	}
	if d.trace != nil || d.root.Trace() != nil {
		workers = 1
	}

	keyBytes := int(d.keySz+7) / 8
	items := make([]dictLookup, len(keys))
	for i, key := range keys {
		if len(key) < keyBytes {
			return fmt.Errorf("key %d is shorter than %d bits", i, d.keySz)
		}
		items[i] = dictLookup{key: key, index: i}
	}
	root := d.tracedRoot()
	return d.loadManyNode(root, root.Trace(), items, 0, min(workers, len(items)), visit)
}

// loadManyNode looks up items, which agree on their first pos bits, in the
// subtree of branch, which resolves the bits from pos on. It reorders items.
// A node is read as a single lookup reads it.
func (d *Dictionary) loadManyNode(branch *Cell, trace *Trace, items []dictLookup, pos uint, workers int, visit func(index int, value *Slice) error) error {
	remaining := d.keySz - pos
	fork := pos
	var left, right *Cell
	var leftTrace, rightTrace *Trace

	// A resident, untraced fork without a label needs only the next bit of
	// the keys, as in a single lookup.
	if trace == nil && remaining > 0 && branch.flags&(cellFlagSpecial|cellFlagLazy) == 0 &&
		(branch.meta == nil || branch.meta.viewLevel == 0) && isEmptyLabelDictFork(branch, false) {
		left, right = branch.refs[0], branch.refs[1]
		leftTrace, rightTrace = left.Trace(), right.Trace()
	} else {
		var node Slice
		if err := branch.BeginParseIntoWithTrace(&node, trace); err != nil {
			return err
		}
		if node.cell.IsSpecial() {
			resolved, err := resolveDictNodeCell(node.cell, trace, nil, "dict")
			if err != nil {
				return err
			}
			trace = CombineTraces(resolved.Trace(), trace)
			if err = resolved.BeginParseIntoWithTrace(&node, nil); err != nil {
				return err
			}
			node.SetTrace(trace)
		}
		var label Slice
		size, err := loadLabelView(&label, remaining, &node)
		if err != nil {
			return err
		}
		// A malformed fork is rejected even when its label misses the keys.
		if size < remaining && (node.bitStart != node.bitEnd || node.refEnd-node.refStart != 2) {
			return ErrInvalidDictForkNode
		}

		// Only the keys that continue with the label of the node are in its
		// subtree: they move to the front, and the others are not in the
		// dictionary.
		if size != 0 {
			kept := 0
			for i := range items {
				keyCell := Cell{data: items[i].key, bitsSz: uint16(d.keySz)}
				key := Slice{cell: &keyCell, bitStart: uint16(pos), bitEnd: uint16(d.keySz)}
				if dictLabelMatchesKey(&label, &key, size) {
					items[kept], items[i] = items[i], items[kept]
					kept++
				}
			}
			if kept == 0 {
				return nil
			}
			items = items[:kept]
		}

		if size == remaining {
			for i := range items {
				value := node
				if err = visit(items[i].index, &value); err != nil {
					return err
				}
			}
			return nil
		}

		fork = pos + size
		if left, leftTrace, err = node.refAndTraceAt(0); err != nil {
			return err
		}
		if right, rightTrace, err = node.refAndTraceAt(1); err != nil {
			return err
		}
	}

	// The keys part at the fork by their next bit: those of the left side
	// move to the front. A side that no key takes is not read.
	mid := 0
	for i := range items {
		if keyBitAt(items[i].key, fork) == 0 {
			items[mid], items[i] = items[i], items[mid]
			mid++
		}
	}
	lower, upper := items[:mid], items[mid:]

	if workers > 1 && len(lower) >= dictLoadManyParallelMinKeys && len(upper) >= dictLoadManyParallelMinKeys {
		// The two sides share no node, and each gets its part of the workers
		// by its keys. The left side reports its error first.
		leftWorkers := max(1, min(workers*len(lower)/len(items), workers-1))
		var leftErr error
		var wait sync.WaitGroup
		wait.Add(1)
		go func() {
			defer wait.Done()

			leftErr = d.loadManyNode(left, leftTrace, lower, fork+1, leftWorkers, visit)
		}()
		err := d.loadManyNode(right, rightTrace, upper, fork+1, workers-leftWorkers, visit)
		wait.Wait()
		if leftErr != nil {
			return leftErr
		}
		return err
	}

	if len(lower) != 0 {
		if err := d.loadManyNode(left, leftTrace, lower, fork+1, workers, visit); err != nil {
			return err
		}
	}
	if len(upper) != 0 {
		return d.loadManyNode(right, rightTrace, upper, fork+1, workers, visit)
	}
	return nil
}
