package tvm

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/big"
	mathbits "math/bits"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/internal/bigint"
	"github.com/xssnick/tonutils-go/internal/fee"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

func transactionMessageGas(gasOverride vm.Gas, now uint32, blockchainCfg *PreparedBlockchainConfig, addr *address.Address, balance, msgBalance *big.Int, msgType tlb.MsgType, isSpecial, historicalMessageGas bool) vm.Gas {
	if transactionGasConfigured(gasOverride) {
		return gasOverride
	}

	// Only an absent gas prices param (possible on lenient test configs) falls
	// back to the default profiles; a present param is honored literally, so a
	// configured zero gas limit computes to zero limits and skips with NO_GAS
	// instead of using a default profile.
	prices := blockchainCfg.gasPricesFor(transactionIsMasterchain(addr))
	if prices != nil {
		if historicalMessageGas {
			gasMax := prices.SpecialGasLimit
			if !isSpecial {
				gasMax = transactionGasBoughtForAccount(blockchainCfg, prices, balance, addr, now)
			}
			gasCredit := uint64(0)
			if msgType == tlb.MsgTypeExternalIn {
				gasCredit = min(prices.GasCredit, gasMax)
			}
			// Historical ordinary transactions buy their initial gas from the
			// message independently of the balance left after storage fees.
			// Preserve the real maximum: ACCEPT and SETGASLIMIT still use it.
			gasLimit := transactionGasBoughtFor(prices, msgBalance)
			return transactionGasFromLimits(gasMax, gasLimit, gasCredit)
		}
		if isSpecial {
			gasLimit := prices.SpecialGasLimit
			gasCredit := uint64(0)
			if msgType == tlb.MsgTypeExternalIn && prices.GasCredit > 0 {
				gasCredit = min(prices.GasCredit, gasLimit)
			}
			if !blockchainCfg.specialGasFull() {
				gasLimit = min(transactionGasBoughtFor(prices, msgBalance), gasLimit)
			}
			return transactionGasFromLimits(prices.SpecialGasLimit, gasLimit, gasCredit)
		}

		gasMax := transactionGasBoughtForAccount(blockchainCfg, prices, balance, addr, now)
		gasLimit := uint64(0)
		gasCredit := uint64(0)
		if msgType == tlb.MsgTypeExternalIn {
			gasCredit = min(prices.GasCredit, gasMax)
		} else {
			gasLimit = min(transactionGasBoughtForAccount(blockchainCfg, prices, msgBalance, addr, now), gasMax)
		}
		return transactionGasFromLimits(gasMax, gasLimit, gasCredit)
	}

	if msgType == tlb.MsgTypeInternal {
		if msgBalance == nil || !msgBalance.IsUint64() {
			return defaultInternalMessageGas(vm.Gas{}, 0)
		}
		return defaultInternalMessageGas(vm.Gas{}, msgBalance.Uint64())
	}
	return defaultExternalMessageGas(vm.Gas{})
}

func transactionTickTockGas(gasOverride vm.Gas, now uint32, blockchainCfg *PreparedBlockchainConfig, addr *address.Address, balance *big.Int, isSpecial bool) vm.Gas {
	if transactionGasConfigured(gasOverride) {
		return gasOverride
	}

	prices := blockchainCfg.gasPricesFor(transactionIsMasterchain(addr))
	if prices != nil {
		if isSpecial {
			limit := prices.SpecialGasLimit
			return transactionGasFromLimits(limit, limit, 0)
		}
		limit := transactionGasBoughtForAccount(blockchainCfg, prices, balance, addr, now)
		return transactionGasFromLimits(limit, limit, 0)
	}
	return defaultTickTockTransactionGas(vm.Gas{})
}

func transactionGasFromLimits(max, limit, credit uint64) vm.Gas {
	maxGas := transactionGasInt(max)
	limitGas := transactionGasInt(limit)
	creditGas := transactionGasInt(credit)
	return vm.Gas{
		Max:       maxGas,
		Limit:     limitGas,
		Credit:    creditGas,
		Base:      limitGas + creditGas,
		Remaining: limitGas + creditGas,
	}
}

func transactionGasInt(v uint64) int64 {
	return int64(v)
}

func transactionGasBoughtFor(prices *tlb.ConfigGasLimitsPrices, nanograms *big.Int) uint64 {
	if prices == nil {
		return 0
	}
	return transactionGasBoughtForLimit(prices, nanograms, prices.GasLimit)
}

func transactionGasBoughtForAccount(cfg *PreparedBlockchainConfig, prices *tlb.ConfigGasLimitsPrices, nanograms *big.Int, addr *address.Address, now uint32) uint64 {
	if prices == nil {
		return 0
	}
	if limit, ok := transactionGasLimitOverride(cfg, addr, now); ok {
		return transactionGasBoughtForLimit(prices, nanograms, limit)
	}
	return transactionGasBoughtForLimit(prices, nanograms, prices.GasLimit)
}

