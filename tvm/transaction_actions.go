package tvm

import (
	"errors"
	"fmt"
	"math/big"
	"math/bits"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/internal/bigint"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

type transactionActionApplyResult struct {
	outMsgs             []OutMessage
	phase               *tlb.ActionPhase
	nextCode            *cell.Cell
	nextLibraries       *cell.Dictionary
	extraCurrencies     *cell.Dictionary
	endLT               uint64
	balance             *big.Int
	actionFees          *big.Int
	actionFine          *big.Int
	msgBalanceRemaining *transactionCurrencyBalance
	bounce              bool
	deleteAccount       bool
}

type transactionSendActionResult struct {
	msgCell         *cell.Cell
	msg             *tlb.Message
	usage           transactionUsage
	scanned         transactionUsage
	debit           *transactionCurrencyBalance
	totalFwdFees    *big.Int
	totalActionFees *big.Int
	actionFine      *big.Int
	failActionFine  *big.Int
	resultCode      int32
	clearMsgBalance bool
	skipped         bool
	ignored         bool
	invalid         bool
	bounceOnFail    bool
	deleteAccount   bool
	packingFailed   bool
}

type transactionReserveActionResult struct {
	resultCode   int32
	bounceOnFail bool
}

type transactionChangeLibraryActionResult struct {
	nextLibraries *cell.Dictionary
	resultCode    int32
	bounceOnFail  bool
}

type transactionActionEntry struct {
	node   *cell.Cell // v18 defers typed validation to action execution
	action any
	// nonCanonical marks an action that passed scheme validation but carries a
	// non-canonical VarUInteger encoding, which the reference rejects with
	// code 34 at execution time (keeping the phase valid).
	nonCanonical bool
	skipped      bool
}

var (
	errTransactionInvalidRelaxedActionMessage = errors.New("invalid relaxed action message")
	errTransactionOutboundMessageDoesNotFit   = errors.New("outbound message does not fit into a cell")
	// errTransactionActionPhaseFatal mirrors the reference sanity failure that
	// aborts the whole transaction instead of just the action phase.
	errTransactionActionPhaseFatal = errors.New("cannot create action phase")
)

type transactionNormalizedOutboundMessage struct {
	msg    tlb.Message
	layout transactionOutboundLayout
	stats  transactionMessageStatsResult
}

type transactionRelaxedActionMessageValidation struct {
	valueCanonical      bool
	extraFlagsCanonical bool
	fwdFeeCanonical     bool
	layout              transactionOutboundLayout
	layoutKnown         bool
}

type transactionActionLoadResult struct {
	actions        []transactionActionEntry
	totalActions   uint16
	skippedActions uint16
	resultCode     int32
	resultArg      *int32
	bounce         bool
}

func transactionApplyActions(acc *transactionRuntimeAccount, res *MessageExecutionResult, startLT uint64, now uint32, cfg *PreparedBlockchainConfig, balanceAfterGas *big.Int, extraCurrencies *cell.Dictionary, msgBalance *transactionCurrencyBalance, gasFees *big.Int, preV9OriginalBalance *transactionCurrencyBalance, historicalNoActionStateLimits, historicalActionLibraryValidation bool) (*transactionActionApplyResult, error) {
	computeSuccess := transactionComputeSucceeded(res)
	endLT := startLT + 1
	// balance, actionFees, actionFine and msgBalanceRemaining are filled in by
	// whichever return builds the result — every failAction call, the state
	// limit branch and the success epilogue all assign them — so the common
	// path does not allocate placeholders it immediately replaces. The two
	// early returns below build their own.
	out := &transactionActionApplyResult{
		nextCode:        acc.code,
		nextLibraries:   acc.libraries,
		extraCurrencies: extraCurrencies,
		endLT:           endLT,
	}
	if !computeSuccess {
		out.balance = transactionBigOrZero(balanceAfterGas)
		out.actionFees = bigint.FromInt64(0)
		out.actionFine = bigint.FromInt64(0)
		out.msgBalanceRemaining = msgBalance.copy()
		return out, nil
	}

	actionsRoot := res.Actions
	if actionsRoot == nil {
		actionsRoot = cell.BeginCell().EndCell()
	}

	globalVersion := cfg.globalVersion()
	checkStateLimits := !historicalNoActionStateLimits || globalVersion > 3
	loadedActions, err := transactionLoadActions(actionsRoot, globalVersion, historicalActionLibraryValidation)
	if err != nil {
		return nil, err
	}
	// TotalMsgSize is assigned by every return that keeps this phase: the
	// invalid-list return right below, every failAction call, the state limit
	// branch and the success epilogue.
	actionPhase := &tlb.ActionPhase{
		Success:        false,
		Valid:          loadedActions.resultCode == 0,
		NoFunds:        false,
		StatusChange:   tlb.AccStatusChange{Type: tlb.AccStatusChangeUnchanged},
		ResultCode:     -1,
		ActionListHash: actionsRoot.Hash(),
		TotalActions:   loadedActions.totalActions,
		SkippedActions: loadedActions.skippedActions,
	}
	out.phase = actionPhase
	if loadedActions.resultCode != 0 {
		actionPhase.ResultCode = loadedActions.resultCode
		actionPhase.ResultArg = loadedActions.resultArg
		actionPhase.TotalMsgSize = tlb.StorageUsedShort{
			Cells: bigint.FromInt64(0),
			Bits:  bigint.FromInt64(0),
		}
		out.balance = transactionBigOrZero(balanceAfterGas)
		out.actionFees = bigint.FromInt64(0)
		out.actionFine = bigint.FromInt64(0)
		out.msgBalanceRemaining = msgBalance.copy()
		out.bounce = loadedActions.bounce
		return out, nil
	}

	actions := loadedActions.actions
	outMsgs := make([]OutMessage, 0, len(actions))
	var totalUsage, allSendUsage transactionUsage
	totalFwdFees := bigint.FromInt64(0)
	totalActionFees := bigint.FromInt64(0)
	actionFine := bigint.FromInt64(0)
	failActionFine := bigint.FromInt64(0)
	specActions := uint16(0)
	nextCode := acc.code
	nextLibraries := acc.libraries
	deleteAccount := false
	remainingBalance, err := transactionCurrencyFromParts(balanceAfterGas, extraCurrencies)
	if err != nil {
		return nil, err
	}
	msgBalanceRemaining := msgBalance.copy()
	reservedBalance := transactionZeroCurrencyBalance()
	// Since global version 9 the RAWRESERVE mode&4 base is the balance at
	// compute-phase start minus the remaining message value; below it, the
	// pre-transaction balance minus the fees collected so far (nil when that
	// went negative, which fails the reserve).
	var originalBalance *transactionCurrencyBalance
	if globalVersion < 9 {
		originalBalance = preV9OriginalBalance
	} else {
		originalBalance = remainingBalance.copy()
		if gasFees != nil {
			originalBalance.grams.Add(originalBalance.grams, gasFees)
		}
		if !originalBalance.sub(msgBalance) {
			originalBalance = remainingBalance.copy()
		}
	}
	lastProcessedActionIdx := -1
	msgBalanceBeforeActions := msgBalanceRemaining.copy()
	failedActionMsgBalance := func() *transactionCurrencyBalance {
		if globalVersion >= 14 {
			return msgBalanceBeforeActions.copy()
		}
		return msgBalanceRemaining.copy()
	}
	finalActionFine := func() *big.Int {
		fine := bigint.Set(actionFine)
		if globalVersion < 15 {
			return fine
		}

		fine.Add(fine, failActionFine)
		if fine.Cmp(balanceAfterGas) > 0 {
			fine.Set(balanceAfterGas)
		}
		return fine
	}

	failAction := func(resultCode int32, idx int, bounceOnFail bool, noFunds bool, valid bool) error {
		if checkStateLimits {
			stateLimitExceeded, stateLimitErr := transactionAccountStateExceedsLimitsWithHint(acc, acc.code, acc.data, nextLibraries, cfg, true, &res.loadedCells)
			if stateLimitErr != nil {
				return stateLimitErr
			}
			if stateLimitExceeded {
				resultCode = 50
				bounceOnFail = true
				nextLibraries = acc.libraries
			}
		}

		actionPhase.ResultCode = resultCode
		actionPhase.Valid = valid
		actionPhase.NoFunds = noFunds
		actionPhase.ResultArg = transactionActionResultArg(idx)
		actionPhase.SpecActions = specActions
		actionPhase.MessagesCreated = uint16(len(outMsgs))
		actionPhase.TotalFwdFees = transactionCoinsPtr(totalFwdFees)
		fine := finalActionFine()
		failureActionFees := bigint.Set(totalActionFees)
		if globalVersion >= 4 {
			actionPhase.TotalActionFees = transactionCoinsPtr(fine)
		} else {
			actionPhase.TotalActionFees = transactionCoinsPtr(failureActionFees)
		}
		actionPhase.TotalMsgSize = tlb.StorageUsedShort{
			Cells: bigint.FromUint64(totalUsage.cells),
			Bits:  bigint.FromUint64(totalUsage.bits),
		}
		if bounceOnFail {
			out.bounce = true
		}
		out.nextLibraries = nextLibraries
		out.msgBalanceRemaining = failedActionMsgBalance()
		out.actionFine = bigint.Set(fine)
		out.actionFees = bigint.Set(fine)
		out.balance = new(big.Int).Sub(transactionBigOrZero(balanceAfterGas), fine)
		if out.balance.Sign() < 0 {
			out.balance.SetInt64(0)
		}

		return nil
	}

	for i, action := range actions {
		if action.skipped {
			continue
		}
		lastProcessedActionIdx = i
		if action.node != nil {
			var list tlb.OutList
			if err := transactionParseAction(&list, action.node); err == nil {
				action.action = list.Out
				if reserve, ok := list.Out.(tlb.ActionReserveCurrency); ok && transactionExtraDictAbsent(reserve.Currency.ExtraCurrencies) {
					action.nonCanonical = !transactionReserveCurrencyCanonical(action.node)
				}
			} else if mode, send := transactionMalformedSendMode(action.node); send {
				// SENDMSG exposes its skip/bounce mode even if its reference is missing.
				action.action = tlb.ActionSendMsg{Mode: mode}
			}
		}
		switch act := action.action.(type) {
		case tlb.ActionSendMsg:
			sendRes, err := transactionProcessSendAction(allSendUsage, acc, act, startLT+1+uint64(len(outMsgs)), now, cfg, globalVersion, remainingBalance, msgBalanceRemaining, gasFees, actionFine)
			if err != nil {
				return nil, err
			}
			allSendUsage = transactionAddUsage(allSendUsage, sendRes.scanned)
			if globalVersion >= 15 && globalVersion < 18 && !sendRes.skipped && !sendRes.ignored && sendRes.resultCode == 0 {
				limits := transactionGetSizeLimits(cfg)
				projectedUsage := transactionAddUsage(totalUsage, sendRes.usage)
				if projectedUsage.bits > limits.maxTotalMsgBits || projectedUsage.cells > limits.maxTotalMsgCells {
					sendRes.actionFine, sendRes.failActionFine = sendRes.failActionFine, new(big.Int)
					sendRes = transactionSendResultCode(sendRes, act.Mode, 47, globalVersion)
				}
			}
			if sendRes.actionFine.Sign() > 0 {
				fine := transactionMinBig(sendRes.actionFine, remainingBalance.grams)
				remainingBalance.grams.Sub(remainingBalance.grams, fine)
				actionFine.Add(actionFine, fine)
				totalActionFees.Add(totalActionFees, fine)
			}
			if globalVersion >= 15 && sendRes.failActionFine.Sign() > 0 {
				failActionFine.Add(failActionFine, sendRes.failActionFine)
			}
			if sendRes.skipped {
				actionPhase.SkippedActions++
				continue
			}
			if sendRes.ignored {
				continue
			}
			if sendRes.resultCode != 0 {
				if err := failAction(sendRes.resultCode, i, sendRes.bounceOnFail, sendRes.resultCode == 37 || sendRes.resultCode == 38, !sendRes.invalid); err != nil {
					return nil, err
				}
				return out, nil
			}
			if !remainingBalance.sub(sendRes.debit) {
				if err := failAction(37, i, sendRes.bounceOnFail, true, true); err != nil {
					return nil, err
				}
				return out, nil
			}
			if sendRes.clearMsgBalance {
				msgBalanceRemaining.grams.SetInt64(0)
				if globalVersion < 10 {
					msgBalanceRemaining.extra = map[uint32]*big.Int{}
				}
			}
			outMsgs = append(outMsgs, OutMessage{Cell: sendRes.msgCell, Msg: sendRes.msg})
			totalUsage = transactionAddUsage(totalUsage, sendRes.usage)
			totalFwdFees.Add(totalFwdFees, sendRes.totalFwdFees)
			totalActionFees.Add(totalActionFees, sendRes.totalActionFees)
			if sendRes.deleteAccount {
				// Below version 10 extra currencies live in the same
				// collection as the grams, so both the leftover and the
				// reserved balance must be empty as a whole; since then only
				// the grams decide, and leftover extras stay on the account.
				remainingEmpty := remainingBalance.grams.Sign() == 0
				reservedEmpty := reservedBalance.grams.Sign() == 0
				if globalVersion < 10 {
					remainingEmpty = remainingEmpty && remainingBalance.extraEmpty()
					reservedEmpty = reservedEmpty && reservedBalance.extraEmpty()
				}
				if !remainingEmpty {
					return nil, errTransactionActionPhaseFatal
				}
				deleteAccount = reservedEmpty
			}
		case tlb.ActionSetCode:
			specActions++
			nextCode = act.NewCode
		case tlb.ActionReserveCurrency:
			reserveRes, err := transactionProcessReserveAction(act, action.nonCanonical, originalBalance, remainingBalance, reservedBalance, globalVersion)
			if err != nil {
				return nil, err
			}
			if reserveRes.resultCode != 0 {
				if err := failAction(reserveRes.resultCode, i, reserveRes.bounceOnFail, reserveRes.resultCode == 37 || reserveRes.resultCode == 38, true); err != nil {
					return nil, err
				}
				return out, nil
			}
			specActions++
		case tlb.ActionChangeLibrary:
			libRes, err := transactionProcessChangeLibraryAction(act, nextLibraries, cfg, globalVersion, acc.isSpecial)
			if err != nil {
				return nil, err
			}
			if libRes.nextLibraries != nil {
				nextLibraries = libRes.nextLibraries
			}
			if libRes.resultCode != 0 {
				if err := failAction(libRes.resultCode, i, libRes.bounceOnFail, false, true); err != nil {
					return nil, err
				}
				out.nextLibraries = nextLibraries
				return out, nil
			}
			specActions++
		default:
			if err := failAction(34, i, false, false, globalVersion >= 18); err != nil {
				return nil, err
			}
			return out, nil
		}
	}

	remainingBalance.add(reservedBalance)

	var stateLimitExceeded bool
	if checkStateLimits {
		stateLimitExceeded, err = transactionAccountStateExceedsLimitsWithHint(acc, nextCode, res.Data, nextLibraries, cfg, true, &res.loadedCells)
		if err != nil {
			return nil, err
		}
	}
	if stateLimitExceeded {
		actionPhase.Valid = true
		actionPhase.ResultCode = 50
		resultArgIdx := lastProcessedActionIdx
		if resultArgIdx < 0 && len(actions) > 0 {
			resultArgIdx = len(actions) - 1
		}
		if resultArgIdx >= 0 {
			actionPhase.ResultArg = transactionActionResultArg(resultArgIdx)
		}
		actionPhase.SpecActions = specActions
		actionPhase.MessagesCreated = uint16(len(outMsgs))
		actionPhase.TotalFwdFees = transactionCoinsPtr(totalFwdFees)
		actionPhase.TotalMsgSize = tlb.StorageUsedShort{
			Cells: bigint.FromUint64(totalUsage.cells),
			Bits:  bigint.FromUint64(totalUsage.bits),
		}
		out.bounce = true
		out.msgBalanceRemaining = failedActionMsgBalance()
		if globalVersion >= 10 {
			fine := finalActionFine()
			actionPhase.TotalActionFees = transactionCoinsPtr(fine)
			out.actionFine = fine
			out.actionFees = fine
			out.balance = new(big.Int).Sub(transactionBigOrZero(balanceAfterGas), fine)
			if out.balance.Sign() < 0 {
				out.balance.SetInt64(0)
			}
		} else {
			// Before extra_currency_v2 the reference keeps the accumulated fees in
			// the phase record but does not actually withhold them, and end_lt
			// stays past the (discarded) outbound messages.
			actionPhase.TotalActionFees = transactionCoinsPtr(totalActionFees)
			out.actionFine = bigint.Set(actionFine)
			out.actionFees = bigint.FromInt64(0)
			out.balance = transactionBigOrZero(balanceAfterGas)
			out.endLT = startLT + 1 + uint64(len(outMsgs))
		}
		return out, nil
	}

	endLT = startLT + 1 + uint64(len(outMsgs))
	actionPhase.Success = true
	actionPhase.Valid = true
	actionPhase.NoFunds = false
	actionPhase.ResultCode = 0
	actionPhase.ResultArg = nil
	actionPhase.TotalActions = uint16(len(actions))
	actionPhase.SpecActions = specActions
	actionPhase.MessagesCreated = uint16(len(outMsgs))
	if deleteAccount {
		actionPhase.StatusChange = tlb.AccStatusChange{Type: tlb.AccStatusChangeDeleted}
	}
	actionPhase.TotalFwdFees = transactionCoinsPtr(totalFwdFees)
	actionPhase.TotalActionFees = transactionCoinsPtr(totalActionFees)
	actionPhase.TotalMsgSize = tlb.StorageUsedShort{
		Cells: bigint.FromUint64(totalUsage.cells),
		Bits:  bigint.FromUint64(totalUsage.bits),
	}
	extraDict, err := remainingBalance.extraDict()
	if err != nil {
		return nil, err
	}
	out.outMsgs = outMsgs
	out.deleteAccount = deleteAccount
	out.nextCode = nextCode
	out.nextLibraries = nextLibraries
	out.extraCurrencies = extraDict
	out.endLT = endLT
	out.balance = remainingBalance.grams
	out.actionFees = totalActionFees
	out.actionFine = actionFine
	out.msgBalanceRemaining = msgBalanceRemaining.copy()
	return out, nil
}

func transactionLoadActions(root *cell.Cell, globalVersion uint32, historicalActionLibraryValidation bool) (*transactionActionLoadResult, error) {
	out := &transactionActionLoadResult{}
	if root == nil {
		return out, nil
	}

	var nodes [256]*cell.Cell
	nodesNum := 0
	for cur := root; cur != nil; {
		// The reference checks special on the materialized cell returned by
		// Cell::load_cell(), not on a lazy pruned boundary wrapper.
		var parsed cell.Slice
		if err := cur.BeginParseInto(&parsed); err != nil {
			out.resultCode = 32
			out.resultArg = transactionActionResultArg(nodesNum)
			return out, nil
		}
		sl := &parsed
		if sl.RawCell().IsSpecial() {
			// A special node makes the list invalid, but a proof boundary is
			// not a node of the list at all: the reference loads every node
			// this loop visits (load_cell_slice_special) and raises
			// VmVirtError there, abandoning the emulation.
			if transactionProofBoundary(sl.RawCell()) {
				return nil, vmerr.Virtualization(1)
			}
			out.resultCode = 32
			out.resultArg = transactionActionResultArg(nodesNum)
			return out, nil
		}
		// Parse the empty terminator before stopping: when the whole list is
		// reused, leaving this child unvisited turns it into a pruned branch.
		if sl.BitsLeft() == 0 && sl.RefsNum() == 0 {
			break
		}
		if sl.RefsNum() == 0 {
			out.resultCode = 32
			out.resultArg = transactionActionResultArg(nodesNum)
			return out, nil
		}
		prev, err := sl.LoadRefCell()
		if err != nil {
			out.resultCode = 32
			out.resultArg = transactionActionResultArg(nodesNum)
			return out, nil
		}
		nodes[nodesNum] = sl.BaseCell()
		nodesNum++
		if nodesNum > 255 {
			out.resultCode = 33
			out.resultArg = transactionActionResultArg(nodesNum)
			return out, nil
		}
		cur = prev
	}

	out.totalActions = uint16(nodesNum)
	actions := make([]transactionActionEntry, nodesNum)
	actionIdx := 0
	for i := nodesNum - 1; i >= 0; i-- {
		node := nodes[i]
		if globalVersion >= 18 {
			if node.BitsSize() < 32 {
				out.resultCode = 34
				out.resultArg = transactionActionResultArg(actionIdx)
				return out, nil
			}
			actions[actionIdx].node = node
			actionIdx++
			continue
		}
		var list tlb.OutList
		if err := transactionParseAction(&list, node); err != nil {
			mode, isSend := transactionMalformedSendMode(node)
			if handled, res := transactionLoadMalformedAction(out, actions, &actionIdx, mode, isSend, globalVersion); handled {
				continue
			} else if res != nil {
				return res, nil
			}
		}
		entry := transactionActionEntry{action: list.Out}
		switch act := list.Out.(type) {
		case tlb.ActionSendMsg:
			if !transactionOutboundActionMessageStructureValid(act.Msg, historicalActionLibraryValidation && globalVersion <= 3) {
				// Every cell the boundary walk loads must be ordinary for the
				// structure to be valid, so only a rejected message needs it.
				if err := transactionOutListMessageBoundary(act.Msg); err != nil {
					return nil, err
				}
				if handled, res := transactionLoadMalformedAction(out, actions, &actionIdx, act.Mode, true, globalVersion); handled {
					continue
				} else if res != nil {
					return res, nil
				}
			}
		case tlb.ActionReserveCurrency:
			// OutListNode validation walks the reserved extra currencies as a
			// typed dictionary: every node is loaded under what the node root
			// left of the action's 1024 cells. A proof boundary among the
			// loaded nodes ends the emulation. A dictionary that outgrows the
			// budget or holds a malformed node makes the action invalid, and
			// the nodes behind that point are never loaded.
			budget := 1024 - 1 // OutListNode root.
			var err error
			if extra := act.Currency.ExtraCurrencies; extra != nil {
				err = transactionValidateTypedDictionary(extra.AsCell(), 32, &budget, transactionValidateExtraCurrencyValueShape)
			}
			if _, ok := vmerr.AsVirtualization(err); ok {
				return nil, err
			}
			if err == nil {
				_, err = transactionLoadExtraCurrencies(act.Currency.ExtraCurrencies)
			}
			if err != nil {
				if handled, res := transactionLoadMalformedAction(out, actions, &actionIdx, 0, false, globalVersion); handled {
					continue
				} else if res != nil {
					return res, nil
				}
			}
			entry.nonCanonical = !transactionReserveCurrencyCanonical(node)
		}
		actions[actionIdx] = entry
		actionIdx++
	}
	out.actions = actions
	return out, nil
}

func transactionParseAction(v *tlb.OutList, root *cell.Cell) error {
	var parsed cell.Slice
	if err := root.BeginParseInto(&parsed); err != nil {
		return err
	}
	sl := &parsed
	// action_send_msg has exactly two refs (prev, msg) and 40 bits.
	// Keep the generic decoder for every other layout, including malformed
	// sends whose mode determines whether the action must be skipped.
	if sl.BitsLeft() == 40 && sl.RefsNum() == 2 && sl.MustPreloadUInt(32) == 0x0ec3c86d {
		prev, err := sl.LoadRefCell()
		if err != nil {
			return err
		}
		tagAndMode := sl.MustLoadUInt(40)
		msg, err := sl.LoadRefCell()
		if err != nil {
			return err
		}
		v.Prev = prev
		v.Out = tlb.ActionSendMsg{Mode: uint8(tagAndMode), Msg: msg}
		return nil
	}
	if err := tlb.LoadFromCell(v, sl); err != nil {
		return err
	}
	if sl.BitsLeft() != 0 || sl.RefsNum() != 0 {
		return errors.New("trailing data after action")
	}
	return nil
}

// transactionReserveCurrencyCanonical replays the reference validate_unpack of
// the reserve currency: canonical Grams plus positive canonical VarUInteger 32
// extra currency values.
func transactionReserveCurrencyCanonical(node *cell.Cell) bool {
	var parsed cell.Slice
	if err := node.BeginParseInto(&parsed); err != nil {
		return false
	}
	sl := &parsed
	if _, err := sl.LoadRefCell(); err != nil {
		return false
	}
	if _, err := sl.LoadUInt(40); err != nil {
		return false
	}
	gramsCanonical, err := transactionLoadRelaxedVarUIntCanonical(sl, 16, false)
	if err != nil || !gramsCanonical {
		return false
	}
	extraCanonical, err := transactionValidateCanonicalExtraCurrencyCollection(sl)
	return err == nil && extraCanonical
}

// transactionLoadMalformedAction applies the reference preprocessing rules for
// an action that fails structural validation: with message skipping enabled a
// send action with mode&2 is dropped, otherwise the whole phase fails with
// code 34 before any action is executed.
func transactionLoadMalformedAction(out *transactionActionLoadResult, actions []transactionActionEntry, actionIdx *int, mode uint8, isSend bool, globalVersion uint32) (bool, *transactionActionLoadResult) {
	if isSend && globalVersion >= 8 {
		if mode&2 != 0 {
			out.skippedActions++
			actions[*actionIdx] = transactionActionEntry{skipped: true}
			*actionIdx++
			return true, nil
		}
		if mode&16 != 0 {
			out.bounce = true
		}
	}
	out.resultCode = 34
	out.resultArg = transactionActionResultArg(*actionIdx)
	return false, out
}

// transactionOutListMessageBoundary fails with the virtualization error when
// the scheme validation the reference runs on every out_msg while it
// preprocesses the action list (gen::t_OutListNode.validate_ref, below global
// version 18) loads a proof boundary.
//
// That validation loads, in this order and each only once everything before it
// validated: the message root, the nodes of the extra-currency dictionary, a
// referenced StateInit root and a referenced body root, all within one budget
// of 1024 cells. Each is loaded through load_cell_slice_special, which raises
// VmVirtError on a boundary; a cell the validation stopped short of is never
// loaded, and an honest proof may leave it out.
//
// The structure checks that follow parse the same cells in another order, so
// they cannot tell the two apart. This walk runs when they reject a message and
// stands where the reference stands; whatever else it finds wrong with the
// message is already theirs to report.
//
// The library dictionary the historical (pre version 4) StateInit schema
// walked between the StateInit and the body is not replayed here.
func transactionOutListMessageBoundary(msgCell *cell.Cell) error {
	budget := 1024 - 2 // OutListNode and MessageRelaxed roots.
	_, err := transactionValidateRelaxedActionMessageCurrencies(msgCell, false, &budget)
	if _, ok := vmerr.AsVirtualization(err); ok {
		return err
	}
	return nil
}

// transactionOutboundActionMessageStructureValid mirrors the scheme-level
// validation the reference performs on every out_msg during action list
// preprocessing (t_OutListNode.validate_ref). The historical v0–3 schema also
// validates typed StateInit libraries within that preprocessing budget.
// Canonicality of Grams fields stays in the per-action processing.
func transactionOutboundActionMessageStructureValid(msgCell *cell.Cell, historicalActionLibraryValidation bool) bool {
	var msg tlb.Message
	if err := transactionParseCell(&msg, msgCell); err != nil {
		return false
	}
	// Bound typed dictionaries before canonicality checks can expand shared
	// branches. The historical schema also includes StateInit libraries.
	if err := transactionValidateActionMessageBudget(msgCell, &msg, historicalActionLibraryValidation); err != nil {
		return false
	}
	if _, err := transactionValidateRelaxedActionMessageCurrencies(msgCell, true, nil); err != nil {
		return false
	}
	switch msg.MsgType {
	case tlb.MsgTypeInternal:
		return transactionOutboundInternalDestTypeValid(msg.AsInternal().DstAddr)
	case tlb.MsgTypeExternalOut:
		dst := msg.AsExternalOut().DstAddr
		return dst == nil || dst.Type() == address.NoneAddress || dst.Type() == address.ExtAddress
	default:
		return false
	}
}

func transactionParseCell(v any, root *cell.Cell) error {
	sl, err := root.BeginParse()
	if err != nil {
		return err
	}
	return tlb.LoadFromCell(v, sl)
}

func transactionMalformedSendMode(node *cell.Cell) (uint8, bool) {
	if node == nil || node.IsSpecial() {
		return 0, false
	}
	var parsed cell.Slice
	if err := node.BeginParseInto(&parsed); err != nil {
		return 0, false
	}
	sl := &parsed
	if sl.RefsNum() == 0 {
		return 0, false
	}
	if _, err := sl.LoadRefCell(); err != nil {
		return 0, false
	}
	if sl.BitsLeft() < 40 {
		return 0, false
	}
	tag, err := sl.LoadUInt(32)
	if err != nil || tag != 0x0ec3c86d {
		return 0, false
	}
	mode, err := sl.LoadUInt(8)
	if err != nil {
		return 0, false
	}
	return uint8(mode), true
}

// Zero fees on the preflight and failure paths are read-only. Assign
// calculated fees to the fields individually as they become available.
func newSendActionResult() *transactionSendActionResult {
	zero := new(big.Int)
	return &transactionSendActionResult{
		debit:           &transactionCurrencyBalance{grams: zero},
		totalFwdFees:    zero,
		totalActionFees: zero,
		actionFine:      zero,
		failActionFine:  zero,
	}
}

func transactionProcessSendAction(allUsage transactionUsage, acc *transactionRuntimeAccount, act tlb.ActionSendMsg, createdLT uint64, now uint32, cfg *PreparedBlockchainConfig, globalVersion uint32, remainingBalance, msgBalanceRemaining *transactionCurrencyBalance, gasFees, currentActionFine *big.Int) (*transactionSendActionResult, error) {
	out := newSendActionResult()

	mode := act.Mode
	if globalVersion >= 4 && mode&16 != 0 {
		mode &^= 16
		out.bounceOnFail = true
	}

	if transactionSendModeInvalid(mode) {
		if globalVersion >= 13 {
			return transactionSendResultCode(out, mode, 34, globalVersion), nil
		}
		out.resultCode = 34
		return out, nil
	}

	msgValidation, err := transactionValidateRelaxedActionMessageCurrencies(act.Msg, globalVersion < 18, nil)
	if err != nil {
		if _, ok := vmerr.AsVirtualization(err); ok {
			return nil, err
		}
		if errors.Is(err, errTransactionInvalidRelaxedActionMessage) {
			return transactionSendPrepassInvalid(out, mode, globalVersion), nil
		}
		out.resultCode = 34
		return out, nil
	}

	var suggestedMsg tlb.Message
	var suggestedSlice cell.Slice
	if act.Msg.BeginParseInto(&suggestedSlice) != nil || suggestedMsg.LoadFromCell(&suggestedSlice) != nil {
		return transactionSendPrepassInvalid(out, mode, globalVersion), nil
	}
	if globalVersion >= 18 {
		if init := transactionMessageStateInit(&suggestedMsg); init != nil && init.Lib != nil && init.Lib.AsCell() != nil {
			return transactionSendResultCode(out, mode, 34, globalVersion), nil
		}
	} else if err = transactionValidateMessageStateInitLibs(&suggestedMsg, msgValidation.layout.stateInitInRef); err != nil {
		// The library dictionary is loaded node by node, so a proof boundary
		// among its nodes ends the emulation: it is content the proof left
		// out, not a verdict on the libraries.
		if _, ok := vmerr.AsVirtualization(err); ok {
			return nil, err
		}
		return transactionSendPrepassInvalidV13(out, mode, globalVersion), nil
	}
	// The value and the fees are judged after the libraries, as the reference
	// does: only the verdict on the libraries can be skipped with mode 2, and
	// the library dictionary is loaded even when the value is not canonical.
	if (!msgValidation.valueCanonical && globalVersion < 18) || (globalVersion < 8 && (!msgValidation.extraFlagsCanonical || !msgValidation.fwdFeeCanonical)) {
		out.resultCode = 34
		return out, nil
	}
	var normalizedInternalDst *address.Address
	var suggestedExtraFlags *big.Int
	sourceAddr := acc.vmAddress(globalVersion)
	switch suggestedMsg.MsgType {
	case tlb.MsgTypeInternal:
		intMsg := suggestedMsg.AsInternal()
		suggestedExtraFlags = intMsg.IHRFee.NanoRef()
		if globalVersion >= 12 && (!msgValidation.extraFlagsCanonical || !suggestedExtraFlags.IsUint64() || suggestedExtraFlags.Uint64()&^uint64(3) != 0) {
			return transactionSendResultCode(out, mode, 45, globalVersion), nil
		}
		if !transactionOutboundSourceValid(intMsg.SrcAddr, sourceAddr, acc.exactAddress()) {
			return transactionSendInvalidSource(out, mode, globalVersion), nil
		}
		if intMsg.SrcAddr != nil && intMsg.SrcAddr.Type() != address.NoneAddress {
			sourceAddr = intMsg.SrcAddr
		}
		if !transactionOutboundInternalDestTypeValid(intMsg.DstAddr) {
			return transactionSendPrepassInvalid(out, mode, globalVersion), nil
		}
		var ok bool
		normalizedInternalDst, ok = transactionValidateAndNormalizeInternalDestAddr(intMsg.DstAddr, cfg, acc.addr)
		if !ok {
			return transactionSendInvalidDestination(out, mode, globalVersion), nil
		}
	case tlb.MsgTypeExternalOut:
		extMsg := suggestedMsg.AsExternalOut()
		// an outbound external message accepts only the two low mode bits,
		// and that is rejected before the source address is looked at
		if mode&^uint8(3) != 0 {
			out.resultCode = 34
			return out, nil
		}
		if !transactionOutboundSourceValid(extMsg.SrcAddr, sourceAddr, acc.exactAddress()) {
			return transactionSendInvalidSource(out, mode, globalVersion), nil
		}
		if extMsg.SrcAddr != nil && extMsg.SrcAddr.Type() != address.NoneAddress {
			sourceAddr = extMsg.SrcAddr
		}
	default:
		return transactionSendPrepassInvalid(out, mode, globalVersion), nil
	}

	layout := msgValidation.layout
	if !msgValidation.layoutKnown {
		layout, err = transactionOutboundMessageLayout(act.Msg)
		if err != nil {
			return transactionSendPrepassInvalid(out, mode, globalVersion), nil
		}
	}

	var normalized transactionNormalizedOutboundMessage
	var scan *transactionMessageScan
	if globalVersion >= 18 {
		normalized.msg, err = transactionNormalizeParsedOutboundMessageFields(&suggestedMsg, normalizedInternalDst, sourceAddr, createdLT, now, cfg)
		normalized.layout = layout
		scan = new(transactionMessageScan)
	} else {
		normalized, err = transactionPrepareNormalizedOutboundMessage(act.Msg, &suggestedMsg, layout, normalizedInternalDst, sourceAddr, createdLT, now, cfg)
	}
	if err != nil {
		if errors.Is(err, errTransactionInvalidDestination) {
			return transactionSendInvalidDestination(out, mode, globalVersion), nil
		}
		out.resultCode = 34
		return out, nil
	}

	msg := normalized.msg

	switch msg.MsgType {
	case tlb.MsgTypeExternalOut:
		extMsg := msg.AsExternalOut()
		if extMsg.DstAddr != nil && extMsg.DstAddr.Type() != address.NoneAddress && extMsg.DstAddr.Type() != address.ExtAddress {
			return transactionSendPrepassInvalid(out, mode, globalVersion), nil
		}
		actionFineEnabled := globalVersion >= 4
		currentLayout := layout
		for {
			stats := normalized.stats
			var fine *big.Int
			var sizeCode int32
			if scan != nil {
				stats, fine, sizeCode, err = scan.check(allUsage, cfg, acc, extMsg.DstAddr, remainingBalance.grams, extMsg.StateInit, extMsg.Body, currentLayout)
				out.scanned = scan.usage
			} else {
				stats.usage, err = transactionOutboundExternalMessageFeeUsage(extMsg, currentLayout)
				if err == nil && stats.boundary {
					// This is where the reference computes the message size,
					// under the same cell limit the size check below applies.
					maxCells := transactionGetSizeLimits(cfg).maxMsgCells
					if actionFineEnabled && !acc.isSpecial {
						maxCells, _ = transactionActionFineCellLimitWithPrices(transactionGetMsgForwardPrices(cfg, acc.addr, extMsg.DstAddr), maxCells, remainingBalance.grams)
					}
					err = transactionSendBoundaryCheck(maxCells, extMsg.StateInit, extMsg.Body, nil, currentLayout)
				}
				sizeCode, fine = transactionCheckOutboundMessageStatsSize(cfg, acc.addr, extMsg.DstAddr, stats, remainingBalance.grams, acc.isSpecial, actionFineEnabled)
			}
			if err != nil {
				return nil, err
			}
			if sizeCode != 0 {
				if actionFineEnabled {
					out.actionFine = fine
				}
				return transactionSendResultCode(out, mode, sizeCode, globalVersion), nil
			}
			fwdFee := transactionSelectComputedMessageFee(transactionComputeForwardFeeForUsage(cfg, acc.addr, extMsg.DstAddr, stats.usage), nil)
			if acc.isSpecial {
				fwdFee.SetInt64(0)
			}
			if remainingBalance.grams.Cmp(fwdFee) < 0 {
				if actionFineEnabled && !acc.isSpecial {
					out.actionFine = transactionComputeActionFineForUsage(cfg, acc.addr, extMsg.DstAddr, stats.usage, remainingBalance.grams)
				}
				return transactionSendResultCode(out, mode, 37, globalVersion), nil
			}
			packed, packingErr := transactionBuildExternalMessage(extMsg, currentLayout)
			if packingErr != nil {
				if !transactionOutboundMessagePackingError(packingErr) {
					return nil, packingErr
				}
				// Every reference retry rechecks size, fees and funds before packing.
				next := currentLayout
				if !next.stateInitInRef {
					move, err := transactionStateInitRefRetryNeeded(extMsg.StateInit)
					if err != nil {
						return nil, err
					}
					next.stateInitInRef = move
				}
				if next == currentLayout && !next.bodyInRef && transactionMessageBodyRefRetryNeeded(extMsg.Body) {
					next.bodyInRef = true
				}
				if next != currentLayout {
					currentLayout = next
					continue
				}
				if actionFineEnabled && !acc.isSpecial {
					out.actionFine = transactionComputeActionFineForUsage(cfg, acc.addr, extMsg.DstAddr, stats.usage, remainingBalance.grams)
				}
				return transactionSendResultCode(out, mode, 39, globalVersion), nil
			}
			if globalVersion >= 15 && !acc.isSpecial {
				out.failActionFine = transactionComputeActionFineForUsage(cfg, acc.addr, extMsg.DstAddr, stats.usage, remainingBalance.grams)
			}
			out.msgCell = packed
			out.msg = &msg
			out.usage = transactionAddUsage(stats.usage, transactionUsage{cells: 1, bits: uint64(packed.BitsSize())})
			out.debit.grams = fwdFee
			out.totalFwdFees = fwdFee
			out.totalActionFees = fwdFee
			return out, nil
		}
	case tlb.MsgTypeInternal:
		intMsg := *msg.AsInternal()
		if globalVersion >= 11 {
			intMsg.IHRDisabled = true
		}
		extraFlags := suggestedExtraFlags

		var req *transactionCurrencyBalance
		if globalVersion >= 18 {
			if !msgValidation.valueCanonical {
				return transactionSendResultCode(out, mode, 34, globalVersion), nil
			}
			extra, err := transactionNormalizeSendCurrencies(&intMsg, transactionGetSizeLimits(cfg).maxMsgExtraCurrencies)
			if err != nil {
				// The filter loads every node it visits, up to the first
				// entry it fails on. A proof boundary among them ends the
				// emulation; any other failure is an invalid dictionary.
				if transactionDictProofBoundary(err) {
					return nil, vmerr.Virtualization(1)
				}
				return transactionSendResultCode(out, mode, 44, globalVersion), nil
			}
			req = &transactionCurrencyBalance{grams: bigint.Set(intMsg.Amount.NanoRef()), extra: extra}
			// CurrencyCollection.validate_csr spends one operation per typed
			// dictionary node. A binary trie of n entries has 2*n-1 nodes.
			if !acc.isSpecial && mode&0x81 == 0 && len(extra) > 512 {
				return transactionSendResultCode(out, mode, 37, globalVersion), nil
			}
		} else {
			req, err = transactionCurrencyFromOwnedParts(bigint.Set(intMsg.Amount.NanoRef()), intMsg.ExtraCurrencies)
			if err != nil {
				return transactionSendResultCode(out, mode, 37, globalVersion), nil
			}
		}
		if globalVersion >= 10 && globalVersion < 18 {
			req.removeZeroExtra()
			if transactionExtraCount(req.extra) > transactionGetSizeLimits(cfg).maxMsgExtraCurrencies {
				return transactionSendResultCode(out, mode, 44, globalVersion), nil
			}
		}
		if globalVersion >= 4 && !acc.isSpecial {
			if _, ok := transactionSendActionFineFunds(remainingBalance.grams, msgBalanceRemaining.grams, req.grams, gasFees, currentActionFine, mode); !ok {
				return transactionSendResultCode(out, mode, 37, globalVersion), nil
			}
		}

		sendMode := mode
		layoutForFees := normalized.layout
		for attempt := 0; attempt < 3; attempt++ {
			prepared, usedLayout, err := transactionPrepareInternalSendAction(
				scan, allUsage, out, acc, &intMsg, layoutForFees, normalized.stats.merkleDepth, normalized.stats.boundary, sendMode, extraFlags, cfg,
				globalVersion, remainingBalance, msgBalanceRemaining, req, gasFees, currentActionFine,
			)
			if err != nil {
				return nil, err
			}
			if prepared.packingFailed {
				if usedLayout != layoutForFees {
					layoutForFees = usedLayout
					retry := newSendActionResult()
					retry.bounceOnFail = out.bounceOnFail
					out = retry
					continue
				}
				return transactionSendResultCode(prepared, sendMode, 39, globalVersion), nil
			}
			return prepared, nil
		}
		return nil, errors.New("failed to stabilize outbound internal message layout")
	default:
		out.resultCode = 34
		return out, nil
	}
}

// transactionValidateRelaxedActionMessageCurrencies walks an out_msg in the
// order of its scheme: the root, the message info, a referenced StateInit, a
// referenced body. With validateExtra the extra currencies are a typed
// dictionary whose values must be canonical (MessageRelaxed, below global
// version 18); without it they are an opaque reference and a referenced body
// must be an ordinary cell (MessageRelaxedLite).
//
// The reference loads the cells this walk parses at the same points of the
// same order, through loaders that raise VmVirtError on a proof boundary, so a
// boundary met here is returned as the virtualization error, unwrapped, and is
// never a verdict on the message.
//
// budget, when not nil, makes it the walk of OutListNode validation: the
// extra-currency dictionary is traversed under it as a typed dictionary, and a
// referenced StateInit and a referenced body cost one cell each and are not
// loaded once it is spent. See transactionOutListMessageBoundary.
func transactionValidateRelaxedActionMessageCurrencies(root *cell.Cell, validateExtra bool, budget *int) (transactionRelaxedActionMessageValidation, error) {
	out := transactionRelaxedActionMessageValidation{
		valueCanonical:      true,
		extraFlagsCanonical: true,
		fwdFeeCanonical:     true,
	}
	if root == nil {
		return out, fmt.Errorf("%w: outbound message cell is nil", errTransactionInvalidRelaxedActionMessage)
	}

	var parsed cell.Slice
	if err := root.BeginParseInto(&parsed); err != nil {
		return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	sl := &parsed
	if sl.IsSpecial() {
		if transactionProofBoundary(sl.RawCell()) {
			return out, vmerr.Virtualization(1)
		}
		return out, fmt.Errorf("%w: special message root", errTransactionInvalidRelaxedActionMessage)
	}

	isExternal, err := sl.LoadBoolBit()
	if err != nil {
		return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	if isExternal {
		isOut, err := sl.LoadBoolBit()
		if err != nil {
			return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
		}
		if !isOut {
			return out, fmt.Errorf("%w: external inbound message is not relaxed", errTransactionInvalidRelaxedActionMessage)
		}
		if err = validateBuiltMessageAddress(sl, builtAddressExt|builtAddressInt, builtAddressStructural); err != nil {
			return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
		}
		if err = validateBuiltMessageAddress(sl, builtAddressExt, builtAddressStructural); err != nil {
			return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
		}
		layout, err := transactionValidateRelaxedActionMessageTail(sl, !validateExtra, budget)
		if err != nil {
			return out, err
		}
		out.layout = layout
		out.layoutKnown = true
		return out, nil
	}

	if err = sl.SkipBitsAndRefs(3, 0); err != nil {
		return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	if err = validateBuiltMessageAddress(sl, builtAddressExt|builtAddressInt, builtAddressStructural); err != nil {
		return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	if err = validateBuiltMessageAddress(sl, builtAddressInt, builtAddressStructural); err != nil {
		return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}

	out.valueCanonical, err = transactionLoadRelaxedVarUIntCanonical(sl, 16, false)
	if err != nil {
		return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	if validateExtra {
		extraCanonical, err := transactionValidateCanonicalExtraCurrencyCollection(sl)
		if err != nil {
			return out, err
		}
		out.valueCanonical = out.valueCanonical && extraCanonical
	} else {
		other, err := sl.LoadBoolBit()
		if err != nil {
			return out, fmt.Errorf("%w: extra currency reference: %v", errTransactionInvalidRelaxedActionMessage, err)
		}
		if other {
			extra, err := sl.LoadRefCell()
			if err != nil {
				return out, fmt.Errorf("%w: extra currency reference: %v", errTransactionInvalidRelaxedActionMessage, err)
			}
			if budget != nil {
				if err = transactionValidateTypedDictionary(extra, 32, budget, transactionValidateExtraCurrencyValueShape); err != nil {
					if _, ok := vmerr.AsVirtualization(err); ok {
						return out, err
					}
					return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
				}
			}
		}
	}
	out.extraFlagsCanonical, err = transactionLoadRelaxedVarUIntCanonical(sl, 16, false)
	if err != nil {
		return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	out.fwdFeeCanonical, err = transactionLoadRelaxedVarUIntCanonical(sl, 16, false)
	if err != nil {
		return out, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	layout, err := transactionValidateRelaxedActionMessageTail(sl, !validateExtra, budget)
	if err != nil {
		return out, err
	}
	out.layout = layout
	out.layoutKnown = true
	return out, nil
}

func transactionValidateCanonicalExtraCurrencyCollection(sl *cell.Slice) (bool, error) {
	has, err := sl.LoadBoolBit()
	if err != nil {
		return false, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	if !has {
		return true, nil
	}

	root, err := sl.LoadRefCell()
	if err != nil {
		return false, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	iterator, err := root.AsDict(32).Iterator(false, false)
	if err != nil {
		return false, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}

	canonical := true
	for iterator.Next() {
		value := iterator.View().Value
		itemCanonical, err := transactionLoadRelaxedVarUIntCanonical(&value, 32, true)
		if err != nil {
			return false, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
		}
		canonical = canonical && itemCanonical
		if value.BitsLeft() != 0 || value.RefsNum() != 0 {
			return false, errors.New("extra currency value has trailing data")
		}
	}
	if err = iterator.Err(); err != nil {
		return false, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	return canonical, nil
}

func transactionLoadRelaxedVarUIntCanonical(sl *cell.Slice, size uint, positive bool) (bool, error) {
	if size == 0 {
		return false, cell.ErrInvalidSize
	}

	lenBits := uint(bits.Len64(uint64(size - 1)))
	ln, err := sl.LoadUInt(lenBits)
	if err != nil {
		return false, err
	}
	if ln >= uint64(size) {
		return false, cell.ErrTooBigValue
	}
	if ln == 0 {
		return !positive, nil
	}

	// A canonical value has no leading zero byte, and a value without one is
	// not zero either, so the first byte decides and the number itself never
	// has to be built.
	top, err := sl.LoadUInt(8)
	if err != nil {
		return false, err
	}
	if err = sl.SkipBits(uint(ln-1) * 8); err != nil {
		return false, err
	}
	return top != 0, nil
}

func transactionValidateRelaxedActionMessageTail(sl *cell.Slice, lite bool, budget *int) (transactionOutboundLayout, error) {
	var layout transactionOutboundLayout
	if err := sl.SkipBitsAndRefs(96, 0); err != nil {
		return layout, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}

	hasInit, err := sl.LoadBoolBit()
	if err != nil {
		return layout, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	if hasInit {
		initInRef, err := sl.LoadBoolBit()
		if err != nil {
			return layout, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
		}
		layout.stateInitInRef = initInRef
		if initInRef {
			stateInit, err := sl.LoadRefCell()
			if err != nil {
				return layout, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
			}
			if !transactionSpendActionMessageBudget(budget) {
				return layout, fmt.Errorf("%w: StateInit exceeds cell validation budget", errTransactionInvalidRelaxedActionMessage)
			}
			if err = transactionValidateStateInitCell(stateInit); err != nil {
				if _, ok := vmerr.AsVirtualization(err); ok {
					return layout, err
				}
				return layout, fmt.Errorf("%w: invalid referenced StateInit: %v", errTransactionInvalidRelaxedActionMessage, err)
			}
		} else {
			if err = transactionValidateStateInit(sl); err != nil {
				return layout, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
			}
		}
	}

	bodyInRef, err := sl.LoadBoolBit()
	if err != nil {
		return layout, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
	}
	layout.bodyInRef = bodyInRef
	if bodyInRef {
		ref, err := sl.LoadRefCell()
		if err != nil {
			return layout, fmt.Errorf("%w: %v", errTransactionInvalidRelaxedActionMessage, err)
		}
		if lite {
			if !transactionSpendActionMessageBudget(budget) {
				return layout, fmt.Errorf("%w: message body exceeds cell validation budget", errTransactionInvalidRelaxedActionMessage)
			}
			var body cell.Slice
			if err := ref.BeginParseInto(&body); err != nil {
				return layout, fmt.Errorf("%w: invalid referenced body", errTransactionInvalidRelaxedActionMessage)
			}
			if body.IsSpecial() {
				// ^Any loads its cell to see that it is ordinary.
				if transactionProofBoundary(body.RawCell()) {
					return layout, vmerr.Virtualization(1)
				}
				return layout, fmt.Errorf("%w: invalid referenced body", errTransactionInvalidRelaxedActionMessage)
			}
		}
		if sl.BitsLeft() != 0 || sl.RefsNum() != 0 {
			return layout, fmt.Errorf("%w: trailing data after body reference", errTransactionInvalidRelaxedActionMessage)
		}
	}
	return layout, nil
}

// transactionSpendActionMessageBudget charges one cell of OutListNode
// validation for a referenced part of the message, and reports whether there
// was one left to load it with. Outside that validation nothing is charged.
func transactionSpendActionMessageBudget(budget *int) bool {
	if budget == nil {
		return true
	}
	if *budget <= 0 {
		return false
	}
	*budget--
	return true
}

func transactionPrepareInternalSendAction(scan *transactionMessageScan, allUsage transactionUsage, res *transactionSendActionResult, acc *transactionRuntimeAccount, intMsg *tlb.InternalMessage, layout transactionOutboundLayout, merkleDepth uint16, boundary bool, sendMode uint8, extraFlags *big.Int, cfg *PreparedBlockchainConfig, globalVersion uint32, remainingBalance, msgBalanceRemaining, baseReq *transactionCurrencyBalance, gasFees, currentActionFine *big.Int) (*transactionSendActionResult, transactionOutboundLayout, error) {
	var feeUsage transactionUsage
	var err error
	actionFine := res.actionFine
	maxFineCells := transactionGetSizeLimits(cfg).maxMsgCells
	fineLimitedByFunds := false
	if scan != nil {
		funds := remainingBalance.grams
		if !acc.isSpecial {
			funds, _ = transactionSendActionFineFunds(funds, msgBalanceRemaining.grams, baseReq.grams, gasFees, currentActionFine, sendMode)
		}
		stats, fine, code, err := scan.check(allUsage, cfg, acc, intMsg.DstAddr, funds, intMsg.StateInit, intMsg.Body, layout)
		if err != nil {
			return nil, layout, err
		}
		res.scanned = scan.usage
		feeUsage = stats.usage
		actionFine = fine
		if code != 0 {
			res.actionFine = fine
			return transactionSendResultCode(res, sendMode, code, globalVersion), layout, nil
		}
	} else {
		feeUsage, err = transactionOutboundInternalMessageFeeUsage(cfg, intMsg, layout)
		if err != nil {
			return nil, layout, err
		}
		if globalVersion >= 4 && !acc.isSpecial {
			actionFine, maxFineCells, fineLimitedByFunds = transactionComputeSendActionFineForUsage(cfg, acc.addr, intMsg.DstAddr, feeUsage, remainingBalance.grams, msgBalanceRemaining.grams, baseReq.grams, gasFees, currentActionFine, sendMode)
		}
		if boundary {
			// This is where the reference computes the message size, and
			// maxFineCells is the cell limit it computes it under.
			var extra *cell.Cell
			if globalVersion < 10 && intMsg.ExtraCurrencies != nil {
				extra = intMsg.ExtraCurrencies.AsCell()
			}
			if err = transactionSendBoundaryCheck(maxFineCells, intMsg.StateInit, intMsg.Body, extra, layout); err != nil {
				return nil, layout, err
			}
		}
		limits := transactionGetSizeLimits(cfg)
		if feeUsage.bits > limits.maxMsgBits || feeUsage.cells > limits.maxMsgCells || merkleDepth > 2 {
			res.actionFine = actionFine
			return transactionSendResultCode(res, sendMode, 40, globalVersion), layout, nil
		}
	}
	if scan != nil && len(baseReq.extra) > 512 {
		res.actionFine = actionFine
		return transactionSendResultCode(res, sendMode, 37, globalVersion), layout, nil
	}
	computedFwdFee := transactionComputeForwardFeeForUsage(cfg, acc.addr, intMsg.DstAddr, feeUsage)
	computedIHRFee := transactionComputeIHRFee(cfg, acc.addr, intMsg.DstAddr, computedFwdFee, intMsg.IHRDisabled)
	if acc.isSpecial {
		computedFwdFee.SetInt64(0)
		computedIHRFee.SetInt64(0)
	}
	var suggestedFwdFee, suggestedIHRFee *big.Int
	if globalVersion < 8 {
		suggestedFwdFee = intMsg.FwdFee.NanoRef()
		suggestedIHRFee = extraFlags
	}
	fwdFee := transactionSelectComputedMessageFee(computedFwdFee, suggestedFwdFee)
	ihrFee := transactionSelectComputedMessageFee(computedIHRFee, suggestedIHRFee)
	if intMsg.IHRDisabled {
		// The reference applies the selector first, then clears IHR fees.
		ihrFee = computedIHRFee
	}
	totalFees := new(big.Int).Add(fwdFee, ihrFee)
	collectedFwdFee := transactionFirstPartForwardFee(cfg, acc.addr, intMsg.DstAddr, fwdFee)
	remainingFwdFee := new(big.Int).Sub(fwdFee, collectedFwdFee)

	req := baseReq
	mode := sendMode
	clearMsgBalance := false
	extraRewritten := globalVersion >= 10 && globalVersion < 18
	if mode&128 != 0 {
		if globalVersion >= 10 {
			req = &transactionCurrencyBalance{grams: remainingBalance.grams, extra: baseReq.extra}
		} else {
			req = remainingBalance.copy()
			extraRewritten = true
		}
		mode &^= 1
		clearMsgBalance = true
	} else if mode&64 != 0 {
		req = baseReq.copy()
		req.grams.Add(req.grams, msgBalanceRemaining.grams)
		if globalVersion < 10 && len(msgBalanceRemaining.extra) > 0 {
			req.add(&transactionCurrencyBalance{grams: bigint.FromInt64(0), extra: msgBalanceRemaining.extra})
			extraRewritten = true
		}
		clearMsgBalance = true
		if mode&1 == 0 {
			req.grams.Sub(req.grams, gasFees)
			if currentActionFine != nil {
				req.grams.Sub(req.grams, currentActionFine)
			}
			if req.grams.Sign() < 0 {
				return transactionSendResultCode(res, mode, 37, globalVersion), layout, nil
			}
		}
	}
	if fineLimitedByFunds && feeUsage.cells > maxFineCells {
		res.actionFine = actionFine
		return transactionSendResultCode(res, mode, 40, globalVersion), layout, nil
	}

	debit := req.copy()
	msgAmount := bigint.Set(req.grams)
	if mode&1 != 0 {
		debit.grams.Add(debit.grams, totalFees)
	} else {
		if msgAmount.Cmp(totalFees) < 0 {
			res.actionFine = actionFine
			return transactionSendResultCode(res, mode, 37, globalVersion), layout, nil
		}
		msgAmount.Sub(msgAmount, totalFees)
	}
	if remainingBalance.grams.Cmp(debit.grams) < 0 {
		res.actionFine = actionFine
		return transactionSendResultCode(res, mode, 37, globalVersion), layout, nil
	}
	if globalVersion >= 10 && transactionExtraCount(req.extra) > transactionGetSizeLimits(cfg).maxMsgExtraCurrencies {
		return transactionSendResultCode(res, mode, 44, globalVersion), layout, nil
	}
	if !remainingBalance.hasExtra(debit.extra) {
		res.actionFine = actionFine
		return transactionSendResultCode(res, mode, 38, globalVersion), layout, nil
	}

	outMsg := *intMsg
	// msgAmount was built for this message and is dead after this line.
	outMsg.Amount = tlb.FromOwnedNanoTON(msgAmount)
	if extraRewritten {
		outMsg.ExtraCurrencies, err = req.extraDict()
		if err != nil {
			return nil, layout, err
		}
	}
	outMsg.FwdFee = tlb.FromOwnedNanoTON(remainingFwdFee)
	if globalVersion < 12 {
		outMsg.IHRFee = tlb.FromNanoTON(ihrFee)
	} else {
		outMsg.IHRFee = tlb.FromNanoTON(extraFlags)
	}
	msgCell, err := transactionBuildInternalMessage(&outMsg, layout)
	if err != nil {
		if transactionOutboundMessagePackingError(err) {
			// Retry StateInit first, then body, with a fresh fee/funds check
			// between them. Jumping to the final layout can overcharge a fine.
			next := layout
			if !next.stateInitInRef {
				move, err := transactionStateInitRefRetryNeeded(outMsg.StateInit)
				if err != nil {
					return nil, layout, err
				}
				next.stateInitInRef = move
			}
			if next == layout && !next.bodyInRef && transactionMessageBodyRefRetryNeeded(outMsg.Body) {
				next.bodyInRef = true
			}
			res.actionFine = actionFine
			res.packingFailed = true
			return res, next, nil
		}
		return nil, layout, fmt.Errorf("failed to serialize outbound internal message: %w", err)
	}

	// Strong validation of the packed Message charges its root and each
	// typed reference. At 512 currencies the trie alone spends 1023 of
	// the 1024 operations; any referenced StateInit or body goes over.
	if scan != nil && len(req.extra) == 512 && (layout.stateInitInRef || layout.bodyInRef) {
		res.resultCode = 34
		res.actionFine = actionFine
		return res, layout, nil
	}
	res.msgCell = msgCell
	res.msg = &tlb.Message{MsgType: tlb.MsgTypeInternal, Msg: &outMsg}
	// The reference computes the message size stat from the original relaxed
	// message value, before mode 64/128 attaches inbound/account balance, so
	// the outbound size accounting uses the action message's own extra
	// currencies rather than the merged set.
	usageMsg := outMsg
	usageMsg.ExtraCurrencies = intMsg.ExtraCurrencies
	if scan != nil {
		res.usage = transactionAddUsage(feeUsage, transactionUsage{cells: 1, bits: uint64(msgCell.BitsSize())})
	} else {
		res.usage, err = transactionOutboundInternalMessageActionUsage(cfg, &usageMsg, msgCell, layout)
		if err != nil {
			return nil, layout, err
		}
	}
	res.debit = debit
	res.totalFwdFees = totalFees
	res.totalActionFees = collectedFwdFee
	res.clearMsgBalance = clearMsgBalance
	if globalVersion >= 15 && !acc.isSpecial {
		res.failActionFine = actionFine
	}
	if sendMode&0xA0 == 0xA0 {
		res.deleteAccount = true
	}
	return res, layout, nil
}

func transactionSendModeInvalid(mode uint8) bool {
	return mode&^uint8(0xE3) != 0 || mode&0xC0 == 0xC0
}

func transactionOutboundSourceValid(src, current, exact *address.Address) bool {
	if src == nil || src.Type() == address.NoneAddress {
		return true
	}
	if src.Type() != address.StdAddress {
		return false
	}
	if current != nil && current.Type() == address.StdAddress && src.Equals(current) {
		return true
	}
	return exact != nil && exact.Type() == address.StdAddress && src.Equals(exact)
}

func transactionSendInvalidSource(out *transactionSendActionResult, mode uint8, globalVersion uint32) *transactionSendActionResult {
	if globalVersion >= 13 && mode&2 != 0 {
		out.skipped = true
		return out
	}
	out.resultCode = 35
	return out
}

func transactionSendInvalidDestination(out *transactionSendActionResult, mode uint8, globalVersion uint32) *transactionSendActionResult {
	if transactionSendIgnoreError(out, mode, globalVersion) {
		return out
	}
	out.resultCode = 36
	return out
}

func transactionSendResultCode(out *transactionSendActionResult, mode uint8, code int32, globalVersion uint32) *transactionSendActionResult {
	if transactionSendIgnoreError(out, mode, globalVersion) {
		return out
	}
	out.resultCode = code
	return out
}

func transactionSendIgnoreError(out *transactionSendActionResult, mode uint8, globalVersion uint32) bool {
	if mode&2 == 0 {
		return false
	}
	if globalVersion >= 8 {
		out.skipped = true
	} else {
		out.ignored = true
	}
	return true
}

func transactionSendPrepassInvalid(out *transactionSendActionResult, mode uint8, globalVersion uint32) *transactionSendActionResult {
	if globalVersion >= 8 && mode&2 != 0 {
		out.skipped = true
		return out
	}
	out.resultCode = 34
	out.invalid = globalVersion < 18
	return out
}

func transactionSendPrepassInvalidV13(out *transactionSendActionResult, mode uint8, globalVersion uint32) *transactionSendActionResult {
	if globalVersion >= 13 && mode&2 != 0 {
		out.skipped = true
		return out
	}
	out.resultCode = 34
	return out
}

func transactionProcessReserveAction(act tlb.ActionReserveCurrency, nonCanonical bool, originalBalance, remainingBalance, reservedBalance *transactionCurrencyBalance, globalVersion uint32) (*transactionReserveActionResult, error) {
	out := &transactionReserveActionResult{}
	mode := act.Mode
	if globalVersion >= 4 && mode&16 != 0 {
		mode &^= 16
		out.bounceOnFail = true
	}
	if mode&^uint8(15) != 0 {
		out.resultCode = 34
		return out, nil
	}
	if nonCanonical {
		out.resultCode = 34
		return out, nil
	}

	if globalVersion >= 10 && !transactionExtraDictAbsent(act.Currency.ExtraCurrencies) {
		out.resultCode = 34
		return out, nil
	}
	reserve, err := transactionCurrencyFromCollection(act.Currency)
	if err != nil {
		out.resultCode = 34
		return out, nil
	}

	if mode&4 != 0 {
		if originalBalance == nil {
			// the base went negative and is not a valid currency collection
			out.resultCode = 34
			return out, nil
		}
		if mode&8 != 0 {
			if globalVersion < 10 {
				nextReserve := originalBalance.copy()
				if !nextReserve.sub(reserve) {
					out.resultCode = 34
					return out, nil
				}
				reserve = nextReserve
			} else if originalBalance.grams == nil {
				reserve.grams.Neg(reserve.grams)
			} else {
				reserve.grams.Sub(originalBalance.grams, reserve.grams)
			}
			if reserve.grams.Sign() < 0 {
				out.resultCode = 34
				return out, nil
			}
		} else {
			if globalVersion < 10 {
				reserve.add(originalBalance)
			} else if originalBalance.grams != nil {
				reserve.grams.Add(reserve.grams, originalBalance.grams)
			}
		}
	} else if mode&8 != 0 {
		out.resultCode = 34
		return out, nil
	}

	if reserve.grams.Sign() < 0 {
		out.resultCode = 34
		return out, nil
	}
	if mode&2 != 0 {
		if globalVersion >= 9 {
			reserve.clamp(remainingBalance)
		} else if reserve.grams.Cmp(remainingBalance.grams) > 0 {
			reserve.grams.Set(remainingBalance.grams)
		}
	}
	if reserve.grams.Cmp(remainingBalance.grams) > 0 {
		out.resultCode = 37
		return out, nil
	}
	if !remainingBalance.hasExtra(reserve.extra) {
		out.resultCode = 38
		return out, nil
	}

	newBalance := remainingBalance.copy()
	if !newBalance.sub(reserve) {
		out.resultCode = 38
		return out, nil
	}
	if mode&1 != 0 {
		if globalVersion >= 10 {
			newBalance.grams, reserve.grams = reserve.grams, newBalance.grams
		} else {
			newBalance, reserve = reserve, newBalance
		}
	}

	*remainingBalance = *newBalance
	reservedBalance.add(reserve)
	return out, nil
}

func transactionProcessChangeLibraryAction(act tlb.ActionChangeLibrary, current *cell.Dictionary, cfg *PreparedBlockchainConfig, globalVersion uint32, isSpecial bool) (*transactionChangeLibraryActionResult, error) {
	out := &transactionChangeLibraryActionResult{}
	mode := act.Mode
	if globalVersion >= 4 && mode&16 != 0 {
		mode &^= 16
		out.bounceOnFail = true
	}
	if mode > 2 {
		out.resultCode = 34
		return out, nil
	}
	if globalVersion >= 15 {
		if mode == 1 || !isSpecial {
			out.resultCode = 46
			return out, nil
		}
	}

	libs := cell.NewDict(256)
	if current != nil {
		// A present empty root is malformed, not an absent dictionary.
		libs = current.Copy()
	}

	var libHash cell.Hash
	var hasLibHash bool
	var libRef *cell.Cell
	switch ref := act.LibRef.(type) {
	case tlb.LibRefHash:
		rawHash := transactionNormalizeBits256(ref.LibHash)
		if len(rawHash) == 32 {
			copy(libHash[:], rawHash)
			hasLibHash = true
		}
	case tlb.LibRefRef:
		libRef = ref.Library
		if libRef != nil {
			libHash = libRef.HashKey()
			hasLibHash = true
		}
	default:
		out.resultCode = 34
		return out, nil
	}
	if !hasLibHash {
		out.resultCode = 34
		return out, nil
	}

	key := cell.BeginCell().MustStoreSlice(libHash[:], 256).EndCell()
	if mode == 0 {
		if err := libs.Delete(key); err != nil {
			return transactionChangeLibraryDictFailure(out, err)
		}
		out.nextLibraries = libs
		return out, nil
	}

	existing, err := libs.LoadValue(key)
	if err != nil && !errors.Is(err, cell.ErrNoSuchKeyInDict) {
		return transactionChangeLibraryDictFailure(out, err)
	}
	if err == nil {
		isPublic, loadErr := existing.LoadBoolBit()
		existingRef, refErr := existing.LoadRefCell()
		if loadErr == nil && refErr == nil && existingRef != nil && existingRef.HashKey() == libHash {
			libRef = existingRef
			if isPublic == (mode == 2) {
				out.nextLibraries = libs
				return out, nil
			}
		}
	}
	if libRef == nil {
		out.resultCode = 41
		return out, nil
	}

	stats, err := transactionCellStatsForRoots(true, libRef)
	if err != nil {
		return nil, err
	}
	if stats.usage.cells > transactionGetSizeLimits(cfg).maxLibraryCells || stats.merkleDepth > 2 {
		out.resultCode = 43
		return out, nil
	}
	value := cell.BeginCell().MustStoreBoolBit(mode == 2).MustStoreRef(libRef).EndCell()
	if err := libs.Set(key, value); err != nil {
		return transactionChangeLibraryDictFailure(out, err)
	}
	out.nextLibraries = libs
	return out, nil
}

// transactionChangeLibraryDictFailure is the outcome of a failed operation on
// the library dictionary. The delete, the lookup and the set load the nodes on
// the path of the key, and a delete also the sibling it merges into the
// parent. A proof boundary among them ends the emulation; every other failure
// of the dictionary is result code 42.
func transactionChangeLibraryDictFailure(out *transactionChangeLibraryActionResult, err error) (*transactionChangeLibraryActionResult, error) {
	if transactionDictProofBoundary(err) {
		return nil, vmerr.Virtualization(1)
	}

	out.resultCode = 42
	return out, nil
}

// transactionDictProofBoundary reports whether a dictionary operation failed on
// a node that is a proof boundary. cell.Dictionary rejects every special node
// alike. The reference loads a dictionary node through load_cell_slice_ref,
// which raises VmVirtError on a boundary and VmError on any other special
// cell; the action phase catches only the second, as an invalid dictionary.
func transactionDictProofBoundary(err error) bool {
	var special *cell.DictSpecialCellError
	return errors.As(err, &special) && transactionProofBoundary(special.Cell)
}

func transactionActionResultArg(i int) *int32 {
	if i == 0 {
		return nil
	}
	arg := int32(i)
	return &arg
}

var errTransactionInvalidDestination = errors.New("invalid outbound destination address")

func transactionPrepareNormalizedOutboundMessage(original *cell.Cell, msg *tlb.Message, layout transactionOutboundLayout, normalizedInternalDst, srcAddr *address.Address, createdLT uint64, now uint32, cfg *PreparedBlockchainConfig) (transactionNormalizedOutboundMessage, error) {
	msgCell, normalizedMsg, err := transactionNormalizeParsedOutboundMessage(msg, layout, normalizedInternalDst, srcAddr, createdLT, now, cfg)
	if err != nil {
		if !errors.Is(err, errTransactionOutboundMessageDoesNotFit) {
			return transactionNormalizedOutboundMessage{}, err
		}

		normalizedMsg, err = transactionNormalizeParsedOutboundMessageFields(msg, normalizedInternalDst, srcAddr, createdLT, now, cfg)
		if err != nil {
			return transactionNormalizedOutboundMessage{}, err
		}
		stats, err := transactionMessageStats(original, true)
		if err != nil {
			return transactionNormalizedOutboundMessage{}, err
		}
		return transactionNormalizedOutboundMessage{
			msg:    normalizedMsg,
			layout: layout,
			stats:  stats,
		}, nil
	}

	stats, err := transactionMessageStats(msgCell, true)
	if err != nil {
		return transactionNormalizedOutboundMessage{}, err
	}

	return transactionNormalizedOutboundMessage{
		msg:    normalizedMsg,
		layout: layout,
		stats:  stats,
	}, nil
}

func transactionNormalizeOutboundMessage(msgCell *cell.Cell, srcAddr *address.Address, createdLT uint64, now uint32, cfg *PreparedBlockchainConfig) (*cell.Cell, error) {
	if msgCell == nil {
		return nil, errors.New("outbound message cell is nil")
	}

	layout, err := transactionOutboundMessageLayout(msgCell)
	if err != nil {
		return nil, fmt.Errorf("failed to decode outbound message layout: %w", err)
	}

	var msg tlb.Message
	if err = transactionParseCell(&msg, msgCell); err != nil {
		return nil, fmt.Errorf("failed to decode outbound message: %w", err)
	}

	normalized, _, err := transactionNormalizeParsedOutboundMessage(&msg, layout, nil, srcAddr, createdLT, now, cfg)
	return normalized, err
}

func transactionNormalizeParsedOutboundMessage(msg *tlb.Message, layout transactionOutboundLayout, normalizedInternalDst, srcAddr *address.Address, createdLT uint64, now uint32, cfg *PreparedBlockchainConfig) (*cell.Cell, tlb.Message, error) {
	out, err := transactionNormalizeParsedOutboundMessageFields(msg, normalizedInternalDst, srcAddr, createdLT, now, cfg)
	if err != nil {
		return nil, tlb.Message{}, err
	}

	switch out.MsgType {
	case tlb.MsgTypeInternal:
		msgCell, err := transactionInternalMessageToCell(out.AsInternal(), layout)
		return msgCell, out, err
	case tlb.MsgTypeExternalOut:
		msgCell, err := transactionExternalOutMessageToCell(out.AsExternalOut(), layout)
		return msgCell, out, err
	default:
		return nil, tlb.Message{}, fmt.Errorf("unsupported outbound message type %s", out.MsgType)
	}
}

func transactionNormalizeParsedOutboundMessageFields(msg *tlb.Message, normalizedInternalDst, srcAddr *address.Address, createdLT uint64, now uint32, cfg *PreparedBlockchainConfig) (tlb.Message, error) {
	switch msg.MsgType {
	case tlb.MsgTypeInternal:
		out := *msg.AsInternal()
		out.SrcAddr = srcAddr
		out.Bounced = false
		if normalizedInternalDst != nil {
			out.DstAddr = normalizedInternalDst
		} else {
			dst, ok := transactionValidateAndNormalizeInternalDestAddr(out.DstAddr, cfg, srcAddr)
			if !ok {
				return tlb.Message{}, errTransactionInvalidDestination
			}
			out.DstAddr = dst
		}
		out.CreatedLT = createdLT
		out.CreatedAt = now
		return tlb.Message{MsgType: tlb.MsgTypeInternal, Msg: &out}, nil
	case tlb.MsgTypeExternalOut:
		out := *msg.AsExternalOut()
		out.SrcAddr = srcAddr
		out.CreatedLT = createdLT
		out.CreatedAt = now
		return tlb.Message{MsgType: tlb.MsgTypeExternalOut, Msg: &out}, nil
	default:
		return tlb.Message{}, fmt.Errorf("unsupported outbound message type %s", msg.MsgType)
	}
}

type transactionOutboundLayout struct {
	stateInitInRef bool
	bodyInRef      bool
}

func transactionOutboundMessageLayout(msgCell *cell.Cell) (transactionOutboundLayout, error) {
	var msg tlb.MessageRelaxed
	if err := transactionParseCell(&msg, msgCell); err != nil {
		return transactionOutboundLayout{}, err
	}

	if msg.MsgType != tlb.MsgTypeInternal && msg.MsgType != tlb.MsgTypeExternalOut {
		return transactionOutboundLayout{}, errors.New("message is not an outbound action")
	}

	return transactionOutboundLayout{
		stateInitInRef: msg.Init.Exists && msg.Init.InRef,
		bodyInRef:      msg.Body.InRef,
	}, nil
}

func transactionInternalMessageToCell(msg *tlb.InternalMessage, layout transactionOutboundLayout) (*cell.Cell, error) {
	out, _, err := transactionInternalMessageToCellWithLayout(msg, layout)
	return out, err
}

func transactionInternalMessageToCellWithLayout(msg *tlb.InternalMessage, layout transactionOutboundLayout) (*cell.Cell, transactionOutboundLayout, error) {
	moveStateInitOnRetry, err := transactionStateInitRefRetryNeeded(msg.StateInit)
	if err != nil {
		return nil, layout, err
	}

	return transactionMessageToCellWithRetry(layout, moveStateInitOnRetry, transactionMessageBodyRefRetryNeeded(msg.Body), func(next transactionOutboundLayout) (*cell.Cell, error) {
		return transactionBuildInternalMessage(msg, next)
	})
}

// transactionBuildInternalMessage serializes one layout so the caller can
// recheck fees and funds between retries.
func transactionBuildInternalMessage(msg *tlb.InternalMessage, layout transactionOutboundLayout) (*cell.Cell, error) {
	builder := cell.BeginCell()
	if err := builder.StoreBoolBit(false); err != nil {
		return nil, err
	}
	if err := builder.StoreBoolBit(msg.IHRDisabled); err != nil {
		return nil, err
	}
	if err := builder.StoreBoolBit(msg.Bounce); err != nil {
		return nil, err
	}
	if err := builder.StoreBoolBit(msg.Bounced); err != nil {
		return nil, err
	}
	if err := builder.StoreAddr(msg.SrcAddr); err != nil {
		return nil, err
	}
	if err := builder.StoreAddr(msg.DstAddr); err != nil {
		return nil, err
	}
	if err := builder.StoreBigCoins(msg.Amount.NanoRef()); err != nil {
		return nil, err
	}
	if err := builder.StoreDict(msg.ExtraCurrencies); err != nil {
		return nil, err
	}
	if err := builder.StoreBigCoins(msg.IHRFee.NanoRef()); err != nil {
		return nil, err
	}
	if err := builder.StoreBigCoins(msg.FwdFee.NanoRef()); err != nil {
		return nil, err
	}
	if err := builder.StoreUInt(msg.CreatedLT, 64); err != nil {
		return nil, err
	}
	if err := builder.StoreUInt(uint64(msg.CreatedAt), 32); err != nil {
		return nil, err
	}
	if err := transactionStoreStateInit(builder, msg.StateInit, layout.stateInitInRef); err != nil {
		return nil, err
	}
	if err := transactionStoreMessageBody(builder, msg.Body, layout.bodyInRef); err != nil {
		return nil, err
	}
	return builder.EndCell(), nil
}

func transactionExternalOutMessageToCell(msg *tlb.ExternalMessageOut, layout transactionOutboundLayout) (*cell.Cell, error) {
	moveStateInitOnRetry, err := transactionStateInitRefRetryNeeded(msg.StateInit)
	if err != nil {
		return nil, err
	}

	out, _, err := transactionMessageToCellWithRetry(layout, moveStateInitOnRetry, transactionMessageBodyRefRetryNeeded(msg.Body), func(next transactionOutboundLayout) (*cell.Cell, error) {
		return transactionBuildExternalMessage(msg, next)
	})
	return out, err
}

func transactionBuildExternalMessage(msg *tlb.ExternalMessageOut, layout transactionOutboundLayout) (*cell.Cell, error) {
	builder := cell.BeginCell()
	if err := builder.StoreUInt(0b11, 2); err != nil {
		return nil, err
	}
	if err := builder.StoreAddr(msg.SrcAddr); err != nil {
		return nil, err
	}
	if err := builder.StoreAddr(msg.DstAddr); err != nil {
		return nil, err
	}
	if err := builder.StoreUInt(msg.CreatedLT, 64); err != nil {
		return nil, err
	}
	if err := builder.StoreUInt(uint64(msg.CreatedAt), 32); err != nil {
		return nil, err
	}
	if err := transactionStoreStateInit(builder, msg.StateInit, layout.stateInitInRef); err != nil {
		return nil, err
	}
	if err := transactionStoreMessageBody(builder, msg.Body, layout.bodyInRef); err != nil {
		return nil, err
	}
	return builder.EndCell(), nil
}

func transactionMessageToCellWithRetry(layout transactionOutboundLayout, moveStateInitOnRetry, moveBodyOnRetry bool, build func(transactionOutboundLayout) (*cell.Cell, error)) (*cell.Cell, transactionOutboundLayout, error) {
	out, err := build(layout)
	if err == nil {
		return out, layout, nil
	}
	if !transactionOutboundMessagePackingError(err) {
		return nil, layout, err
	}
	if !layout.stateInitInRef && moveStateInitOnRetry {
		next := layout
		next.stateInitInRef = true
		if out, retryErr := build(next); retryErr == nil {
			return out, next, nil
		} else if !transactionOutboundMessagePackingError(retryErr) {
			return nil, next, retryErr
		} else {
			err = retryErr
		}
		layout = next
	}
	if !layout.bodyInRef && moveBodyOnRetry {
		next := layout
		next.bodyInRef = true
		out, err = build(next)
		if err == nil {
			return out, next, nil
		}
		layout = next
	}
	return nil, layout, fmt.Errorf("%w: %w", errTransactionOutboundMessageDoesNotFit, err)
}

func transactionMessageBodyRefRetryNeeded(body *cell.Cell) bool {
	return body != nil && (body.BitsSize() > 0 || body.RefsNum() > 0)
}

func transactionOutboundMessagePackingError(err error) bool {
	return errors.Is(err, cell.ErrNotFit1023) || errors.Is(err, cell.ErrTooMuchRefs) || errors.Is(err, cell.ErrCellDepthLimit)
}

func transactionStateInitRefRetryNeeded(state *tlb.StateInit) (bool, error) {
	if state == nil {
		return false, nil
	}
	stateCell, err := tlb.ToCell(state)
	if err != nil {
		return false, err
	}
	return stateCell.RefsNum() >= 2, nil
}

func transactionStoreStateInit(builder *cell.Builder, state *tlb.StateInit, inRef bool) error {
	if state == nil {
		return builder.StoreBoolBit(false)
	}

	stateCell, err := tlb.ToCell(state)
	if err != nil {
		return err
	}
	if err := builder.StoreBoolBit(true); err != nil {
		return err
	}
	if err := builder.StoreBoolBit(inRef); err != nil {
		return err
	}
	if inRef {
		return builder.StoreRef(stateCell)
	}
	return builder.StoreBuilder(stateCell.ToBuilder())
}

func transactionStoreMessageBody(builder *cell.Builder, body *cell.Cell, inRef bool) error {
	if body == nil {
		body = cell.BeginCell().EndCell()
	}
	if err := builder.StoreBoolBit(inRef); err != nil {
		return err
	}
	if inRef {
		return builder.StoreRef(body)
	}
	return builder.StoreBuilder(body.ToBuilder())
}

func transactionValidateAndNormalizeInternalDestAddr(addr *address.Address, cfg *PreparedBlockchainConfig, srcAddr *address.Address) (*address.Address, bool) {
	return transactionValidateAndNormalizeInternalAddr(addr, cfg, cfg.globalVersion() < 10, srcAddr)
}

func transactionValidateAndNormalizeBounceDestAddr(addr *address.Address, cfg *PreparedBlockchainConfig, accountAddr *address.Address) (*address.Address, bool) {
	return transactionValidateAndNormalizeInternalAddr(addr, cfg, true, accountAddr)
}

func transactionValidateAndNormalizeInternalAddr(addr *address.Address, cfg *PreparedBlockchainConfig, allowAnycast bool, rewriteBase *address.Address) (*address.Address, bool) {
	if addr == nil {
		return nil, false
	}
	if addr.Type() != address.StdAddress && addr.Type() != address.VarAddress {
		return nil, false
	}

	addrLen := addr.BitsLen()
	if addr.Workchain() == address.MasterchainID {
		if addrLen != 256 {
			return nil, false
		}
	} else {
		// When config param 12 is absent (partial emulation configs), keep the
		// legacy behavior and skip the workchain-specific checks.
		descr, found, checksEnabled := cfg.workchainDescr(addr.Workchain())
		if checksEnabled && (!found || !descr.AcceptMessages() || !descr.ValidAddressLength(addrLen)) {
			return nil, false
		}
	}

	if anycast := addr.Anycast(); anycast != nil {
		if !allowAnycast {
			return nil, false
		}
		var ok bool
		addr, ok = transactionRewriteAnycastPrefix(addr, anycast, rewriteBase)
		if !ok {
			return nil, false
		}
	}

	return transactionNormalizeInternalDestAddr(addr), true
}

func transactionRewriteAnycastPrefix(addr *address.Address, anycast *address.Anycast, base *address.Address) (*address.Address, bool) {
	depth := anycast.Depth()
	if depth == 0 || depth > 30 || base == nil {
		return nil, false
	}
	baseData := base.Data()
	prefix := anycast.Prefix()
	if len(baseData) != 32 || uint(len(prefix)*8) < depth {
		return nil, false
	}
	for i := uint(0); i < depth; i++ {
		if transactionBit(prefix, int(i)) != transactionBit(baseData, int(i)) {
			next := addr.Copy()
			next.SetAnycast(address.NewAnycast(depth, transactionAddressPrefix(baseData, depth)))
			return next, true
		}
	}
	return addr, true
}

func transactionAddressPrefix(data []byte, depth uint) []byte {
	out := append([]byte(nil), data[:(depth+7)/8]...)
	if rem := depth % 8; rem != 0 {
		out[len(out)-1] &= 0xFF << (8 - rem)
	}
	return out
}

func transactionOutboundInternalDestTypeValid(addr *address.Address) bool {
	return addr != nil && (addr.Type() == address.StdAddress || addr.Type() == address.VarAddress)
}

func transactionNormalizeInternalDestAddr(addr *address.Address) *address.Address {
	if addr == nil || addr.Type() != address.VarAddress || addr.BitsLen() != 256 {
		return addr
	}
	if addr.Workchain() < -128 || addr.Workchain() >= 128 {
		return addr
	}
	return address.NewAddress(0, byte(int8(addr.Workchain())), append([]byte(nil), addr.Data()...)).WithAnycast(addr.Anycast())
}
