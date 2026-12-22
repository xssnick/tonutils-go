package tvm

import (
	"errors"
	"math"
	"math/big"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

// Keep short message DAG walks on the stack. Once spilled, the map is
// the only source of truth, including depths written by a returning parent.
type transactionDepthSet struct {
	keys   [32]cell.Hash
	depths [32]uint16
	n      int
	spill  map[cell.Hash]uint16
}

func (s *transactionDepthSet) lookup(key cell.Hash) (uint16, bool) {
	if s.spill != nil {
		d, ok := s.spill[key]
		return d, ok
	}
	for i := 0; i < s.n; i++ {
		if s.keys[i][0] == key[0] && s.keys[i] == key {
			return s.depths[i], true
		}
	}
	return 0, false
}

func (s *transactionDepthSet) insert(key cell.Hash, depth uint16) {
	if s.spill == nil {
		if s.n < len(s.keys) {
			s.keys[s.n], s.depths[s.n] = key, depth
			s.n++
			return
		}
		s.spill = make(map[cell.Hash]uint16, 2*len(s.keys))
		for i, k := range s.keys {
			s.spill[k] = s.depths[i]
		}
	}
	s.spill[key] = depth
}

// transactionProofBoundary reports whether a loaded cell is a pruned branch
// standing in for content a proof left out, rather than a cell of the tree
// itself. Its bits are hashes of the missing subtree, so no size walk may
// count it: the reference raises VmVirtError from load_cell_slice_special
// (effective_level < level) and the whole emulation is abandoned. A pruned
// branch that is not virtualized is ordinary content under a Merkle cell and
// is counted like any other special cell.
//
// The walkers ask it only about special cells: the predicate is too large to
// inline, and an ordinary cell — nearly every cell of a message — should cost
// them a bit test, not a call.
func transactionProofBoundary(loaded *cell.Cell) bool {
	return loaded.GetType() == cell.PrunedCellType && loaded.IsVirtualized() &&
		loaded.EffectiveLevel() < loaded.ActualLevel()
}

// One scan is retained across packing retries. Newly referenced StateInit and
// body roots add their own storage, while their previously seen children are free.
type transactionMessageScan struct {
	limit transactionUsage
	usage transactionUsage
	refs  uint64
	seen  transactionDepthSet
	// deferBoundary keeps a proof boundary countable as the leaf it is stored
	// as and only records in boundary that the walk met one. It is for a walk
	// that does not stand where the reference computes the message size, so
	// that it cannot fail an emulation the reference completes; whoever sets
	// it settles the boundary with transactionSendBoundaryCheck.
	deferBoundary bool
	boundary      bool
}

var errTransactionMessageScanLimit = errors.New("message storage limit reached")

func (s *transactionMessageScan) cell(c *cell.Cell) (uint16, error) {
	key := c.HashKey()
	if depth, ok := s.seen.lookup(key); ok {
		return depth, nil
	}
	slot := s.seen.n
	s.seen.insert(key, 0)
	var sl cell.Slice
	if err := c.BeginParseInto(&sl); err != nil {
		return 0, err
	}
	// As in the reference, a cell is loaded before it is counted against the
	// limit: a boundary one past the limit still aborts, one the limit kept
	// the walk from reaching does not.
	if sl.IsSpecial() && transactionProofBoundary(sl.RawCell()) {
		if !s.deferBoundary {
			return 0, vmerr.Virtualization(1)
		}
		s.boundary = true
	}
	s.usage.cells++
	if s.usage.cells > s.limit.cells {
		return 0, errTransactionMessageScanLimit
	}
	s.usage.bits += uint64(sl.BitsLeft())
	s.refs += uint64(sl.RefsNum())
	if s.usage.bits > s.limit.bits {
		return 0, errTransactionMessageScanLimit
	}
	depth, err := s.children(&sl)
	if err != nil {
		return 0, err
	}
	switch sl.BaseCell().GetType() {
	case cell.MerkleProofCellType, cell.MerkleUpdateCellType:
		depth++
	}
	if depth != 0 {
		if s.seen.spill != nil {
			s.seen.spill[key] = depth
		} else {
			s.seen.depths[slot] = depth
		}
	}
	return depth, nil
}

func (s *transactionMessageScan) children(sl *cell.Slice) (uint16, error) {
	var depth uint16
	for sl.RefsNum() > 0 {
		ref, err := sl.LoadRefCell()
		if err != nil {
			return 0, err
		}
		d, err := s.cell(ref)
		if err != nil {
			return 0, err
		}
		depth = max(depth, d)
	}
	return depth, nil
}

func (s *transactionMessageScan) part(c *cell.Cell, inRef bool) (uint16, error) {
	if c == nil {
		return 0, nil
	}
	if inRef {
		return s.cell(c)
	}
	var sl cell.Slice
	if err := c.BeginParseInto(&sl); err != nil {
		return 0, err
	}
	return s.children(&sl)
}

func (s *transactionMessageScan) message(init *tlb.StateInit, body *cell.Cell, layout transactionOutboundLayout) (transactionMessageStatsResult, error) {
	var depth uint16
	if init != nil {
		state, err := tlb.ToCell(init)
		if err != nil {
			return transactionMessageStatsResult{}, err
		}
		depth, err = s.part(state, layout.stateInitInRef)
		if err != nil && err != errTransactionMessageScanLimit {
			return transactionMessageStatsResult{}, err
		}
	}
	bodyDepth, err := s.part(body, layout.bodyInRef)
	if err != nil && err != errTransactionMessageScanLimit {
		return transactionMessageStatsResult{}, err
	}
	return transactionMessageStatsResult{usage: s.usage, merkleDepth: max(depth, bodyDepth)}, nil
}

// transactionSendBoundaryCheck replays the size walk of a send action exactly
// as the reference performs it and fails with the virtualization error when
// that walk loads a proof boundary.
//
// Before global version 18 the action walks a message twice: once early for
// its Merkle depth, once where the reference computes the size, and neither
// walk is cut at the reference's cell limit. A boundary they meet may sit
// behind that limit, in which case the reference never loads it, fails the
// action with code 40 and an honest collator leaves the cell out of its
// proof. So those walks only record the boundary, and this replay — cut at
// maxCells like the reference, with no bit limit, in the reference's order of
// StateInit, body and (before extra currencies moved out of the size, below
// version 10) the extra-currency dictionary — decides whether it was loaded.
// Since version 18 the send path walks once under the limit and needs none
// of this.
func transactionSendBoundaryCheck(maxCells uint64, init *tlb.StateInit, body, extra *cell.Cell, layout transactionOutboundLayout) error {
	scan := transactionMessageScan{limit: transactionUsage{cells: maxCells, bits: math.MaxUint64}}
	if _, err := scan.message(init, body, layout); err != nil {
		return err
	}
	if extra == nil {
		return nil
	}
	if _, err := scan.cell(extra); err != nil && err != errTransactionMessageScanLimit {
		return err
	}
	return nil
}

// check caps a send against both the remaining action-phase budget and its
// affordable fine. Failed and skipped sends consume their visited storage.
func (s *transactionMessageScan) check(all transactionUsage, cfg *PreparedBlockchainConfig, acc *transactionRuntimeAccount, dst *address.Address, funds *big.Int, init *tlb.StateInit, body *cell.Cell, layout transactionOutboundLayout) (transactionMessageStatsResult, *big.Int, int32, error) {
	limits := transactionGetSizeLimits(cfg)
	var stats transactionMessageStatsResult
	if all.cells > limits.maxTotalMsgCells || all.bits > limits.maxTotalMsgBits {
		return stats, new(big.Int), 40, nil
	}
	maxCells := limits.maxMsgCells
	var prices *tlb.ConfigMsgForwardPrices
	if !acc.isSpecial {
		prices = transactionGetMsgForwardPrices(cfg, acc.addr, dst)
		maxCells, _ = transactionActionFineCellLimitWithPrices(prices, maxCells, funds)
	}
	s.limit = transactionUsage{cells: min(maxCells, limits.maxTotalMsgCells-all.cells), bits: min(limits.maxMsgBits, limits.maxTotalMsgBits-all.bits)}
	stats, err := s.message(init, body, layout)
	if err != nil {
		return stats, nil, 0, err
	}
	fine := transactionComputeActionFineForUsageWithLimit(prices, stats.usage, s.limit.cells)
	if stats.usage.cells > s.limit.cells || stats.usage.bits > s.limit.bits || stats.merkleDepth > 2 {
		return stats, fine, 40, nil
	}
	return stats, fine, 0, nil
}