func transactionGasBoughtForLimit(prices *tlb.ConfigGasLimitsPrices, nanograms *big.Int, gasLimit uint64) uint64 {
	if prices == nil || nanograms == nil || nanograms.Sign() < 0 {
		return 0
	}

	// Every balance the chain can hold is a fraction of the total supply and
	// stays far below 2^64. A wider one can only be handed to the emulator
	// directly, and it is compared against a 128-bit threshold, so it keeps the
	// arbitrary-precision path.
	if !nanograms.IsUint64() {
		return transactionGasBoughtForLimitBig(prices, nanograms, gasLimit)
	}

	balance := nanograms.Uint64()
	if transactionMaxGasThresholdForLimit(prices, gasLimit).Cmp64(balance) <= 0 {
		return gasLimit
	}

	if balance < prices.FlatGasPrice {
		return 0
	}
	if prices.GasPrice == 0 {
		return gasLimit
	}

	// A quotient wider than uint64, or a sum that wraps, is what the big.Int
	// path rejects with !IsUint64 — both cap at the gas limit.
	bought, fits := fee.Shl64(balance-prices.FlatGasPrice, 16).DivU64(prices.GasPrice)
	if !fits {
		return gasLimit
	}

	bought, carry := mathbits.Add64(bought, prices.FlatGasLimit, 0)
	if carry != 0 || bought > gasLimit {
		return gasLimit
	}
	return bought
}

func transactionGasBoughtForLimitBig(prices *tlb.ConfigGasLimitsPrices, nanograms *big.Int, gasLimit uint64) uint64 {
	if nanograms.Cmp(transactionMaxGasThresholdForLimit(prices, gasLimit).Big()) >= 0 {
		return gasLimit
	}

	flatGasPrice := bigint.FromUint64(prices.FlatGasPrice)
	if nanograms.Cmp(flatGasPrice) < 0 {
		return 0
	}
	if prices.GasPrice == 0 {
		return gasLimit
	}

	remaining := new(big.Int).Sub(nanograms, flatGasPrice)
	remaining.Lsh(remaining, 16)
	remaining.Div(remaining, bigint.FromUint64(prices.GasPrice))
	remaining.Add(remaining, bigint.FromUint64(prices.FlatGasLimit))
	if !remaining.IsUint64() || remaining.Uint64() > gasLimit {
		return gasLimit
	}
	return remaining.Uint64()
}

func transactionMaxGasThresholdForLimit(prices *tlb.ConfigGasLimitsPrices, gasLimit uint64) fee.U128 {
	if prices == nil || gasLimit <= prices.FlatGasLimit {
		return fee.U128{Lo: transactionGasFlatPrice(prices)}
	}

	return fee.Mul64(prices.GasPrice, gasLimit-prices.FlatGasLimit).CeilShr(16).Add64(prices.FlatGasPrice)
}

type transactionGasLimitOverrideEntry struct {
	addr        *address.Address
	limit       uint64
	fromVersion uint32
	until       uint32
}

var transactionGasLimitOverrides = []transactionGasLimitOverrideEntry{
	{addr: address.MustParseRawAddr("0:FFBFD8F5AE5B2E1C7C3614885CB02145483DFAEE575F0DD08A72C366369211CD"), limit: 70_000_000, fromVersion: 5, until: 1_709_164_800},
	{addr: address.MustParseRawAddr("0:5E4A5F9DBA638789E6770C990D2959237ACA3BC19D15A734782C26CB19343CC6"), limit: 70_000_000, fromVersion: 9, until: 1_740_787_200},
	{addr: address.MustParseRawAddr("0:B755C43EE37925C30F547E2991E7C4C18C1CE4EC63EEA5743708DBAD868369FA"), limit: 70_000_000, fromVersion: 9, until: 1_740_787_200},
	{addr: address.MustParseRawAddr("0:61C016FC8EFA241AF7EB787451A1E571236DFB3EB389832AEC0212C0FB8AC10B"), limit: 70_000_000, fromVersion: 9, until: 1_740_787_200},
	{addr: address.MustParseRawAddr("0:A4A11A78384F92154A0C12761F2F7BC5E374F703335F5BC8F24C2E32CE4F1C26"), limit: 70_000_000, fromVersion: 9, until: 1_740_787_200},
	{addr: address.MustParseRawAddr("0:4DE480AB6ACEFD53C158126EF5C2CDF89FE64D210D0B44DA5C90E52C215DCE79"), limit: 70_000_000, fromVersion: 9, until: 1_740_787_200},
	{addr: address.MustParseRawAddr("0:436A76C2794A88E3FBFEC6B9C0374FC8DB046F10868B835420D9937973A665D4"), limit: 225_000_000, fromVersion: 9, until: 1_740_787_200},
}

func transactionGasLimitOverride(cfg *PreparedBlockchainConfig, addr *address.Address, now uint32) (uint64, bool) {
	if addr == nil || addr.Type() != address.StdAddress {
		return 0, false
	}
	addrData := addr.Data()
	if len(addrData) != 32 {
		return 0, false
	}

	version := cfg.globalVersion()
	workchain := addr.Workchain()
	for _, override := range transactionGasLimitOverrides {
		if version >= override.fromVersion && now < override.until && workchain == override.addr.Workchain() && bytes.Equal(addrData, override.addr.Data()) {
			return override.limit, true
		}
	}
	return 0, false
}

func transactionGasFlatPrice(prices *tlb.ConfigGasLimitsPrices) uint64 {
	if prices == nil {
		return 0
	}
	return prices.FlatGasPrice
}

func transactionCeilShiftRight(x *big.Int, bits uint) *big.Int {
	if x == nil || x.Sign() == 0 {
		return new(big.Int)
	}

	out := new(big.Int).Rsh(x, bits)
	if transactionLowBitsNonZero(x, bits) {
		out.Add(out, bigint.FromInt64(1))
	}
	return out
}

func transactionLowBitsNonZero(x *big.Int, bits uint) bool {
	for i := uint(0); i < bits; i++ {
		if x.Bit(int(i)) != 0 {
			return true
		}
	}
	return false
}

