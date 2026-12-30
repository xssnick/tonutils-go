package cell

import (
	"fmt"
	"math/big"
)

// Range collects every entry in key order using DefaultDictWalkBudget.
func (d *Dictionary) Range(rev bool, sgnd bool) ([]DictItem, error) {
	budget := DefaultDictWalkBudget
	return d.RangeWithBudget(&budget, rev, sgnd)
}

// RangeWithBudget collects every entry in key order using the supplied budget.
func (d *Dictionary) RangeWithBudget(budget *DictWalkBudget, rev bool, sgnd bool) ([]DictItem, error) {
	if d == nil {
		return []DictItem{}, nil
	}
	return fixedDictRange(d.tracedRoot(), d.keySz, rev, sgnd, dictWalk{}, budget)
}

// Iterator creates a lazy depth-first iterator. If a lazy or malformed child
// fails after construction, Next returns false and Err reports that failure.
func (d *Dictionary) Iterator(rev bool, sgnd bool) (*DictIterator, error) {
	return d.IteratorWithBudget(nil, rev, sgnd)
}

// IteratorInto starts a new traversal, reusing the iterator's stack and
// invalidating its borrowed views. A nil dictionary releases the previous
// tree and leaves the iterator empty.
func (d *Dictionary) IteratorInto(it *DictIterator, rev, sgnd bool) error {
	if d == nil {
		return it.init(nil, 0, rev, sgnd, dictWalk{}, nil)
	}
	return it.init(d.root, d.keySz, rev, sgnd, dictWalk{trace: d.trace}, nil)
}

// IteratorWithBudget charges each visited node to budget, including visits
// after Reset. A nil budget selects an unrestricted lazy iterator.
func (d *Dictionary) IteratorWithBudget(budget *DictWalkBudget, rev bool, sgnd bool) (*DictIterator, error) {
	if d == nil {
		return newDictIterator(nil, 0, rev, sgnd, dictWalk{}, budget)
	}
	return newDictIterator(d.root, d.keySz, rev, sgnd, dictWalk{trace: d.trace}, budget)
}

// IteratorAt creates a lazy iterator positioned at the nearest key to `key`
// in iteration order: for rev=false the first item is the smallest key >= key
// (> key when allowEq is false), for rev=true the largest key <= key (< key).
// Reset rewinds to the full range, not to the seek position.
func (d *Dictionary) IteratorAt(key *Cell, rev bool, sgnd bool, allowEq bool) (*DictIterator, error) {
	if d == nil {
		return newDictIterator(nil, 0, rev, sgnd, dictWalk{}, nil)
	}
	return newDictIteratorAt(d.root, d.keySz, key, rev, sgnd, allowEq, dictWalk{trace: d.trace})
}

// ForEachBorrowed visits every item in iterator order without materializing a
// key Cell or an owned value Slice per leaf. Each item is valid only for the
// duration of its callback; it must not be retained, nor read through RawCell:
// that hands out the iterator's scratch key cell.
func (d *Dictionary) ForEachBorrowed(rev bool, sgnd bool, fn DictBorrowedForeachFunc) error {
	if fn == nil || d == nil || d.root == nil {
		return nil
	}
	return walkBorrowedDict(d.root, d.keySz, rev, sgnd, dictWalk{trace: d.trace}, fn)
}

// ForEachRefValue visits every leaf of a dictionary whose values are exactly
// one reference. It validates the complete dictionary shape and returns the
// number of visited leaves without materializing keys or value slices.
func (d *Dictionary) ForEachRefValue(fn func(value *Cell) error) (int, error) {
	if d == nil {
		return 0, nil
	}
	if err := validateDictKeySize(d.keySz); err != nil {
		return 0, err
	}
	if d.root == nil {
		return 0, nil
	}
	return forEachPlainDictRefValue(d.root.withTraceCombined(d.trace), d.keySz, fn, nil)
}

// LookupNearestKey finds the next or previous key in the selected order.
func (d *Dictionary) LookupNearestKey(key *Cell, fetchNext bool, allowEq bool, invertFirst bool) (*Cell, *Slice, error) {
	if d == nil || d.root == nil {
		return nil, nil, ErrNoSuchKeyInDict
	}
	if key == nil || key.BitsSize() != d.keySz {
		return nil, nil, fmt.Errorf("incorrect key size")
	}

	return fixedDictLookupNearest(d.root, d.keySz, key, fetchNext, allowEq, invertFirst, dictWalk{trace: d.trace})
}

// LookupNearestKeyBySlice is LookupNearestKey using the first key-size
// remaining bits of key directly.
func (d *Dictionary) LookupNearestKeyBySlice(key *Slice, fetchNext bool, allowEq bool, invertFirst bool) (*Cell, *Slice, error) {
	if d == nil || d.root == nil {
		return nil, nil, ErrNoSuchKeyInDict
	}
	target, err := fixedDictKeySlice(key, d.keySz)
	if err != nil {
		return nil, nil, err
	}
	return fixedDictLookupNearestSlice(d.root, d.keySz, &target, nil, fetchNext, allowEq, invertFirst, dictWalk{trace: d.trace})
}

// LookupNearestKeyByInt is LookupNearestKey using stack-local integer key
// storage.
func (d *Dictionary) LookupNearestKeyByInt(key *big.Int, fetchNext bool, allowEq bool, invertFirst bool) (*Cell, *Slice, error) {
	if d == nil || d.root == nil {
		return nil, nil, ErrNoSuchKeyInDict
	}
	var builder Builder
	initIntKeyBuilder(key, d.keySz, &builder)
	keyCell := Cell{data: builder.data[:builder.usedBytes()], bitsSz: uint16(builder.bitsSz)}
	target := Slice{cell: &keyCell, bitEnd: keyCell.bitsSz}
	return fixedDictLookupNearestSlice(d.root, d.keySz, &target, nil, fetchNext, allowEq, invertFirst, dictWalk{trace: d.trace})
}

