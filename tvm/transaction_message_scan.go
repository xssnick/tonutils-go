package tvm

import (
	"errors"
	"github.com/xssnick/tonutils-go/address"
	"math/big"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

// One scan is retained across packing retries. Newly referenced StateInit and
// body roots add their own storage, while their previously seen children are free.
type transactionMessageScan struct {
	limit transactionUsage
	usage transactionUsage
	refs  uint64
	seen  map[cell.Hash]uint16
}

var errTransactionMessageScanLimit = errors.New("message storage limit reached")

func (s *transactionMessageScan) cell(c *cell.Cell) (uint16, error) {
	key := c.HashKey()
	if depth, ok := s.seen[key]; ok {
		return depth, nil
	}
	if s.seen == nil {
		s.seen = make(map[cell.Hash]uint16)
	}
	s.seen[key] = 0
	var sl cell.Slice
	if err := c.BeginParseInto(&sl); err != nil {
		return 0, err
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
	s.seen[key] = depth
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