func transactionGasConfigured(g vm.Gas) bool {
	return g.Max != 0 || g.Limit != 0 || g.Credit != 0
}

func transactionPrecompiledGasUsage(value *big.Int) (int64, bool, error) {
	if value == nil {
		return 0, false, nil
	}
	if value.Sign() < 0 {
		return 0, false, fmt.Errorf("precompiled gas usage is negative")
	}
	if !value.IsInt64() {
		return 0, false, fmt.Errorf("precompiled gas usage exceeds int64")
	}
	return value.Int64(), true, nil
}

// transactionApplyPrecompiledGasConfig resolves the precompiled-contract gas
// usage for code from the prepared config (param 45) and adjusts the compute
// gas accordingly. The resolved usage is stored in env for the c7 tuple and
// the final gas accounting.
func transactionApplyPrecompiledGasConfig(blockchainCfg *PreparedBlockchainConfig, code *cell.Cell, addr *address.Address, isSpecial bool, gas vm.Gas, env *transactionExecEnv) (vm.Gas, *tlb.ComputeSkipReason) {
	usage := blockchainCfg.precompiledGasUsage(code)
	if usage == nil {
		return gas, nil
	}
	env.precompiledGasUsage = usage

	// The transaction allowance is uint64; the VM receives a signed cast.
	// External messages may buy gas up to the account maximum at ACCEPT.
	limit := gas.Limit
	if env.msg.MsgType == tlb.MsgTypeExternalIn {
		limit = gas.Max
	}
	if usage.Cmp(new(big.Int).SetUint64(uint64(limit))) > 0 {
		return gas, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonNoGas}
	}
	return transactionPrecompiledFallbackGas(gas, transactionPrecompiledFallbackLimit(blockchainCfg, addr, isSpecial)), nil
}

func transactionPrecompiledFallbackLimit(blockchainCfg *PreparedBlockchainConfig, addr *address.Address, isSpecial bool) uint64 {
	prices := blockchainCfg.gasPricesFor(transactionIsMasterchain(addr))
	if prices == nil {
		return 0
	}
	if isSpecial {
		return prices.SpecialGasLimit
	}
	return prices.GasLimit
}

func transactionPrecompiledFallbackGas(gas vm.Gas, rawLimit uint64) vm.Gas {
	max := transactionGasInt(rawLimit)
	limit := max
	credit := int64(0)
	if gas.Credit != 0 {
		limit = 0
		credit = max
	}
	return vm.Gas{
		Max:       max,
		Limit:     limit,
		Credit:    credit,
		Base:      limit + credit,
		Remaining: limit + credit,
	}
}

func transactionComputeForwardFeeForMessage(cfg *PreparedBlockchainConfig, srcAddr, dstAddr *address.Address, msgCell *cell.Cell) (*big.Int, error) {
	usage, err := transactionMessageTailUsage(msgCell)
	if err != nil {
		return nil, err
	}
	return transactionComputeForwardFeeForUsage(cfg, srcAddr, dstAddr, usage), nil
}

func transactionComputeForwardFeeForUsage(cfg *PreparedBlockchainConfig, srcAddr, dstAddr *address.Address, usage transactionUsage) *big.Int {
	prices := transactionGetMsgForwardPrices(cfg, srcAddr, dstAddr)
	return transactionComputeForwardFeeWithPrices(prices, usage.cells, usage.bits)
}

// The transaction engine stores forward fees in a uint64. Keep the public
// TLB price calculation arbitrary-precision for TVM opcodes, and truncate only
// at the transaction boundary to match the reference implementation.
func transactionComputeForwardFeeWithPrices(prices *tlb.ConfigMsgForwardPrices, cells, bits uint64) *big.Int {
	if prices == nil {
		return bigint.FromInt64(0)
	}

	fee := prices.ComputeForwardFee(cells, bits)
	return fee.SetUint64(fee.Uint64())
}

// The reference compares a suggested big-int fee with the uint64 computed fee
// after casting the latter to signed long long. Consequently, a computed value
// above MaxInt64 never replaces the suggestion. A nil suggestion represents
// the forced zero used for external messages and since global version 8.
func transactionSelectComputedMessageFee(computed, suggested *big.Int) *big.Int {
	if computed.Uint64() <= math.MaxInt64 {
		if suggested == nil || (suggested.Sign() >= 0 && suggested.BitLen() <= 63 && suggested.Cmp(computed) < 0) {
			return computed
		}
	}
	if suggested != nil {
		return suggested
	}
	return bigint.FromInt64(0)
}

func transactionComputeIHRFee(cfg *PreparedBlockchainConfig, srcAddr, dstAddr *address.Address, fwdFee *big.Int, ihrDisabled bool) *big.Int {
	if ihrDisabled || fwdFee == nil || fwdFee.Sign() == 0 {
		return bigint.FromInt64(0)
	}
	prices := transactionGetMsgForwardPrices(cfg, srcAddr, dstAddr)
	if prices == nil || prices.IHRFactor == 0 {
		return bigint.FromInt64(0)
	}

	fee := bigint.FromUint64(uint64(prices.IHRFactor))
	fee.Mul(fee, fwdFee)
	fee.Rsh(fee, 16)
	return fee.SetUint64(fee.Uint64())
}