func (d *Dictionary) HasCommonPrefix(prefix *Cell) (bool, error) {
	if d == nil {
		return true, nil
	}
	return fixedDictHasCommonPrefix(d.tracedRoot(), d.keySz, prefix, dictWalk{})
}

func (d *Dictionary) GetCommonPrefix(limit ...uint) (*Cell, error) {
	if d == nil {
		return BeginCell().EndCell(), nil
	}
	maxLen := d.keySz
	if len(limit) > 0 && limit[0] < maxLen {
		maxLen = limit[0]
	}
	return fixedDictCommonPrefix(d.tracedRoot(), d.keySz, maxLen, dictWalk{})
}

func (d *Dictionary) ExtractPrefixSubdictRoot(prefix *Cell, removePrefix bool) (*Cell, error) {
	if d == nil {
		return nil, nil
	}
	root, _, err := extractPrefixSubdictRoot(d.root, d.keySz, prefix, removePrefix, dictWalk{trace: d.trace})
	if err != nil {
		return nil, err
	}
	return root, nil
}

func (d *Dictionary) CutPrefixSubdict(prefix *Cell, removePrefix bool) (bool, error) {
	if d == nil {
		return true, nil
	}
	if prefix != nil && prefix.BitsSize() > d.keySz && removePrefix {
		return false, nil
	}

	root, changed, err := extractPrefixSubdictRoot(d.root, d.keySz, prefix, removePrefix, dictWalk{trace: d.trace})
	if err != nil {
		return false, err
	}
	if removePrefix && prefix != nil && prefix.BitsSize() <= d.keySz {
		d.keySz -= prefix.BitsSize()
	}
	if changed {
		d.setRoot(root)
	}
	return true, nil
}

// CutPrefixSubdictBySlice is CutPrefixSubdict using all remaining prefix bits
// directly, without materializing a prefix cell.
func (d *Dictionary) CutPrefixSubdictBySlice(prefix *Slice, removePrefix bool) (bool, error) {
	if d == nil {
		return true, nil
	}

	var prefixView Slice
	if prefix != nil {
		prefixView = *prefix
		prefixView.refEnd = prefixView.refStart
		prefixView.trace = nil
	}
	return d.cutPrefixSubdictBySlice(prefixView, removePrefix)
}

// CutPrefixSubdictByInt is CutPrefixSubdict using a prefixBits-wide integer
// representation without finalizing and hashing an intermediate prefix cell.
func (d *Dictionary) CutPrefixSubdictByInt(prefix *big.Int, prefixBits uint, removePrefix bool) (bool, error) {
	if d == nil {
		return true, nil
	}

	var builder Builder
	initIntKeyBuilder(prefix, prefixBits, &builder)
	prefixCell := Cell{data: builder.data[:builder.usedBytes()], bitsSz: uint16(builder.bitsSz)}
	prefixView := Slice{cell: &prefixCell, bitEnd: prefixCell.bitsSz}
	return d.cutPrefixSubdictBySlice(prefixView, removePrefix)
}

func (d *Dictionary) cutPrefixSubdictBySlice(prefix Slice, removePrefix bool) (bool, error) {
	prefixLen := prefix.BitsLeft()
	if prefixLen > d.keySz && removePrefix {
		return false, nil
	}

	root, changed, err := extractPrefixSubdictRootSlice(d.root, d.keySz, prefix, removePrefix, nil, dictWalk{trace: d.trace})
	if err != nil {
		return false, err
	}
	if removePrefix && prefixLen <= d.keySz {
		d.keySz -= prefixLen
	}
	if changed {
		d.setRoot(root)
	}
	return true, nil
}

func (d *Dictionary) CheckForEach(fn DictForeachFunc, invertFirst bool, shuffle bool) (bool, error) {
	if d == nil {
		return true, nil
	}
	if fn == nil {
		return true, nil
	}
	if !shuffle {
		it, err := d.Iterator(false, invertFirst)
		if err != nil {
			return false, err
		}
		for it.Next() {
			item := it.Item()
			ok, err := fn(item.Value, item.Key)
			if err != nil || !ok {
				return ok, err
			}
		}
		if err = it.Err(); err != nil {
			return false, err
		}
		return true, nil
	}
	items, err := d.Range(false, invertFirst)
	if err != nil {
		return false, err
	}
	return fixedDictCheckForEach(items, fn, shuffle)
}

func (d *Dictionary) ValidateCheck(fn DictForeachFunc, invertFirst bool) (bool, error) {
	if d == nil {
		return true, nil
	}
	if err := validatePlainDictRoot(d.root, d.keySz); err != nil {
		return false, err
	}
	return d.CheckForEach(fn, invertFirst, false)
}

func (d *Dictionary) ValidateAll() bool {
	if d == nil {
		return true
	}
	return validatePlainDictRoot(d.root, d.keySz) == nil
}

func (d *Dictionary) Filter(fn DictFilterFunc) (int, error) {
	if d == nil || d.root == nil {
		return 0, nil
	}
	root, changes, err := fixedDictFilter(d.root, d.keySz, fn, dictWalk{trace: d.trace})
	if err != nil {
		return 0, err
	}
	if changes == 0 {
		return 0, nil
	}
	d.setRoot(root)
	return changes, nil
}