func transactionFirstPartForwardFee(cfg *PreparedBlockchainConfig, srcAddr, dstAddr *address.Address, fwdFee *big.Int) *big.Int {
	if fwdFee == nil || fwdFee.Sign() == 0 {
		return bigint.FromInt64(0)
	}
	prices := transactionGetMsgForwardPrices(cfg, srcAddr, dstAddr)
	if prices == nil || prices.FirstFrac == 0 {
		return bigint.FromInt64(0)
	}

	fee := bigint.FromUint64(uint64(prices.FirstFrac))
	fee.Mul(fee, fwdFee)
	return fee.Rsh(fee, 16)
}

func transactionGetMsgForwardPrices(cfg *PreparedBlockchainConfig, srcAddr, dstAddr *address.Address) *tlb.ConfigMsgForwardPrices {
	return cfg.msgForwardPricesFor(transactionIsMasterchain(srcAddr) || transactionIsMasterchain(dstAddr))
}

// transactionOutboundInternalMessageFeeUsage is the size walk of an internal
// send below global version 18. It counts a proof boundary as a leaf, as it
// has no cell limit to tell whether the reference would load it: the send
// path settles that with transactionSendBoundaryCheck.
func transactionOutboundInternalMessageFeeUsage(cfg *PreparedBlockchainConfig, msg *tlb.InternalMessage, layout transactionOutboundLayout) (transactionUsage, error) {
	collector := newTransactionUsageCollector()
	collector.deferBoundary = true
	usage := transactionUsage{}

	if msg.StateInit != nil {
		stateCell, err := tlb.ToCell(msg.StateInit)
		if err != nil {
			return transactionUsage{}, err
		}
		stateUsage, err := collector.addCell(stateCell, !layout.stateInitInRef)
		if err != nil {
			return transactionUsage{}, err
		}
		usage = transactionAddUsage(usage, stateUsage)
	}
	if msg.Body != nil {
		bodyUsage, err := collector.addCell(msg.Body, !layout.bodyInRef)
		if err != nil {
			return transactionUsage{}, err
		}
		usage = transactionAddUsage(usage, bodyUsage)
	}
	if cfg.globalVersion() < 10 && msg.ExtraCurrencies != nil {
		extraUsage, err := collector.addCell(msg.ExtraCurrencies.AsCell(), false)
		if err != nil {
			return transactionUsage{}, err
		}
		usage = transactionAddUsage(usage, extraUsage)
	}

	return usage, nil
}

// transactionOutboundExternalMessageFeeUsage is the external counterpart of
// transactionOutboundInternalMessageFeeUsage, with the same boundary rule.
func transactionOutboundExternalMessageFeeUsage(msg *tlb.ExternalMessageOut, layout transactionOutboundLayout) (transactionUsage, error) {
	collector := newTransactionUsageCollector()
	collector.deferBoundary = true
	usage := transactionUsage{}

	if msg.StateInit != nil {
		stateCell, err := tlb.ToCell(msg.StateInit)
		if err != nil {
			return transactionUsage{}, err
		}
		stateUsage, err := collector.addCell(stateCell, !layout.stateInitInRef)
		if err != nil {
			return transactionUsage{}, err
		}
		usage = transactionAddUsage(usage, stateUsage)
	}
	if msg.Body != nil {
		bodyUsage, err := collector.addCell(msg.Body, !layout.bodyInRef)
		if err != nil {
			return transactionUsage{}, err
		}
		usage = transactionAddUsage(usage, bodyUsage)
	}

	return usage, nil
}

func transactionOutboundInternalMessageActionUsage(cfg *PreparedBlockchainConfig, msg *tlb.InternalMessage, msgCell *cell.Cell, layout transactionOutboundLayout) (transactionUsage, error) {
	root, err := transactionLoadedCell(msgCell)
	if err != nil {
		return transactionUsage{}, err
	}
	if root == nil {
		return transactionUsage{}, nil
	}

	tailUsage, err := transactionOutboundInternalMessageFeeUsage(cfg, msg, layout)
	if err != nil {
		return transactionUsage{}, err
	}
	return transactionAddUsage(transactionUsage{
		cells: 1,
		bits:  uint64(root.BitsSize()),
	}, tailUsage), nil
}

func transactionMessageTailUsage(root *cell.Cell) (transactionUsage, error) {
	usage, err := transactionCollectUsage(root)
	if err != nil {
		return transactionUsage{}, err
	}
	if root == nil || usage.cells == 0 {
		return transactionUsage{}, nil
	}

	loaded, err := transactionLoadedCell(root)
	if err != nil {
		return transactionUsage{}, err
	}
	usage.cells--
	rootBits := uint64(loaded.BitsSize())
	if usage.bits >= rootBits {
		usage.bits -= rootBits
	} else {
		usage.bits = 0
	}
	return usage, nil
}

type transactionMessageStatsResult struct {
	usage       transactionUsage
	totalUsage  transactionUsage
	totalRefs   uint64
	merkleDepth uint16
	// boundary is set only by a deferring walk that met a proof boundary;
	// see transactionMessageScan.deferBoundary.
	boundary bool
}

// transactionMessageStats measures a whole message cell with no limit: the
// root is free, everything below it is counted. That is how the reference
// sizes an inbound external message, and there a proof boundary anywhere below
// the root fails with the virtualization error.
//
// deferBoundary is for the early walk of a send action below global version
// 18. It runs before the reference would compute the message size, and several
// checks in between fail the action without loading the message at all, so it
// only records the boundary in the result; the send path settles it with
// transactionSendBoundaryCheck where the reference computes the size.
func transactionMessageStats(root *cell.Cell, deferBoundary bool) (transactionMessageStatsResult, error) {
	var stats transactionMessageStatsResult
	if root == nil {
		return stats, nil
	}

	scan := transactionMessageScan{limit: transactionUsage{cells: math.MaxUint64, bits: math.MaxUint64}, deferBoundary: deferBoundary}
	var sl cell.Slice
	if err := root.BeginParseInto(&sl); err != nil {
		return stats, err
	}
	rootBits, rootRefs := uint64(sl.BitsLeft()), uint64(sl.RefsNum())
	kind := sl.RawCell().GetType()
	depth, err := scan.children(&sl)
	if err != nil {
		return stats, err
	}
	if kind == cell.MerkleProofCellType || kind == cell.MerkleUpdateCellType {
		depth++
	}
	stats.usage = scan.usage
	stats.totalUsage = transactionUsage{cells: scan.usage.cells + 1, bits: scan.usage.bits + rootBits}
	stats.totalRefs = scan.refs + rootRefs
	stats.merkleDepth = depth
	stats.boundary = scan.boundary
	return stats, nil
}

func transactionComputeGasFee(cfg *PreparedBlockchainConfig, addr *address.Address, gasUsed uint64) *big.Int {
	prices := cfg.gasPricesFor(transactionIsMasterchain(addr))
	if prices == nil {
		return bigint.FromInt64(0)
	}

	return prices.ComputeGasPrice(gasUsed)
}

// ErrExternalRejected marks an inbound external message the reference refuses
// before the compute phase: it is dropped without a transaction, and the fault
// lies in the message and not in the execution.
var ErrExternalRejected = errors.New("external message rejected")

// ExternalMessageTooLargeError describes a received external BOC that exceeds
// the node's size bound for its reachable cells.
type ExternalMessageTooLargeError struct {
	Size  uint64
	Limit uint64
}

func (e *ExternalMessageTooLargeError) Error() string {
	return fmt.Sprintf("serialized external message has %d bytes, limit %d", e.Size, e.Limit)
}

func (msg *PreparedMessage) prepareImport(cfg *PreparedBlockchainConfig, acc *transactionRuntimeAccount, wireSize uint64) (*big.Int, error) {
	if msg.externalStats == nil {
		return nil, nil
	}
	if err := msg.validateExternal(cfg); err != nil {
		return nil, err
	}
	var fee *big.Int
	if !acc.isSpecial {
		prices := cfg.msgForwardPricesFor(transactionIsMasterchain(acc.addr))
		if prices != nil {
			usage := msg.externalStats.usage
			fee = transactionComputeForwardFeeWithPrices(prices, usage.cells, usage.bits)
			if acc.balance.Cmp(fee) < 0 {
				return nil, fmt.Errorf("%w: external import fees exceed account balance", ErrExternalRejected)
			}
		}
	}
	if wireSize != 0 {
		limit := msg.externalMessageSizeLimit()
		if wireSize > limit {
			return nil, &ExternalMessageTooLargeError{Size: wireSize, Limit: limit}
		}
	}
	return fee, nil
}

func transactionComputeStorageFee(cfg *PreparedBlockchainConfig, acc *transactionRuntimeAccount, now uint32, historical bool) (*big.Int, error) {
	if now < acc.storageInfo.LastPaid {
		return nil, fmt.Errorf("transaction unix time %d is before account last_paid %d", now, acc.storageInfo.LastPaid)
	}

	// total stays nil while no term exists, and nil is the returned form of
	// "no storage fee": every consumer (applyStoragePhase's nil-and-sign
	// check) already treats nil as zero, so the common fee-less account does
	// not pay an allocation for it. A non-nil result is a fresh private value.
	var total *big.Int
	if acc.storageInfo.DuePayment != nil && acc.storageInfo.DuePayment.NanoRef().Sign() > 0 {
		total = bigint.Set(acc.storageInfo.DuePayment.NanoRef())
	}
	if acc.isSpecial {
		return total, nil
	}

	usage := acc.storageInfo.StorageUsed
	if usage.CellsUsed == nil || usage.BitsUsed == nil || now <= acc.storageInfo.LastPaid || acc.storageInfo.LastPaid == 0 {
		return total, nil
	}

	fee, err := cfg.computeStorageFee(transactionIsMasterchain(acc.addr), acc.storageInfo.LastPaid, now, usage.BitsUsed.Uint64(), usage.CellsUsed.Uint64(), historical)
	if err != nil {
		return nil, err
	}
	if total == nil {
		// computeStorageFee built fee for this call alone; take it as the total.
		return fee, nil
	}
	total.Add(total, fee)
	return total, nil
}

func transactionGetSizeLimits(cfg *PreparedBlockchainConfig) transactionSizeLimits {
	return cfg.sizeLimits
}

func transactionCheckOutboundMessageStatsSize(cfg *PreparedBlockchainConfig, srcAddr, dstAddr *address.Address, stats transactionMessageStatsResult, available *big.Int, isSpecial, actionFineEnabled bool) (int32, *big.Int) {
	limits := transactionGetSizeLimits(cfg)
	if isSpecial || !actionFineEnabled {
		if stats.usage.bits <= limits.maxMsgBits && stats.usage.cells <= limits.maxMsgCells && stats.merkleDepth <= 2 {
			return 0, bigint.FromInt64(0)
		}
		return 40, bigint.FromInt64(0)
	}

	prices := transactionGetMsgForwardPrices(cfg, srcAddr, dstAddr)
	maxCells, limitedByFunds := transactionActionFineCellLimitWithPrices(prices, limits.maxMsgCells, available)
	fine := transactionComputeActionFineForUsageWithLimit(prices, stats.usage, maxCells)
	if stats.usage.bits <= limits.maxMsgBits && stats.usage.cells <= maxCells && stats.merkleDepth <= 2 {
		return 0, bigint.FromInt64(0)
	}
	if limitedByFunds && stats.usage.cells > maxCells {
		return 40, fine
	}
	return 40, fine
}

func (p *PreparedMessage) validateExternal(cfg *PreparedBlockchainConfig) error {
	if p.externalStats == nil {
		return nil
	}

	msg := p.msg.AsExternalIn()
	if cfg.globalVersion() >= 18 && msg.StateInit != nil && msg.StateInit.Lib != nil && msg.StateInit.Lib.AsCell() != nil {
		return fmt.Errorf("%w: inbound external StateInit carries libraries", ErrExternalRejected)
	}
	dst := msg.DstAddr
	if cfg.globalVersion() >= 10 && (dst == nil || dst.Type() != address.StdAddress || dst.Anycast() != nil) {
		return fmt.Errorf("%w: invalid inbound external message destination", ErrExternalRejected)
	}

	limits := transactionGetSizeLimits(cfg)
	if p.cell.Depth() > limits.maxExtMsgDepth {
		return fmt.Errorf("%w: inbound external message depth exceeds limit", ErrExternalRejected)
	}

	stats := p.externalStats
	if stats.usage.bits > limits.maxMsgBits || stats.usage.cells > limits.maxMsgCells {
		return fmt.Errorf("%w: inbound external message size exceeds limit", ErrExternalRejected)
	}

	if stats.merkleDepth > 2 {
		return fmt.Errorf("%w: inbound external message merkle depth exceeds limit", ErrExternalRejected)
	}
	return nil
}

func transactionComputeActionFine(cfg *PreparedBlockchainConfig, srcAddr, dstAddr *address.Address, msgCell *cell.Cell, available *big.Int) (*big.Int, error) {
	usage, err := transactionMessageTailUsage(msgCell)
	if err != nil {
		return nil, err
	}
	return transactionComputeActionFineForUsage(cfg, srcAddr, dstAddr, usage, available), nil
}

func transactionComputeActionFineForUsage(cfg *PreparedBlockchainConfig, srcAddr, dstAddr *address.Address, usage transactionUsage, available *big.Int) *big.Int {
	prices := transactionGetMsgForwardPrices(cfg, srcAddr, dstAddr)
	maxCells, _ := transactionActionFineCellLimitWithPrices(prices, transactionGetSizeLimits(cfg).maxMsgCells, available)
	return transactionComputeActionFineForUsageWithLimit(prices, usage, maxCells)
}

func transactionComputeActionFineForUsageWithLimit(prices *tlb.ConfigMsgForwardPrices, usage transactionUsage, maxCells uint64) *big.Int {
	if prices == nil {
		return bigint.FromInt64(0)
	}
	finePerCell := (prices.CellPrice >> 16) / 4
	if finePerCell == 0 {
		return bigint.FromInt64(0)
	}

	fineCells := usage.cells
	if fineCells > maxCells {
		fineCells = maxCells
	}

	// Both operands are uint64 in the reference action engine.
	return bigint.FromUint64(finePerCell * fineCells)
}

func transactionActionFineCellLimitWithPrices(prices *tlb.ConfigMsgForwardPrices, maxCells uint64, available *big.Int) (uint64, bool) {
	if prices == nil || available == nil {
		return maxCells, false
	}
	finePerCell := (prices.CellPrice >> 16) / 4
	if finePerCell == 0 {
		return maxCells, false
	}

	// Preserve the reference uint64 multiplication before comparing with the
	// arbitrary-precision account balance.
	maxFine := bigint.FromUint64(maxCells * finePerCell)
	if available.Cmp(maxFine) >= 0 {
		return maxCells, false
	}
	finePerCellInt := bigint.FromUint64(finePerCell)
	cells := new(big.Int).Div(available, finePerCellInt)
	if !cells.IsUint64() {
		return 0, true
	}
	return cells.Uint64(), true
}

func transactionSendActionFineFunds(remaining, msgBalance, messageValue, gasFees, currentActionFine *big.Int, mode uint8) (*big.Int, bool) {
	funds := transactionBigOrZero(remaining)
	if mode&0x80 != 0 || mode&1 != 0 {
		return funds, true
	}

	valueFunds := transactionBigOrZero(messageValue)
	if mode&0x40 != 0 {
		if msgBalance != nil {
			valueFunds.Add(valueFunds, msgBalance)
		}
		if gasFees != nil {
			valueFunds.Sub(valueFunds, gasFees)
		}
		if currentActionFine != nil {
			valueFunds.Sub(valueFunds, currentActionFine)
		}
		if valueFunds.Sign() < 0 {
			return nil, false
		}
	}
	if valueFunds.Cmp(funds) < 0 {
		funds = valueFunds
	}
	return funds, true
}

func transactionComputeSendActionFineForUsage(cfg *PreparedBlockchainConfig, srcAddr, dstAddr *address.Address, usage transactionUsage, remaining, msgBalance, messageValue, gasFees, currentActionFine *big.Int, mode uint8) (*big.Int, uint64, bool) {
	prices := transactionGetMsgForwardPrices(cfg, srcAddr, dstAddr)
	if prices == nil {
		return bigint.FromInt64(0), transactionGetSizeLimits(cfg).maxMsgCells, false
	}
	finePerCell := (prices.CellPrice >> 16) / 4
	if finePerCell == 0 {
		return bigint.FromInt64(0), transactionGetSizeLimits(cfg).maxMsgCells, false
	}

	limits := transactionGetSizeLimits(cfg)
	maxCells := limits.maxMsgCells
	limitedByFunds := false
	funds, ok := transactionSendActionFineFunds(remaining, msgBalance, messageValue, gasFees, currentActionFine, mode)
	if !ok {
		funds = bigint.FromInt64(0)
	}

	// Preserve the reference uint64 multiplication before comparing with the
	// arbitrary-precision account balance.
	maxFine := bigint.FromUint64(maxCells * finePerCell)
	if funds.Cmp(maxFine) < 0 {
		finePerCellInt := bigint.FromUint64(finePerCell)
		cells := new(big.Int).Div(funds, finePerCellInt)
		if cells.IsUint64() {
			maxCells = cells.Uint64()
		} else {
			maxCells = 0
		}
		limitedByFunds = true
	}

	fineCells := usage.cells
	if fineCells > maxCells {
		fineCells = maxCells
	}
	fine := bigint.FromUint64(finePerCell * fineCells)
	return fine, maxCells, limitedByFunds
}

// transactionMaxStateMerkleDepth is how deep the cells of an account state may
// be nested in Merkle proofs and updates.
const transactionMaxStateMerkleDepth = 2

// transactionAccountStateExceedsLimits checks the StateInit an inbound message
// brings for acc. It is always counted from scratch: the message is accepted or
// refused before the account changes, so the storage stat must not learn of it.
func transactionAccountStateExceedsLimits(acc *transactionRuntimeAccount, code, data *cell.Cell, libs *cell.Dictionary, cfg *PreparedBlockchainConfig) (bool, error) {
	if transactionCellEqual(acc.code, code) && transactionCellEqual(acc.data, data) && transactionDictEqual(acc.libraries, libs) {
		return false, nil
	}

	cells, err := transactionCountStateCells(code, data, libs)
	if errors.Is(err, errTransactionStateMerkleDepth) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return transactionStateSizeExceedsLimits(acc, cells, acc.libraries, libs, cfg)
}

// transactionFinalStateExceedsLimits checks the state the action phase leaves.
// An account with a storage stat counts it there, and keeps the result for the
// final account state unless the check refuses it.
func transactionFinalStateExceedsLimits(acc *transactionRuntimeAccount, code, data *cell.Cell, libs *cell.Dictionary, cfg *PreparedBlockchainConfig, loaded vm.LoadedCells) (bool, error) {
	if acc.isSpecial {
		return false, nil
	}
	oldCode, oldData, oldLibraries := acc.code, acc.data, acc.libraries
	if acc.activated && acc.storageStat != nil {
		// The stat describes the account before activation, which had no state
		// of its own. Without a stat the StateInit was already checked.
		oldCode, oldData, oldLibraries = nil, nil, nil
	}
	if transactionCellEqual(oldCode, code) && transactionCellEqual(oldData, data) && transactionDictEqual(oldLibraries, libs) {
		return false, nil
	}

	var stat *transactionAccountStorageStat
	var cells uint64
	var err error
	if acc.storageStat != nil {
		stat = acc.storageStat.child(acc.onStorageStatLoad)
		if err = stat.addHint(loaded); err != nil {
			return false, err
		}
		roots, rootsNum := transactionStateRoots(code, data, libs)
		err = stat.replaceRoots(roots, rootsNum, true)
		cells = stat.totalCells
	} else {
		cells, err = transactionCountStateCells(code, data, libs)
	}
	if err != nil && !errors.Is(err, errTransactionStateMerkleDepth) {
		return false, err
	}

	exceeds := err != nil
	if !exceeds {
		if exceeds, err = transactionStateSizeExceedsLimits(acc, cells, oldLibraries, libs, cfg); err != nil {
			return false, err
		}
	}
	if exceeds {
		// The old state stays, so the final account starts from the old stat.
		stat = nil
	}
	acc.pendingStorageStat = stat
	return exceeds, nil
}

func transactionStateRoots(code, data *cell.Cell, libs *cell.Dictionary) ([4]*cell.Cell, int) {
	var roots [4]*cell.Cell
	rootsNum := 0
	for _, root := range [...]*cell.Cell{code, data, transactionLibrariesRoot(libs)} {
		if root != nil {
			roots[rootsNum] = root
			rootsNum++
		}
	}
	return roots, rootsNum
}

func transactionLibrariesRoot(libs *cell.Dictionary) *cell.Cell {
	if libs == nil || libs.IsEmpty() {
		return nil
	}
	return libs.AsCell()
}

// transactionCountStateCells counts a state from scratch.
func transactionCountStateCells(code, data *cell.Cell, libs *cell.Dictionary) (uint64, error) {
	stats, err := transactionCellStatsForRoots(true, code, data, transactionLibrariesRoot(libs))
	if err != nil {
		return 0, err
	}
	if stats.merkleDepth > transactionMaxStateMerkleDepth {
		return 0, errTransactionStateMerkleDepth
	}
	return stats.usage.cells, nil
}

func transactionStateSizeExceedsLimits(acc *transactionRuntimeAccount, cells uint64, oldLibraries, libs *cell.Dictionary, cfg *PreparedBlockchainConfig) (bool, error) {
	limits := transactionGetSizeLimits(cfg)
	maxCells := limits.maxAccStateCells
	if transactionIsMasterchain(acc.addr) && cfg.globalVersion() >= 12 {
		maxCells = limits.maxMCAccStateCells
	}
	if cells > maxCells {
		return true, nil
	}

	if transactionIsMasterchain(acc.addr) && !transactionDictEqual(oldLibraries, libs) {
		publicLibraries, err := transactionPublicLibrariesCountChecked(libs)
		if err != nil {
			return false, fmt.Errorf("failed to validate account libraries: %w", err)
		}
		return publicLibraries > limits.maxAccPublicLibraries, nil
	}
	return false, nil
}

func transactionCellEqual(a, b *cell.Cell) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.HashKey() == b.HashKey()
}

func transactionDictEqual(a, b *cell.Dictionary) bool {
	if a == nil || a.IsEmpty() {
		return b == nil || b.IsEmpty()
	}
	if b == nil || b.IsEmpty() {
		return false
	}
	return a.AsCell().HashKey() == b.AsCell().HashKey()
}

func transactionCollectUniqueUsage(roots ...*cell.Cell) (transactionUsage, error) {
	stats, err := transactionCellStatsForRoots(false, roots...)
	if err != nil {
		return transactionUsage{}, err
	}
	return stats.usage, nil
}

func transactionPublicLibrariesCountChecked(libs *cell.Dictionary) (uint64, error) {
	if libs == nil || libs.IsEmpty() {
		return 0, nil
	}
	var count uint64
	err := libs.ForEachBorrowed(false, false, func(item cell.DictItemView) error {
		value := item.Value
		isPublic, err := value.LoadBoolBit()
		if err != nil || !isPublic {
			return nil
		}
		library, err := value.LoadRefCell()
		if err != nil || library == nil {
			return nil
		}
		var key cell.Hash
		keySlice := item.Key
		if err = keySlice.LoadSliceInto(key[:], 256); err == nil && library.HashKey() == key {
			count++
		}
		return nil
	})
	return count, err
}

func transactionMaxMerkleDepth(root *cell.Cell) (uint16, error) {
	return transactionMaxMerkleDepthForRoots(root)
}

func transactionMaxMerkleDepthForRoots(roots ...*cell.Cell) (uint16, error) {
	stats, err := transactionCellStatsForRoots(false, roots...)
	if err != nil {
		return 0, err
	}
	return stats.merkleDepth, nil
}

type transactionCellStatsResult struct {
	usage       transactionUsage
	merkleDepth uint16
}

func transactionCellStatsForRoots(traceLoads bool, roots ...*cell.Cell) (transactionCellStatsResult, error) {
	var stats transactionCellStatsResult
	// seen memoizes each cell's subtree max merkle depth (merkle cells on the
	// deepest path within the subtree, including the cell itself). The value
	// is path-independent, so a cell reached again via another path just
	// contributes its memoized depth without re-walking the shared subtree —
	// the same technique transactionAccountStorageStat.addCell uses. Usage is
	// counted on first visit only, exactly as before.
	var seen transactionDepthSet

	var walk func(c *cell.Cell, trace *cell.Trace) (uint16, error)
	walk = func(c *cell.Cell, trace *cell.Trace) (uint16, error) {
		if c == nil {
			return 0, nil
		}

		var sl cell.Slice
		if err := c.BeginParseIntoWithoutTrace(&sl); err != nil {
			return 0, err
		}

		loaded := sl.BaseCell()
		if loaded.IsSpecial() && transactionProofBoundary(loaded) {
			return 0, vmerr.Virtualization(1)
		}
		// State-limit checks run after the VM gas listener is detached. They
		// must not charge gas, but cells reused from the predecessor state still
		// have to reach the collator usage trace so its proof is sufficient for
		// another validator to repeat this same traversal. A newly built parent
		// may carry a detached VM trace while a raw child retains its predecessor
		// trace, hence child descent combines both explicitly.
		if traceLoads {
			if err := trace.NotifyLoadError(loaded); err != nil {
				return 0, err
			}
		}

		key := loaded.HashKey()
		if depth, ok := seen.lookup(key); ok {
			return depth, nil
		}

		stats.usage.cells++
		stats.usage.bits += uint64(loaded.BitsSize())

		var depth uint16
		for refIndex := 0; sl.RefsNum() > 0; refIndex++ {
			ref, err := sl.LoadRefCell()
			if err != nil {
				return 0, err
			}

			var childTrace *cell.Trace
			if traceLoads {
				childTrace = ref.Trace()
				if trace != nil {
					childTrace = cell.CombineTraces(childTrace, trace.Child(refIndex))
				}
			}
			refDepth, err := walk(ref, childTrace)
			if err != nil {
				return 0, err
			}
			if refDepth > depth {
				depth = refDepth
			}
		}

		switch loaded.GetType() {
		case cell.MerkleProofCellType, cell.MerkleUpdateCellType:
			depth++
		}

		seen.insert(key, depth)
		return depth, nil
	}
	for _, root := range roots {
		var trace *cell.Trace
		if traceLoads {
			trace = root.Trace()
		}
		depth, err := walk(root, trace)
		if err != nil {
			return transactionCellStatsResult{}, err
		}
		if depth > stats.merkleDepth {
			stats.merkleDepth = depth
		}
	}
	return stats, nil
}

func transactionIsMasterchain(addr *address.Address) bool {
	return addr != nil && addr.Type() == address.StdAddress && addr.Workchain() == -1
}
