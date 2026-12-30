package tvm

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/internal/bigint"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vm"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

// PreparedAccount is an account state parsed once into the representation the
// transaction executor needs. Build it with PrepareAccount at the start of each
// block; each TransactionExecutionResult carries the follow-up PreparedAccount
// for the next transaction of that account within the same block. The follow-up
// also retains transient context that account_none cannot serialize.
type PreparedAccount struct {
	shard   *tlb.ShardAccount
	state   *tlb.AccountState
	runtime transactionRuntimeAccount
}

// PrepareAccount parses the shard account state exactly once. addr is the
// account address used for non-existing accounts (a lane always knows its
// account); it may be nil for existing accounts, whose address comes from the
// parsed state. Use it again at the start of a new block to discard the previous
// block's transient execution context.
func PrepareAccount(shard *tlb.ShardAccount, addr *address.Address) (*PreparedAccount, error) {
	if err := validateTransactionShardAccount(shard); err != nil {
		return nil, err
	}

	var state tlb.AccountState
	if err := parseTransactionAccountStateExact(&state, shard.Account); err != nil {
		return nil, err
	}
	return prepareAccountFromState(shard, &state, addr, nil, nil)
}

// PrepareParsedAccount wraps an already-parsed shard account state; state must
// be the parsed form of shard.Account.
func PrepareParsedAccount(shard *tlb.ShardAccount, state *tlb.AccountState, addr *address.Address) (*PreparedAccount, error) {
	if err := validateTransactionShardAccount(shard); err != nil {
		return nil, err
	}
	if state == nil {
		return nil, errors.New("parsed account state is required")
	}
	if err := validateTransactionAccountStructure(shard.Account); err != nil {
		return nil, fmt.Errorf("invalid account state structure: %w", err)
	}

	stateCell, err := state.ToCell()
	if err != nil {
		return nil, fmt.Errorf("failed to serialize parsed account state: %w", err)
	}
	if stateCell.HashKey() != shard.Account.HashKey() {
		return nil, errors.New("parsed account state does not match shard account root")
	}

	return prepareAccountFromState(shard, state, addr, nil, nil)
}

func validateTransactionShardAccount(shard *tlb.ShardAccount) error {
	if shard == nil {
		return errors.New("shard account is required")
	}
	if shard.Account == nil {
		return errors.New("shard account root is nil")
	}
	if len(shard.LastTransHash) != 32 {
		return fmt.Errorf("shard account last transaction hash must be 32 bytes, got %d", len(shard.LastTransHash))
	}
	return nil
}

func parseTransactionAccountStateExact(state *tlb.AccountState, root *cell.Cell) error {
	if err := validateTransactionAccountStructure(root); err != nil {
		return fmt.Errorf("invalid account state structure: %w", err)
	}

	loader, err := root.BeginParse()
	if err != nil {
		return fmt.Errorf("failed to decode account state: %w", err)
	}
	if err = tlb.LoadFromCell(state, loader); err != nil {
		return fmt.Errorf("failed to decode account state: %w", err)
	}
	if loader.BitsLeft() != 0 || loader.RefsNum() != 0 {
		return fmt.Errorf("account state has trailing data: %d bits, %d refs", loader.BitsLeft(), loader.RefsNum())
	}
	return nil
}

// transactionValidateOpsBudget is the operation budget the reference threads
// through this very walk: block::tlb::t_ShardAccount.validate_csr(10000, ...)
// (validator/impl/validate-query.cpp:3085). One operation buys entry into one
// cell -- TLB::validate_ref_internal refuses to descend once the budget is
// exhausted (crypto/tl/tlblib.cpp:128-147) -- so the ceiling is a cell count,
// not a field count.
//
// Only two places in the walk descend into a cell. The ^Account reference is
// the first, and the extra-currency dictionary spends one per hashmap node
// (HashmapE::validate -> Hashmap::validate_skip -> HashmapNode::validate_skip,
// crypto/block/block-parse.cpp:495-525). StateInit code/data/library are
// ^Cell, i.e. RefAnything, whose inherited TLB::validate never follows the
// reference (crypto/tl/tlblib.hpp:1026-1034), so they cost nothing on either
// side and bounding the dictionary bounds the whole walk.
const transactionValidateOpsBudget = 10000

// validateTransactionAccountStructure checks shard-account structure and the
// stricter stored-account address rule. StateInit.library remains opaque here;
// only message StateInitWithLibs uses the HashmapE 256 SimpleLib schema.
func validateTransactionAccountStructure(root *cell.Cell) error {
	var loader cell.Slice
	if err := root.BeginParseInto(&loader); err != nil {
		return err
	}

	exists, err := loader.LoadBoolBit()
	if err != nil {
		return err
	}
	if !exists {
		return transactionRequireEmptySlice(&loader)
	}

	if err = validateTransactionAccountAddress(&loader); err != nil {
		return err
	}
	if err = validateTransactionVarUInteger(&loader, 7, 3, false); err != nil {
		return fmt.Errorf("invalid storage cells usage: %w", err)
	}
	if err = validateTransactionVarUInteger(&loader, 7, 3, false); err != nil {
		return fmt.Errorf("invalid storage bits usage: %w", err)
	}

	storageExtra, err := loader.LoadUInt(3)
	if err != nil {
		return err
	}
	switch storageExtra {
	case 0:
	case 1:
		if err = loader.SkipBits(256); err != nil {
			return err
		}
	default:
		return fmt.Errorf("invalid storage extra tag %d", storageExtra)
	}
	if err = loader.SkipBits(32); err != nil {
		return err
	}

	hasDuePayment, err := loader.LoadBoolBit()
	if err != nil {
		return err
	}
	if hasDuePayment {
		if err = validateTransactionVarUInteger(&loader, 16, 4, false); err != nil {
			return fmt.Errorf("invalid due payment: %w", err)
		}
	}

	if err = loader.SkipBits(64); err != nil {
		return err
	}
	if err = validateTransactionVarUInteger(&loader, 16, 4, false); err != nil {
		return fmt.Errorf("invalid account balance: %w", err)
	}
	if err = validateTransactionExtraCurrencies(&loader); err != nil {
		return err
	}
	if err = validateTransactionAccountState(&loader); err != nil {
		return err
	}
	return transactionRequireEmptySlice(&loader)
}

func validateTransactionAccountAddress(loader *cell.Slice) error {
	tag, err := loader.LoadUInt(2)
	if err != nil {
		return err
	}
	if tag != 2 {
		return fmt.Errorf("existing account address must be addr_std, got tag %d", tag)
	}

	hasAnycast, err := loader.LoadBoolBit()
	if err != nil {
		return err
	}
	if hasAnycast {
		depth, err := loader.LoadUInt(5)
		if err != nil {
			return err
		}
		if depth == 0 || depth > 30 {
			return fmt.Errorf("invalid account anycast depth %d", depth)
		}
		if err = loader.SkipBits(uint(depth)); err != nil {
			return err
		}
	}
	return loader.SkipBits(8 + 256)
}

func validateTransactionVarUInteger(loader *cell.Slice, limit uint64, lengthBits uint, positive bool) error {
	length, err := loader.LoadUInt(lengthBits)
	if err != nil {
		return err
	}
	if length >= limit || (positive && length == 0) {
		return fmt.Errorf("invalid length %d", length)
	}
	if length == 0 {
		return nil
	}

	first, err := loader.PreloadUInt(8)
	if err != nil {
		return err
	}
	if first == 0 {
		return errors.New("leading zero byte")
	}
	return loader.SkipBits(uint(length * 8))
}

func validateTransactionExtraCurrencies(loader *cell.Slice) error {
	hasExtra, err := loader.LoadBoolBit()
	if err != nil {
		return err
	}
	if !hasExtra {
		return nil
	}

	root, err := loader.LoadRefCell()
	if err != nil {
		return err
	}
	// The dictionary walk below is the only unbounded traversal of this
	// validation; charge it against the same budget the reference spends, minus
	// the one operation the ^Account reference already cost, so a dictionary too
	// large for validate_csr(10000) is refused before it is walked instead of
	// after.
	if err = transactionSpendCellBudget(root, transactionValidateOpsBudget-1); err != nil {
		return fmt.Errorf("invalid extra currencies dictionary: %w", err)
	}
	ok, err := root.AsDict(32).ValidateCheck(validateTransactionExtraCurrencyValue, false)
	if err != nil {
		return fmt.Errorf("invalid extra currencies dictionary: %w", err)
	}
	if !ok {
		return errors.New("invalid extra currencies dictionary")
	}
	return nil
}

// transactionSpendCellBudget charges one operation per cell entered in the tree
// rooted at root, the way TLB::validate_ref_internal does: a subtree reachable
// by several references is charged once per reference, and the walk stops as
// soon as the budget would go negative.
//
// Every reference is followed, which for a well-formed dictionary is exactly
// the set of hashmap nodes: leaves hold VarUInteger 32 inline and forks are
// required to hold nothing but their two branches, since validate_ref_internal
// only accepts a cell it consumed completely (cs.empty_ext()). A dictionary the
// reference accepts therefore costs the same here as it does there.
//
// The walk is deliberately trace-free: the account structure is also validated
// through the usage-traced root that builds the collated proof, and counting
// cells must not widen that read set.
func transactionSpendCellBudget(root *cell.Cell, budget int) error {
	if root == nil {
		return nil
	}
	initialBudget := budget

	// A dictionary an account really carries is a handful of nodes deep, so the
	// pending set stays on the goroutine stack for everything but an attack.
	var pending [32]*cell.Cell
	stack := append(pending[:0], root.WithoutTrace())
	for len(stack) > 0 {
		current := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if budget <= 0 {
			return fmt.Errorf("exceeds the %d cell validation budget", initialBudget)
		}
		budget--
		if current.IsLazy() {
			var err error
			current, err = current.WithoutTrace().Prewarm()
			if err != nil {
				return err
			}
		}

		for i := 0; i < int(current.RefsNum()); i++ {
			ref, err := current.PeekRef(i)
			if err != nil {
				return err
			}
			stack = append(stack, ref)
		}
	}
	return nil
}

func validateTransactionExtraCurrencyValue(value *cell.Slice, _ *cell.Cell) (bool, error) {
	if err := validateTransactionVarUInteger(value, 32, 5, true); err != nil {
		return false, err
	}
	if err := transactionRequireEmptySlice(value); err != nil {
		return false, err
	}
	return true, nil
}

func validateTransactionAccountState(loader *cell.Slice) error {
	active, err := loader.LoadBoolBit()
	if err != nil {
		return err
	}
	if active {
		return validateTransactionStateInit(loader)
	}

	frozen, err := loader.LoadBoolBit()
	if err != nil {
		return err
	}
	if frozen {
		return loader.SkipBits(256)
	}
	return nil
}

func validateTransactionStateInit(loader *cell.Slice) error {
	for _, bits := range [...]uint{5, 2} {
		hasValue, err := loader.LoadBoolBit()
		if err != nil {
			return err
		}
		if hasValue {
			if err = loader.SkipBits(bits); err != nil {
				return err
			}
		}
	}
	for range 3 {
		hasRef, err := loader.LoadBoolBit()
		if err != nil {
			return err
		}
		if hasRef {
			if _, err = loader.LoadRefCell(); err != nil {
				return err
			}
		}
	}
	return nil
}

func prepareAccountFromState(shard *tlb.ShardAccount, state *tlb.AccountState, addr *address.Address, storageCell, storageCellForStat *cell.Cell) (*PreparedAccount, error) {
	account := &PreparedAccount{shard: shard, state: state}
	runtime := &account.runtime
	if err := runtime.loadState(shard, state, addr, storageCell == nil); err != nil {
		return nil, err
	}
	if storageCell != nil {
		runtime.storageCell = storageCell
		runtime.storageCellForStat = storageCellForStat
	}
	return account, nil
}

// ShardAccount returns the shard account this state was prepared from
// (for results: the post-transaction shard account).
func (a *PreparedAccount) ShardAccount() *tlb.ShardAccount {
	if a == nil {
		return nil
	}
	return a.shard
}

// ShardAccountCell serializes the shard account into a cell.
func (a *PreparedAccount) ShardAccountCell() *cell.Cell {
	if a == nil || a.shard == nil {
		return nil
	}
	return buildTransactionShardAccountCell(a.shard.Account, a.shard.LastTransHash, a.shard.LastTransLT)
}

// State returns the parsed account state.
func (a *PreparedAccount) State() *tlb.AccountState {
	if a == nil {
		return nil
	}
	return a.state
}

// Address returns the resolved account address.
func (a *PreparedAccount) Address() *address.Address {
	if a == nil {
		return nil
	}
	return a.runtime.addr
}

const (
	minStorageBaseCells = 128
	maxStorageBaseCells = 4096
)

// HasStorageStat reports whether the account carries a storage stat. The state
// walks of its next transaction then stop at every cell the stat knows; without
// one they visit the whole resulting state.
func (a *PreparedAccount) HasStorageStat() bool {
	return a.runtime.storageStat != nil
}

// ComputeAccountStorageStat counts the state of account, gives it the resulting
// storage stat and returns the storage-stat dictionary. A state without
// referenced cells has neither, and the returned root is nil.
// For snapshots of 128 to 4096 cells it also keeps the computed counts for
// repeated execution. Call this before sharing account with concurrent readers.
func (b *BlockContext) ComputeAccountStorageStat(account *PreparedAccount) (*cell.Cell, error) {
	storage, err := transactionOldAccountStorageForConfig(&account.runtime, b.cfg)
	if err != nil {
		return nil, err
	}

	stat := newTransactionAccountStorageStat(transactionStorageUsedUint64(account.runtime.storageInfo.StorageUsed.CellsUsed))
	usage, err := stat.replaceStorage(storage)
	if err != nil {
		return nil, err
	}
	root, err := stat.materialize()
	if err != nil {
		return nil, err
	}

	account.runtime.storageStat = nil
	if root == nil {
		return nil, nil
	}

	if usage.cells < minStorageBaseCells || usage.cells > maxStorageBaseCells {
		// The dictionary answers the lookups instead: it is as fast for a small
		// state, and the counts of a large one are too much memory to keep.
		stat.entries = nil
		stat.complete = false
	}
	stat.commit()
	account.runtime.storageStat = stat
	return root, nil
}

func transactionBindAccountStorageStat(acc *transactionRuntimeAccount, root *cell.Cell, cfg *PreparedBlockchainConfig) error {
	dictHash := transactionStorageExtraDictHash(acc.storageInfo.StorageExtra)
	if dictHash == nil || transactionHashIsZero(dictHash) {
		return errors.New("account state does not authenticate the storage stat")
	}
	rootHash := root.HashKey()
	if !bytes.Equal(rootHash[:], dictHash) {
		return errors.New("account storage stat root hash does not match account storage extra")
	}

	storage, err := transactionOldAccountStorageForConfig(acc, cfg)
	if err != nil {
		return err
	}
	stat, err := transactionInitAccountStorageStat(root, storage, acc.storageInfo.StorageUsed)
	if err != nil {
		return err
	}
	acc.storageStat = stat
	return nil
}

func transactionOldAccountStorageForConfig(acc *transactionRuntimeAccount, cfg *PreparedBlockchainConfig) (*cell.Cell, error) {
	return transactionOldAccountStorageForStat(acc, cfg.globalVersion() >= 10)
}

// runtimeForExecution returns the runtime account view for one emulation. The
// hot path hands out a copy of the pre-parsed representation; the proof path
// re-reads the account through a fresh usage-traced root so that state loads
// are recorded in the proof.
func (a *PreparedAccount) runtimeForExecution(buildProof bool) (*transactionRuntimeAccount, *cell.MerkleProofBuilder, error) {
	if !buildProof {
		runtime := a.runtime
		return &runtime, nil, nil
	}

	if a.shard.Account == nil {
		return nil, nil, errors.New("shard account root is nil")
	}
	proof := cell.NewMerkleProofBuilder(a.shard.Account)

	var state tlb.AccountState
	err := parseTransactionAccountStateExact(&state, proof.Root())
	if err != nil {
		return nil, nil, err
	}
	runtime := new(transactionRuntimeAccount)
	if err = runtime.loadState(a.shard, &state, a.runtime.addr, true); err != nil {
		return nil, nil, err
	}
	if !state.IsValid {
		// account_none omits storage context retained by the reference account
		// between transactions in the same block. A traced reload must keep it.
		runtime.storageInfo.LastPaid = a.runtime.storageInfo.LastPaid
		runtime.storageInfo.DuePayment = a.runtime.storageInfo.DuePayment
	}
	// The serialized account_none state cannot carry this lane-local bound.
	runtime.storageLT = a.runtime.storageLT
	if a.runtime.storageStat != nil {
		if runtime.storageStat, err = a.runtime.storageStat.withRootsOf(runtime.storageCell); err != nil {
			return nil, nil, err
		}
	}
	return runtime, proof, nil
}

func (out *transactionRuntimeAccount) loadState(shard *tlb.ShardAccount, acc *tlb.AccountState, fallbackAddr *address.Address, buildStorageCell bool) error {
	*out = transactionRuntimeAccount{
		status:          tlb.AccountStatusNonExist,
		storageInfo:     tlb.StorageInfo{StorageExtra: tlb.StorageExtraNone{}},
		prevTxHash:      append([]byte(nil), shard.LastTransHash...),
		prevTxLT:        shard.LastTransLT,
		originalCell:    shard.Account,
		extraCurrencies: nil,
	}
	if err := out.setAddressIdentity(fallbackAddr); err != nil {
		return err
	}
	if !acc.IsValid {
		// A non-existing account holds nothing; an existing one overwrites this
		// below with its own balance, so only one of the two is ever allocated.
		out.balance = bigint.FromInt64(0)
		if out.addr == nil {
			return errors.New("account address is required for non-existing shard account")
		}
		out.forgetAddressRewrite()
		out.stateHash = append([]byte(nil), out.addr.Data()...)
		return nil
	}

	fallbackIdentity := out.addr
	out.nonCanonicalMyAddr = acc.Address != nil && acc.Address.Type() == address.StdAddress &&
		acc.Address.Workchain() == 127 && acc.Address.Anycast() != nil
	if err := out.setAddressIdentity(acc.Address); err != nil {
		return err
	}
	if fallbackIdentity != nil {
		if fallbackIdentity.Type() != address.StdAddress || out.addr.Type() != address.StdAddress ||
			fallbackIdentity.Workchain() != out.addr.Workchain() || fallbackIdentity.BitsLen() != 256 || out.addr.BitsLen() != 256 ||
			!bytes.Equal(fallbackIdentity.Data(), out.addr.Data()) {
			return errors.New("existing account address does not match requested account")
		}
	}
	out.status = acc.Status
	out.storageInfo = acc.StorageInfo
	if out.storageInfo.StorageExtra == nil {
		out.storageInfo.StorageExtra = tlb.StorageExtraNone{}
	}
	// Nano already hands back a private copy; Set on top of it copied twice.
	out.balance = acc.Balance.Nano()
	out.extraCurrencies = acc.ExtraCurrencies
	out.storageLT = acc.LastTransactionLT
	// Existing accounts require max(storage.last_trans_lt, 1) to be later than
	// the logical time stored by the shard account.
	if lt := max(out.storageLT, 1); lt <= out.prevTxLT {
		return fmt.Errorf("account storage last transaction lt %d is not after shard account lt %d", out.storageLT, out.prevTxLT)
	}
	out.stateHash = append([]byte(nil), acc.StateHash...)
	if out.status == tlb.AccountStatusUninit {
		out.forgetAddressRewrite()
		out.stateHash = append([]byte(nil), out.addr.Data()...)
	}
	if buildStorageCell {
		storageCell, err := buildTransactionAccountStorageCell(acc.Status, acc.LastTransactionLT, acc.Balance.NanoRef(), acc.ExtraCurrencies, acc.StateInit, acc.StateHash)
		if err != nil {
			return fmt.Errorf("failed to serialize original account storage: %w", err)
		}
		out.storageCell = storageCell
	}
	if acc.StateInit != nil {
		out.code = acc.StateInit.Code
		out.data = acc.StateInit.Data
		out.libraries = acc.StateInit.Lib
		out.stateDepth = transactionCloneUint64(acc.StateInit.Depth)
		out.tickTock = acc.StateInit.TickTock
	}
	return nil
}

func (a *transactionRuntimeAccount) setAddressIdentity(raw *address.Address) error {
	a.addrRaw = raw
	a.addrExact = raw
	a.addr = raw
	a.addrRewriteDepth = 0
	a.addrIdentityDerived = true
	if raw == nil {
		return nil
	}

	anycast := raw.Anycast()
	if anycast == nil {
		return nil
	}
	a.addrRewriteDepth = uint64(anycast.Depth())

	exact, err := transactionAccountIDAddr(raw)
	if err != nil {
		return err
	}
	a.addr = exact
	a.addrExact = exact
	return nil
}

// forgetAddressRewrite matches Account::forget_addr_rewrite_length: the
// effective shard key becomes the stored address and anycast metadata is lost.
func (a *transactionRuntimeAccount) forgetAddressRewrite() {
	a.addrRaw = a.addrExact
	a.addrRewriteDepth = 0
}

// applyPreV9OriginalBalance computes the RAWRESERVE mode&4 base used below
// global version 9: the balance the account held before the transaction minus
// the fees collected so far (the inbound forward fee and the storage fees).
// Going negative invalidates the value, which later fails the reserve action.
func (p *transactionPreparedPhases) applyPreV9OriginalBalance(acc *transactionRuntimeAccount, inFwdFee *big.Int) error {
	before, err := transactionCurrencyFromParts(acc.balance, acc.extraCurrencies)
	if err != nil {
		return err
	}

	if inFwdFee != nil {
		before.grams.Sub(before.grams, inFwdFee)
	}
	if p.storagePhase != nil {
		before.grams.Sub(before.grams, p.storagePhase.StorageFeesCollected.NanoRef())
	}
	p.originalBalance = before
	p.originalBalanceValid = before.grams.Sign() >= 0
	return nil
}

func transactionPrepareInitialPhases(acc *transactionRuntimeAccount, msg *tlb.Message, storageFee, importFee *big.Int, now uint32, cfg *PreparedBlockchainConfig, limits transactionStorageDueLimits, historicalMessageGas bool) (*transactionPreparedPhases, error) {
	globalVersion := cfg.globalVersion()
	extraCurrencies, err := transactionCloneExtraCurrencies(acc.extraCurrencies)
	if err != nil {
		return nil, err
	}
	prepared := &transactionPreparedPhases{
		balance:         bigint.Set(acc.balance),
		extraCurrencies: extraCurrencies,
		creditFirst:     true,
		status:          transactionInitialComputeStatus(acc.status),
		duePayment:      transactionCoinsClonePtr(acc.storageInfo.DuePayment),
		lastPaid:        acc.storageInfo.LastPaid,
	}

	credit := func(amount *big.Int, extra *cell.Dictionary) error {
		merged, err := transactionAddExtraCurrencies(prepared.extraCurrencies, extra)
		if err != nil {
			return err
		}
		prepared.extraCurrencies = merged
		prepared.balance.Add(prepared.balance, amount)
		prepared.creditPhase = &tlb.CreditPhase{
			Credit: tlb.CurrencyCollection{
				Coins:           tlb.FromNanoTON(amount),
				ExtraCurrencies: extra,
			},
		}
		return nil
	}

	// msgBalance is whatever the branch below decides: an internal message
	// carries one, anything else leaves the account with an empty one. Building
	// a zero balance up front only to replace it is an allocation per internal
	// message for nothing.
	switch msg.MsgType {
	case tlb.MsgTypeInternal:
		in := msg.AsInternal()
		prepared.creditFirst = !in.Bounce
		prepared.msgBalance, err = transactionCurrencyFromOwnedParts(bigint.Set(in.Amount.NanoRef()), in.ExtraCurrencies)
		if err != nil {
			return nil, err
		}
		if globalVersion < 12 {
			prepared.msgBalance.grams.Add(prepared.msgBalance.grams, in.IHRFee.NanoRef())
		}
		if cfg.isBlackHoleAccount(acc.addr) {
			prepared.blackholeBurned = bigint.Set(prepared.msgBalance.grams)
			prepared.msgBalance.grams.SetInt64(0)
		}
		if prepared.creditFirst {
			if err = credit(prepared.msgBalance.grams, in.ExtraCurrencies); err != nil {
				return nil, err
			}
			// Historical transactions retain the credited message amount even
			// when storage fees reduce the account balance below it.
			prepared.applyStoragePhase(acc, storageFee, now, globalVersion, limits, !historicalMessageGas)
		} else {
			prepared.applyStoragePhase(acc, storageFee, now, globalVersion, limits, false)
			if err = credit(prepared.msgBalance.grams, in.ExtraCurrencies); err != nil {
				return nil, err
			}
		}
	case tlb.MsgTypeExternalIn:
		prepared.msgBalance = transactionZeroCurrencyBalance()
		if importFee != nil && importFee.Sign() > 0 {
			prepared.balance.Sub(prepared.balance, importFee)
		}
		prepared.applyStoragePhase(acc, storageFee, now, globalVersion, limits, false)
	default:
		return nil, fmt.Errorf("unsupported input message type %s", msg.MsgType)
	}

	if globalVersion < 9 {
		if err = prepared.applyPreV9OriginalBalance(acc, importFee); err != nil {
			return nil, err
		}
	}
	return prepared, nil
}

func (p *transactionPreparedPhases) applyStoragePhase(acc *transactionRuntimeAccount, storageFee *big.Int, now uint32, globalVersion uint32, limits transactionStorageDueLimits, adjustMsgValue bool) {
	// collected and due are built only on the branches that produce them: a
	// nil collected reads back as zero through tlb.FromOwnedNanoTON, and
	// transactionCoinsPtr maps a nil due to the absent-coins it mapped a zero
	// to before. Both stay private values on every path.
	var collected, due *big.Int
	statusChange := tlb.AccStatusChange{Type: tlb.AccStatusChangeUnchanged}

	p.duePayment = transactionCoinsClonePtr(acc.storageInfo.DuePayment)
	p.lastPaid = now
	if storageFee != nil && storageFee.Sign() > 0 {
		if storageFee.Cmp(p.balance) <= 0 {
			collected = bigint.Set(storageFee)
			p.balance.Sub(p.balance, storageFee)
			if globalVersion >= 7 {
				p.duePayment = nil
			}
		} else {
			collected = bigint.Set(p.balance)
			due = bigint.New()
			due.Sub(storageFee, p.balance)
			p.balance.SetInt64(0)

			if !acc.isSpecial {
				switch p.status {
				case tlb.AccountStatusUninit, tlb.AccountStatusFrozen, tlb.AccountStatusNonExist:
					if due.Cmp(limits.deleteDue) > 0 && transactionExtraDictIsEmpty(p.extraCurrencies) {
						p.deleted = true
						p.destroyed = globalVersion >= 13
						p.status = tlb.AccountStatusNonExist
						statusChange.Type = tlb.AccStatusChangeDeleted
					}
				case tlb.AccountStatusActive:
					if due.Cmp(limits.freezeDue) > 0 {
						p.status = tlb.AccountStatusFrozen
						statusChange.Type = tlb.AccStatusChangeFrozen
					}
				}
				if globalVersion >= 4 {
					p.duePayment = transactionCoinsPtr(due)
				}
			}
		}
	}

	if adjustMsgValue && p.msgBalance.grams.Cmp(p.balance) > 0 {
		p.msgBalance.grams.Set(p.balance)
	}

	p.storagePhase = &tlb.StoragePhase{
		// collected was built by this function and is dead after this line;
		// nil means no fee was collected and reads back as zero.
		StorageFeesCollected: tlb.FromOwnedNanoTON(collected),
		StorageFeesDue:       transactionCoinsPtr(due),
		StatusChange:         statusChange,
	}
}

// builtTransactionAccount is the serialized post-transaction account state
// along with its parsed form and the pieces needed to prepare the follow-up
// account without re-parsing.
type builtTransactionAccount struct {
	cell  *cell.Cell
	state *tlb.AccountState
	// storageStat is the committed stat the next transaction starts from.
	storageStat *transactionAccountStorageStat
	// account_none omits these fields, but committing a transaction preserves
	// them in the in-memory account until the block ends.
	lastPaid           uint32
	duePayment         *tlb.Coins
	storageCell        *cell.Cell
	storageCellForStat *cell.Cell
}

func buildTransactionAccountCell(acc *transactionRuntimeAccount, status tlb.AccountStatus, balance *big.Int, extraCurrencies *cell.Dictionary, endLT uint64, lastPaid uint32, duePayment *tlb.Coins, code, data *cell.Cell, libs *cell.Dictionary, stateHash []byte, removeAnycast bool, cfg *PreparedBlockchainConfig, loaded vm.LoadedCells) (*builtTransactionAccount, error) {
	if status == tlb.AccountStatusNonExist {
		accountState := &tlb.AccountState{
			IsValid: false,
			AccountStorage: tlb.AccountStorage{
				Status:  tlb.AccountStatusNonExist,
				Balance: tlb.FromNanoTON(bigint.FromInt64(0)),
			},
		}
		// A deleted account keeps its stat until the block ends: the next
		// message may deploy the same state again, and the reference counts that
		// state against the stat it already has.
		storageStat := acc.storageStat
		if acc.pendingStorageStat != nil {
			storageStat = acc.pendingStorageStat
			storageStat.commit()
		}
		return &builtTransactionAccount{
			cell:        cell.BeginCell().MustStoreBoolBit(false).EndCell(),
			state:       accountState,
			storageStat: storageStat,
			lastPaid:    lastPaid,
			duePayment:  duePayment,
		}, nil
	}
	if acc.nonCanonicalMyAddr {
		return nil, errors.New("final account address is not canonical")
	}

	stateDepth := transactionFinalStateDepth(acc, cfg)

	stateInit := &tlb.StateInit{
		Depth:    stateDepth,
		TickTock: acc.tickTock,
		Code:     code,
		Data:     data,
		Lib:      libs,
	}

	accountStorage := tlb.AccountStorage{
		Status:            status,
		LastTransactionLT: endLT,
		Balance:           tlb.FromNanoTON(balance),
		ExtraCurrencies:   extraCurrencies,
	}
	switch status {
	case tlb.AccountStatusActive:
		accountStorage.StateInit = stateInit
	case tlb.AccountStatusFrozen:
		if len(stateHash) == 0 {
			stateInitCell, err := buildTransactionStateInitCell(stateInit)
			if err != nil {
				return nil, fmt.Errorf("failed to serialize frozen state init: %w", err)
			}
			stateHash = stateInitCell.Hash()
		}
		accountStorage.StateHash = append([]byte(nil), stateHash...)
	case tlb.AccountStatusUninit:
	default:
		return nil, fmt.Errorf("unsupported final account status %s", status)
	}

	accountAddr := acc.rawAddress()
	if removeAnycast {
		accountAddr = acc.exactAddress()
	}
	var storageBuilder cell.Builder
	err := storeTransactionAccountStorage(&storageBuilder, status, endLT, balance, extraCurrencies, accountStorage.StateInit, accountStorage.StateHash)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize account storage: %w", err)
	}
	storageCell := storageBuilder.EndCell()

	storageCellForStat := storageCell
	version := cfg.globalVersion()
	extraCurrencyV2 := version >= 10
	if version >= 18 && acc.isSpecial {
		// Governance accounts record zero usage and have no stat root to carry.
		storageCellForStat = nil
	} else if extraCurrencyV2 && extraCurrencies != nil && extraCurrencies.AsCell() != nil {
		// The stat form differs from storageCell only when an extra-currency
		// dict is actually stored: with no dict both serializations store the
		// same maybe-bit 0, so storageCell is reused as is.
		storageCellForStat, err = buildTransactionAccountStorageCell(status, endLT, balance, nil, accountStorage.StateInit, accountStorage.StateHash)
		if err != nil {
			return nil, err
		}
	}

	usage, storageExtraDictHash, nextStorageStat, err := transactionAccountStorageInfo(acc, storageCellForStat, cfg, loaded)
	if err != nil {
		return nil, err
	}

	storageExtra := any(tlb.StorageExtraNone{})
	if storageExtraDictHash != nil {
		storageExtra = tlb.StorageExtraInfo{DictHash: storageExtraDictHash}
	}
	storageInfo := tlb.StorageInfo{
		StorageUsed: tlb.StorageUsed{
			CellsUsed: bigint.FromUint64(usage.cells),
			BitsUsed:  bigint.FromUint64(usage.bits),
		},
		StorageExtra: storageExtra,
		LastPaid:     lastPaid,
		DuePayment:   duePayment,
	}

	accountState := &tlb.AccountState{
		IsValid:        true,
		Address:        accountAddr,
		StorageInfo:    storageInfo,
		AccountStorage: accountStorage,
	}

	accountCell, err := buildTransactionAccountStateCell(accountAddr, storageInfo.StorageUsed, storageExtraDictHash, lastPaid, duePayment, &storageBuilder)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize account state: %w", err)
	}
	if extraCurrencies != nil {
		// compute_state validates the final Account with 1024 cells. Its root
		// costs one; only balance dictionary nodes are typed references here.
		// StateInit code/data/libraries remain opaque ^Cell fields.
		if err := transactionSpendCellBudget(extraCurrencies.AsCell(), 1023); err != nil {
			return nil, fmt.Errorf("invalid final account extra currencies: %w", err)
		}
	}

	built := &builtTransactionAccount{
		cell:        accountCell,
		state:       accountState,
		storageStat: nextStorageStat,
		storageCell: storageCell,
	}
	if extraCurrencyV2 {
		// Thread the extra-currency-free storage forward so the next
		// transaction of this account gets it without another probe/rebuild.
		built.storageCellForStat = storageCellForStat
	}
	return built, nil
}

func transactionAccountIDAddr(addr *address.Address) (*address.Address, error) {
	if addr == nil || addr.Anycast() == nil {
		return addr, nil
	}

	data, err := transactionRewrittenAccountAddressData(addr)
	if err != nil {
		return nil, err
	}

	out := addr.Copy()
	copy(out.Data(), data)
	out.SetAnycast(nil)
	return out, nil
}

// transactionAccountStorageInfo returns the usage of the new account state, the
// storage dictionary hash the account stores for it, if any, and the stat its
// next transaction starts from.
func transactionAccountStorageInfo(acc *transactionRuntimeAccount, storageCellForStat *cell.Cell, cfg *PreparedBlockchainConfig, loaded vm.LoadedCells) (transactionUsage, []byte, *transactionAccountStorageStat, error) {
	if storageCellForStat == nil {
		return transactionUsage{}, nil, nil, nil
	}

	version := cfg.globalVersion()
	storeStorageDictHash := version >= 11 && !transactionIsMasterchain(acc.addr)

	oldStorageForStat, err := transactionOldAccountStorageForStat(acc, version >= 10)
	if err != nil {
		return transactionUsage{}, nil, nil, err
	}
	oldDictHash := transactionStorageExtraDictHash(acc.storageInfo.StorageExtra)
	oldCells := transactionStorageUsedUint64(acc.storageInfo.StorageUsed.CellsUsed)
	recomputeStorage := oldCells == 0
	if !recomputeStorage {
		unchanged, err := transactionAccountStorageRefsUnchanged(oldStorageForStat, storageCellForStat)
		if err != nil {
			return transactionUsage{}, nil, nil, err
		}
		recomputeStorage = !unchanged
	}

	needMissingDict := storeStorageDictHash && oldDictHash == nil && oldCells > 25
	if !recomputeStorage && !needMissingDict {
		usage, err := transactionAccountStorageUsageWithSameRefs(acc.storageInfo.StorageUsed, oldStorageForStat, storageCellForStat)
		if err != nil {
			return transactionUsage{}, nil, nil, err
		}
		if !storeStorageDictHash {
			oldDictHash = nil
		}
		return usage, oldDictHash, acc.storageStat, nil
	}

	dictThreshold := transactionGetSizeLimits(cfg).accStateCellsForStorageDict
	stat := acc.pendingStorageStat
	if stat == nil && acc.storageStat != nil {
		stat = acc.storageStat.child(acc.onStorageStatLoad)
		// A skipped compute phase loaded nothing, but the hint still looks the
		// roots up.
		if err = stat.addHint(loaded); err != nil {
			return transactionUsage{}, nil, nil, err
		}
	}
	if stat == nil {
		// Measure first and keep a stat only for a state that may store its
		// dictionary. A smaller one is counted again by the next transaction,
		// which is cheaper than carrying its counts and loads the same cells:
		// everything in it was loaded by the transaction that stored it.
		usage, reachesThreshold, err := transactionCountAccountStorageUsage(storageCellForStat, dictThreshold)
		if err != nil {
			return transactionUsage{}, nil, nil, err
		}
		if !reachesThreshold {
			return usage, nil, nil, nil
		}
		stat = newTransactionAccountStorageStat(oldCells)
	}

	usage, err := stat.replaceStorage(storageCellForStat)
	if err != nil {
		return transactionUsage{}, nil, nil, err
	}
	var dictHash []byte
	if storeStorageDictHash && usage.cells >= dictThreshold {
		root, err := stat.materialize()
		if err != nil {
			return transactionUsage{}, nil, nil, err
		}
		dictHash = transactionAccountStorageStatRootHash(root)
	}
	stat.commit()
	return usage, dictHash, stat, nil
}

func transactionOldAccountStorageForStat(acc *transactionRuntimeAccount, extraCurrencyV2 bool) (*cell.Cell, error) {
	if acc == nil || acc.storageCell == nil {
		return nil, nil
	}
	if !extraCurrencyV2 {
		return acc.storageCell, nil
	}
	if acc.storageCellForStat != nil {
		return acc.storageCellForStat, nil
	}

	// acc.storageCell is always this emulator's own canonical serialization
	// (loadState or the previous transaction), so
	// probe the account_storage layout with raw bit reads: last_trans_lt
	// (64 bits), Grams (4-bit byte length + bytes), then the extra-currency
	// dict maybe-bit. Bit 0 means the cell already equals its serialization
	// without extra currencies, no rebuild needed.
	var sl cell.Slice
	if err := acc.storageCell.BeginParseIntoWithoutTrace(&sl); err != nil {
		return nil, fmt.Errorf("failed to probe old account storage for stats: %w", err)
	}
	if err := sl.SkipBits(64); err != nil {
		return nil, fmt.Errorf("failed to probe old account storage for stats: %w", err)
	}
	gramsLen, err := sl.LoadUInt(4)
	if err != nil {
		return nil, fmt.Errorf("failed to probe old account storage for stats: %w", err)
	}
	if err = sl.SkipBits(uint(gramsLen) * 8); err != nil {
		return nil, fmt.Errorf("failed to probe old account storage for stats: %w", err)
	}
	hasExtraCurrencies, err := sl.LoadBoolBit()
	if err != nil {
		return nil, fmt.Errorf("failed to probe old account storage for stats: %w", err)
	}
	if !hasExtraCurrencies {
		return acc.storageCell, nil
	}

	var storage tlb.AccountStorage
	if err := tlb.Parse(&storage, acc.storageCell); err != nil {
		return nil, fmt.Errorf("failed to decode old account storage for stats: %w", err)
	}
	return transactionAccountStorageWithoutExtraCurrencies(storage)
}

func transactionAccountStorageWithoutExtraCurrencies(storage tlb.AccountStorage) (*cell.Cell, error) {
	storageCell, err := buildTransactionAccountStorageCell(storage.Status, storage.LastTransactionLT, storage.Balance.NanoRef(), nil, storage.StateInit, storage.StateHash)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize account storage without extra currencies: %w", err)
	}
	return storageCell, nil
}

func transactionStorageExtraDictHash(extra any) []byte {
	switch v := extra.(type) {
	case tlb.StorageExtraInfo:
		if len(v.DictHash) == 32 {
			return v.DictHash
		}
	}
	return nil
}

type transactionAccountStorageStatEntry struct {
	existsKnown         bool
	exists              bool
	refCountKnown       bool
	refCount            uint32
	refCountDiff        int64
	dictDiff            int64
	maxMerkleDepthKnown bool
	maxMerkleDepth      uint32
	hintGeneration      uint32
}

// transactionAccountStorageStat is block::AccountStorageStat of the reference
// node. An account owns one, and every transaction works on a child of it: what
// one transaction learned about the dictionary stays known to the next, and the
// dictionary itself is updated only when the account has to store its hash. Both
// decide which cells a proof of the account contains, so a stat that is dropped,
// or that asks the dictionary again, makes the two nodes reject each other.
//
// A committed stat is immutable. Speculative executions of one prepared account
// share it, and each of them changes only its own child.
type transactionAccountStorageStat struct {
	dict     *cell.Dictionary
	roots    [4]*cell.Cell
	rootsNum int
	// dirty says that some entries changed since dict was updated: dictDiff is
	// the difference. layersDirty says that some of them are in layers.
	dirty       bool
	layersDirty bool
	// complete says that the entries describe every cell of the state, so a
	// cell without one is absent and the dictionary is not asked for it.
	complete bool
	// entries belong to this child until commit makes them the last layer.
	entries map[cell.Hash]*transactionAccountStorageStatEntry
	// layers hold what the previous transactions know. A later layer replaces
	// the entries of an earlier one.
	layers         []map[cell.Hash]*transactionAccountStorageStatEntry
	spare          []transactionAccountStorageStatEntry
	totalCells     uint64
	totalBits      uint64
	hintGeneration uint32
	// onLoad observes the state cells the walks load.
	onLoad func(*cell.Cell)
}

// newTransactionAccountStorageStat returns the stat of an empty state. The first
// roots it receives are counted by a full walk.
func newTransactionAccountStorageStat(cellsHint uint64) *transactionAccountStorageStat {
	// Keep the common case contiguous, with an ordinary allocation for any spill.
	capacity := storageStatEntryCapacity(cellsHint)
	return &transactionAccountStorageStat{
		dict:     cell.NewDict(256),
		complete: true,
		entries:  make(map[cell.Hash]*transactionAccountStorageStatEntry, capacity),
		spare:    make([]transactionAccountStorageStatEntry, min(capacity, maxStorageBaseCells)),
	}
}

// transactionInitAccountStorageStat returns the committed stat of storageCell
// described by dictRoot. The caller guarantees that the dictionary belongs to
// this state: a wrong one makes replaceStorage skip or double-count subtrees and
// silently produces the wrong storage_used, i.e. the wrong storage fee.
func transactionInitAccountStorageStat(dictRoot, storageCell *cell.Cell, storageUsed tlb.StorageUsed) (*transactionAccountStorageStat, error) {
	totalCells := transactionStorageUsedUint64(storageUsed.CellsUsed)
	if totalCells > 0 {
		totalCells--
	}
	totalBits := transactionStorageUsedUint64(storageUsed.BitsUsed)
	var roots [4]*cell.Cell
	var rootsNum int
	if storageCell != nil {
		loadedStorage, storageRoots, storageRootsNum, err := transactionLoadAccountStorageRootRefs(storageCell)
		if err != nil {
			return nil, err
		}
		roots = storageRoots
		rootsNum = storageRootsNum
		rootBits := uint64(loadedStorage.BitsSize())
		if totalBits < rootBits {
			return nil, errors.New("account storage used bits is smaller than account storage root")
		}
		totalBits -= rootBits
	}

	return &transactionAccountStorageStat{
		dict:       dictRoot.AsDict(256),
		roots:      roots,
		rootsNum:   rootsNum,
		totalCells: totalCells,
		totalBits:  totalBits,
	}, nil
}

// child starts the stat of the next transaction of the account.
func (s *transactionAccountStorageStat) child(onLoad func(*cell.Cell)) *transactionAccountStorageStat {
	next := *s
	next.layersDirty = s.dirty
	// Only paths touched by the diff or the load hint get entries, even for an
	// account with many thousands of cells.
	next.entries = make(map[cell.Hash]*transactionAccountStorageStatEntry, min(storageStatEntryCapacity(s.totalCells), 48))
	next.onLoad = onLoad
	return &next
}

// commit makes the stat immutable: from here on the account owns it.
func (s *transactionAccountStorageStat) commit() {
	// Absorb the layers that are not much larger than this one. An account with
	// many transactions then keeps a logarithmic number of layers without
	// copying everything it knows for each of them.
	layers := s.layers
	for len(layers) > 0 && len(layers[len(layers)-1]) <= 2*len(s.entries) {
		for key, entry := range layers[len(layers)-1] {
			if s.entries[key] == nil {
				s.entries[key] = entry
			}
		}
		layers = layers[:len(layers)-1]
	}
	if len(s.entries) != 0 {
		// The clipped capacity keeps the append out of the array the parent
		// shares with its other children.
		layers = append(slices.Clip(layers), s.entries)
	}

	s.layers = layers
	s.entries = nil
	s.spare = nil
	s.hintGeneration = 0
	s.onLoad = nil
}

// withRootsOf returns the committed stat with its roots taken from storage, so
// that the walks starting there are recorded in the proof storage belongs to.
func (s *transactionAccountStorageStat) withRootsOf(storage *cell.Cell) (*transactionAccountStorageStat, error) {
	_, refs, refsNum, err := transactionLoadAccountStorageRootRefs(storage)
	if err != nil {
		return nil, err
	}

	next := *s
	for i := range next.rootsNum {
		for _, ref := range refs[:refsNum] {
			if ref.HashKey() == next.roots[i].HashKey() {
				next.roots[i] = ref
			}
		}
	}
	return &next, nil
}

// storageStatEntryHintCap bounds what a cell-count hint is allowed to
// preallocate. The hint is the account's own declared size, which this walk is
// in the middle of recomputing and has therefore not verified, so an
// implausible value must cost a little memory and nothing else. The ceiling is
// twice the default max_acc_state_cells, which covers every account a standard
// config admits; a larger one merely rehashes a few times, as it does today.
const storageStatEntryHintCap = 1 << 17

// storageStatEntryCapacity turns a cell-count hint into an entry map size.
//
// The walk keeps one entry per distinct cell of the state, so a map that
// starts empty grows through a dozen doublings on a large account, rehashing
// 32-byte keys every time. Sizing it upfront is most of what the walk costs:
// measured on a 4000-cell account it runs 38% faster and allocates 43% fewer
// bytes, and on 32000 cells 33% faster.
//
// The hint must be the real size rather than a generous guess. An oversized
// one allocates buckets that are never filled, wins nothing, and on a large
// account measured slower than no hint at all.
func storageStatEntryCapacity(cells uint64) int {
	if cells > storageStatEntryHintCap {
		cells = storageStatEntryHintCap
	}
	// the storage root itself and its immediate refs are outside the count
	return int(cells) + 8
}

// transactionCountAccountStorageUsage measures the account state the way a
// fresh transactionAccountStorageStat does, without keeping the counts.
//
// Only a state at or above accStateCellsForStorageDict stores its dictionary:
// below that the account records StorageExtraNone, so the counts of a small
// account that has no stat yet are written nowhere and are cheap to repeat.
// Real accounts sit far below the threshold — a wallet is a handful of cells —
// which makes that the common case rather than the exceptional one.
//
// The traversal is deliberately identical, including loading each cell through
// BeginParseInto rather than its untraced sibling: these loads are what a
// candidate's proof is built from, so measuring the state must touch exactly
// the cells the full computation touches or the proof changes.
// The walk stops as soon as the state is known to reach the threshold, because
// from there the stat has to be built anyway and the exact count comes from it.
// Bounding it that way bounds the set of visited hashes too, so it fits an array
// the walk carries on its stack and the measurement costs no allocation at all.
// A fixed-size table indexes these keys by hash prefix.
const transactionStorageCountInlineCap = 48

func transactionCountAccountStorageUsage(storageCell *cell.Cell, limit uint64) (transactionUsage, bool, error) {
	if limit > transactionStorageCountInlineCap {
		return transactionUsage{}, true, nil
	}

	counter := transactionStorageUsageCounter{limit: limit}
	if storageCell != nil {
		loadedStorage, roots, rootsNum, err := transactionLoadAccountStorageRootRefs(storageCell)
		if err != nil {
			return transactionUsage{}, false, err
		}
		for i := 0; i < rootsNum; i++ {
			if err = counter.add(roots[i]); err != nil {
				return transactionUsage{}, false, err
			}
			if counter.exceeded {
				return transactionUsage{}, true, nil
			}
		}
		storageCell = loadedStorage
	}

	usage := transactionUsage{cells: counter.cells, bits: counter.bits}
	if storageCell != nil {
		usage.cells++
		usage.bits += uint64(storageCell.BitsSize())
	}
	if usage.cells >= limit {
		return transactionUsage{}, true, nil
	}
	return usage, false, nil
}

type transactionStorageUsageCounter struct {
	seen     [transactionStorageCountInlineCap]cell.Hash
	slots    [64]uint8
	seenNum  int
	limit    uint64
	cells    uint64
	bits     uint64
	exceeded bool
}

func (c *transactionStorageUsageCounter) add(cl *cell.Cell) error {
	if cl == nil || c.exceeded {
		return nil
	}
	key := cl.HashKey()
	// A zero slot is empty. At most 48 of the 64 slots can be occupied.
	// Probe on collisions and compare the entire cell hash for equality.
	slot := key[0] & 63
	for c.slots[slot] != 0 {
		if c.seen[c.slots[slot]-1] == key {
			return nil
		}
		slot = (slot + 1) & 63
	}
	if c.seenNum == len(c.seen) {
		c.exceeded = true
		return nil
	}
	c.seen[c.seenNum] = key
	c.seenNum++
	c.slots[slot] = uint8(c.seenNum)

	var sl cell.Slice
	if err := cl.BeginParseInto(&sl); err != nil {
		return err
	}
	loaded := sl.BaseCell()
	// The walk this one stands in for loads every cell it counts
	// (AccountStorageStat::add_cell), so a proof boundary ends it the same way.
	if sl.IsSpecial() && transactionProofBoundary(sl.RawCell()) {
		return vmerr.Virtualization(1)
	}
	refsNum := sl.RefsNum()
	for i := 0; i < refsNum; i++ {
		ref, err := sl.LoadRefCell()
		if err != nil {
			return err
		}
		if err = c.add(ref); err != nil {
			return err
		}
		if c.exceeded {
			return nil
		}
	}
	c.cells++
	c.bits += uint64(loaded.BitsSize())
	if c.cells >= c.limit {
		c.exceeded = true
	}
	return nil
}

// replaceStorage moves the stat to the state in storageCell and returns its
// usage, which counts the storage root as well.
func (s *transactionAccountStorageStat) replaceStorage(storageCell *cell.Cell) (transactionUsage, error) {
	loadedStorage, newRoots, newRootsNum, err := transactionLoadAccountStorageRootRefs(storageCell)
	if err != nil {
		return transactionUsage{}, err
	}
	if err = s.replaceRoots(newRoots, newRootsNum, false); err != nil {
		return transactionUsage{}, err
	}

	usage := transactionUsage{cells: s.totalCells, bits: s.totalBits}
	if loadedStorage != nil {
		usage.cells++
		usage.bits += uint64(loadedStorage.BitsSize())
	}
	return usage, nil
}

// errTransactionStateMerkleDepth reports a new root nested deeper in Merkle
// cells than an account state may be. The stat it came from is unusable.
var errTransactionStateMerkleDepth = errors.New("account state Merkle depth exceeds the limit")

// replaceRoots applies the same hash-sorted root diff as the reference
// AccountStorageStat. Unchanged roots are deliberately never traversed.
func (s *transactionAccountStorageStat) replaceRoots(newRoots [4]*cell.Cell, newRootsNum int, checkMerkleDepth bool) error {
	if newRootsNum == 0 {
		// The state is dropped rather than walked: a proof needs none of it,
		// and nothing known about it applies to a state deployed later.
		*s = transactionAccountStorageStat{
			dict:           cell.NewDict(256),
			complete:       true,
			entries:        make(map[cell.Hash]*transactionAccountStorageStatEntry),
			hintGeneration: s.hintGeneration,
			onLoad:         s.onLoad,
		}
		return nil
	}

	toAdd, toAddNum, toDel, toDelNum := transactionAccountStorageRootDiff(s.roots, s.rootsNum, newRoots, newRootsNum)
	if toAddNum == 0 && toDelNum == 0 {
		return nil
	}
	for i := 0; i < toAddNum; i++ {
		depth, err := s.addCell(toAdd[i])
		if err != nil {
			return err
		}
		if checkMerkleDepth && depth > transactionMaxStateMerkleDepth {
			return errTransactionStateMerkleDepth
		}
	}
	for i := 0; i < toDelNum; i++ {
		if err := s.removeCell(toDel[i]); err != nil {
			return err
		}
	}
	s.roots = newRoots
	s.rootsNum = newRootsNum
	s.dirty = true

	// The new counts are settled here even if no dictionary is stored for this
	// state. The reference does the same, so a proof has to contain the lookups
	// this makes for the cells that were counted without one.
	for key, entry := range s.entries {
		if entry.refCountDiff == 0 {
			continue
		}
		if err := s.fetchEntry(key, entry); err != nil {
			return err
		}
		refCount := int64(entry.refCount) + entry.refCountDiff
		if refCount < 0 || refCount > math.MaxUint32 {
			return fmt.Errorf("invalid account storage stat refcount for cell %x", key)
		}
		if refCount != 0 && !entry.maxMerkleDepthKnown {
			return fmt.Errorf("unknown account storage stat Merkle depth for cell %x", key)
		}
		entry.exists = refCount != 0
		entry.refCount = uint32(refCount)
		entry.dictDiff += entry.refCountDiff
		entry.refCountDiff = 0
	}
	return nil
}

// addHint mirrors AccountStorageStat::add_hint. A VM-loaded zero-depth
// predecessor subtree is known to exist, so root replacement may reuse its
// descendants without looking up their reference counts in the stat dict.
// This read set is consensus-relevant for sparse collated proofs.
func (s *transactionAccountStorageStat) addHint(loaded vm.LoadedCells) error {
	s.hintGeneration++
	if s.hintGeneration == 0 {
		for _, entry := range s.entries {
			entry.hintGeneration = 0
		}
		s.hintGeneration = 1
	}
	generation := s.hintGeneration
	var visit func(*cell.Cell, bool) error
	visit = func(c *cell.Cell, root bool) error {
		key := c.HashKey()
		entry := s.entry(key)
		if entry.hintGeneration == generation {
			return nil
		}
		entry.hintGeneration = generation

		entry.existsKnown = true
		entry.exists = true
		if root {
			if err := s.fetchEntry(key, entry); err != nil {
				return err
			}
			if entry.maxMerkleDepthKnown && entry.maxMerkleDepth != 0 {
				return nil
			}
		}
		entry.maxMerkleDepthKnown = true
		entry.maxMerkleDepth = 0
		if !loaded.Contains(key) {
			return nil
		}

		var sl cell.Slice
		if err := c.BeginParseInto(&sl); err != nil {
			return err
		}
		for sl.RefsNum() > 0 {
			child, err := sl.LoadRefCell()
			if err != nil {
				return err
			}
			if err = visit(child, false); err != nil {
				return err
			}
		}
		return nil
	}

	for i := 0; i < s.rootsNum; i++ {
		if err := visit(s.roots[i], true); err != nil {
			return err
		}
	}
	return nil
}

func (s *transactionAccountStorageStat) addCell(c *cell.Cell) (uint32, error) {
	if c == nil {
		return 0, nil
	}

	key := c.HashKey()
	entry := s.entry(key)
	if !entry.existsKnown {
		if err := s.fetchEntry(key, entry); err != nil {
			return 0, err
		}
	}
	if entry.refCountDiff == math.MaxInt64 {
		return 0, errors.New("account storage cell refcount overflow")
	}
	entry.refCountDiff++
	if entry.exists || entry.refCountDiff > 1 {
		if !entry.maxMerkleDepthKnown {
			if err := s.fetchEntry(key, entry); err != nil {
				return 0, err
			}
		}
		return entry.maxMerkleDepth, nil
	}

	var sl cell.Slice
	if err := c.BeginParseInto(&sl); err != nil {
		return 0, err
	}
	loaded := sl.BaseCell()
	if s.onLoad != nil {
		s.onLoad(loaded)
	}
	// A cell the dictionary does not know is loaded to be counted
	// (load_cell_slice_special in AccountStorageStat::add_cell): a proof
	// boundary there is a virtualization error, not a leaf of the state.
	if sl.IsSpecial() && transactionProofBoundary(sl.RawCell()) {
		return 0, vmerr.Virtualization(1)
	}
	var refs [4]*cell.Cell
	refsNum := sl.RefsNum()
	for i := 0; i < refsNum; i++ {
		ref, err := sl.LoadRefCell()
		if err != nil {
			return 0, err
		}
		refs[i] = ref
	}

	var maxDepth uint32
	for i := 0; i < refsNum; i++ {
		depth, err := s.addCell(refs[i])
		if err != nil {
			return 0, err
		}
		if depth > maxDepth {
			maxDepth = depth
		}
	}
	switch loaded.GetType() {
	case cell.MerkleProofCellType, cell.MerkleUpdateCellType:
		maxDepth++
	}
	if maxDepth > 3 {
		maxDepth = 3
	}

	entry.maxMerkleDepth = maxDepth
	entry.maxMerkleDepthKnown = true
	s.totalCells++
	s.totalBits += uint64(loaded.BitsSize())
	return maxDepth, nil
}

func (s *transactionAccountStorageStat) removeCell(c *cell.Cell) error {
	key := c.HashKey()
	entry := s.entry(key)
	if !entry.existsKnown {
		if err := s.fetchEntry(key, entry); err != nil {
			return err
		}
	}
	if !entry.exists {
		return fmt.Errorf("account storage stat cannot remove absent cell %x", key)
	}
	entry.refCountDiff--
	if entry.refCountDiff < 0 && !entry.refCountKnown {
		if err := s.fetchEntry(key, entry); err != nil {
			return err
		}
	}
	if entry.refCountDiff >= 0 || int64(entry.refCount)+entry.refCountDiff != 0 {
		return nil
	}

	var sl cell.Slice
	if err := c.BeginParseInto(&sl); err != nil {
		return err
	}
	loaded := sl.BaseCell()
	if s.onLoad != nil {
		s.onLoad(loaded)
	}
	// AccountStorageStat::remove_cell loads the cell whose last reference
	// goes away the same way add_cell loads a new one.
	if sl.IsSpecial() && transactionProofBoundary(sl.RawCell()) {
		return vmerr.Virtualization(1)
	}
	var refs [4]*cell.Cell
	refsNum := sl.RefsNum()
	for i := 0; i < refsNum; i++ {
		ref, err := sl.LoadRefCell()
		if err != nil {
			return err
		}
		refs[i] = ref
	}

	for i := 0; i < refsNum; i++ {
		if err := s.removeCell(refs[i]); err != nil {
			return err
		}
	}
	if s.totalCells > 0 {
		s.totalCells--
	}
	bits := uint64(loaded.BitsSize())
	if s.totalBits >= bits {
		s.totalBits -= bits
	} else {
		s.totalBits = 0
	}
	return nil
}

func (s *transactionAccountStorageStat) entry(key cell.Hash) *transactionAccountStorageStatEntry {
	entry := s.entries[key]
	if entry != nil {
		return entry
	}

	if len(s.spare) != 0 {
		entry = &s.spare[0]
		s.spare = s.spare[1:]
	} else {
		entry = &transactionAccountStorageStatEntry{}
	}
	for i := len(s.layers) - 1; i >= 0; i-- {
		if known := s.layers[i][key]; known != nil {
			*entry = *known
			entry.hintGeneration = 0
			break
		}
	}
	s.entries[key] = entry
	return entry
}

func (s *transactionAccountStorageStat) fetchEntry(key cell.Hash, entry *transactionAccountStorageStatEntry) error {
	if entry.existsKnown && entry.refCountKnown && (!entry.exists || entry.maxMerkleDepthKnown) {
		return nil
	}
	if s.complete || s.dict.IsEmpty() {
		entry.existsKnown = true
		entry.exists = false
		entry.refCountKnown = true
		entry.refCount = 0
		return nil
	}

	value, err := s.dict.LoadValueByBytesKey(key[:])
	if errors.Is(err, cell.ErrNoSuchKeyInDict) {
		entry.existsKnown = true
		entry.exists = false
		entry.refCountKnown = true
		entry.refCount = 0
		return nil
	}
	if transactionDictProofBoundary(err) {
		return vmerr.Virtualization(1)
	}
	if err != nil {
		return fmt.Errorf("load account storage stat record %x: %w", key, err)
	}
	if value.BitsLeft() != 34 || value.RefsNum() != 0 {
		return fmt.Errorf("invalid account storage stat record for cell %x", key)
	}
	entry.refCount = uint32(value.MustLoadUInt(32))
	entry.maxMerkleDepth = uint32(value.MustLoadUInt(2))
	if entry.refCount == 0 {
		return fmt.Errorf("invalid zero account storage stat refcount for cell %x", key)
	}
	entry.existsKnown = true
	entry.exists = true
	entry.refCountKnown = true
	entry.maxMerkleDepthKnown = true
	return nil
}

// Both bulk builders copy their payloads. Nearly all leaves in a new
// storage stat are ordinary cells with a single incoming edge.
var ordinaryStorageRefs = func() [16]*cell.Builder {
	var values [16]*cell.Builder
	for i := range values {
		values[i] = cell.BeginCell().MustStoreUInt(uint64(i+1)<<2, 34)
	}
	return values
}()

func storageStatValue(refs, depth uint64) *cell.Builder {
	if depth == 0 && refs > 0 && refs <= uint64(len(ordinaryStorageRefs)) {
		return ordinaryStorageRefs[refs-1]
	}
	return cell.BeginCell().MustStoreUInt(refs, 32).MustStoreUInt(depth, 2)
}

// materialize brings the dictionary up to date and returns its root, which is
// nil for a state without referenced cells.
func (s *transactionAccountStorageStat) materialize() (*cell.Cell, error) {
	if !s.dirty {
		return s.dict.AsCell(), nil
	}

	if s.layersDirty {
		// Transactions that stored no dictionary hash left their changes for
		// the first one that does.
		for _, layer := range s.layers {
			for key, entry := range layer {
				if entry.dictDiff != 0 {
					s.entry(key)
				}
			}
		}
	}

	// The whole commit goes in as one batch, which is what the reference does
	// (AccountStorageStat::get_dict_root -> vm::Dictionary::multiset). Besides
	// walking the tree once instead of once per key, the batch decides the
	// shape of the Merkle proof this collation ships: a subtree the batch does
	// not descend into is carried over unread, so a validator replaying the
	// same batch needs exactly the cells we read. A key-at-a-time loop reads
	// more — a delete that empties a fork merges its sibling in even when a
	// later key of the same commit lands right back under it — and a proof cut
	// to a batch walk cannot serve that.
	fromScratch := s.dict.IsEmpty()
	changes := 0
	for _, entry := range s.entries {
		if entry.dictDiff != 0 {
			changes++
		}
	}
	keys := make([]cell.Hash, 0, changes)
	updates := make([]cell.DictBulkKV, 0, changes)
	for key, entry := range s.entries {
		if entry.dictDiff == 0 {
			continue
		}
		entry.dictDiff = 0
		if !entry.exists && fromScratch {
			continue
		}

		keys = append(keys, key)
		update := cell.DictBulkKV{Key: keys[len(keys)-1][:]}
		if entry.exists {
			update.Value = storageStatValue(uint64(entry.refCount), uint64(entry.maxMerkleDepth))
		}
		updates = append(updates, update)
	}

	// The committed parent shares its dictionary with other children, so the
	// update goes into a new one.
	var dict *cell.Dictionary
	if fromScratch {
		// With an empty dictionary every entry has to be inserted anyway, and
		// the bulk build finalizes (hashes) each tree node exactly once.
		var err error
		if dict, err = cell.NewDictFromItems(256, updates); err != nil {
			return nil, err
		}
	} else {
		dict = s.dict.Copy()
		if err := dict.Multiset(updates); err != nil {
			if transactionDictProofBoundary(err) {
				return nil, vmerr.Virtualization(1)
			}
			return nil, err
		}
	}
	s.dict = dict
	s.dirty = false
	s.layersDirty = false
	return dict.AsCell(), nil
}

func transactionAccountStorageStatRootHash(root *cell.Cell) []byte {
	if root == nil {
		return make([]byte, 32)
	}
	return root.Hash()
}

func transactionHashIsZero(hash []byte) bool {
	for _, b := range hash {
		if b != 0 {
			return false
		}
	}
	return len(hash) > 0
}

func transactionLoadAccountStorageRootRefs(storage *cell.Cell) (*cell.Cell, [4]*cell.Cell, int, error) {
	var refs [4]*cell.Cell
	if storage == nil {
		return nil, refs, 0, nil
	}

	var sl cell.Slice
	err := storage.BeginParseIntoWithoutTrace(&sl)
	if err != nil {
		return nil, refs, 0, err
	}

	loaded := sl.BaseCell()
	refsNum := sl.RefsNum()
	for i := 0; i < refsNum; i++ {
		refs[i], err = sl.LoadRefCell()
		if err != nil {
			return nil, refs, 0, err
		}
	}
	return loaded, refs, refsNum, nil
}

func transactionAccountStorageRootDiff(oldRoots [4]*cell.Cell, oldRootsNum int, newRoots [4]*cell.Cell, newRootsNum int) (toAdd [4]*cell.Cell, toAddNum int, toDel [4]*cell.Cell, toDelNum int) {
	oldSorted := transactionSortedAccountStorageRoots(oldRoots, oldRootsNum)
	newSorted := transactionSortedAccountStorageRoots(newRoots, newRootsNum)

	var oldIdx, newIdx int
	for oldIdx < oldRootsNum && newIdx < newRootsNum {
		cmp := bytes.Compare(oldSorted[oldIdx].hash[:], newSorted[newIdx].hash[:])
		switch {
		case cmp == 0:
			oldIdx++
			newIdx++
		case cmp < 0:
			toDel[toDelNum] = oldSorted[oldIdx].root
			toDelNum++
			oldIdx++
		default:
			toAdd[toAddNum] = newSorted[newIdx].root
			toAddNum++
			newIdx++
		}
	}
	for ; oldIdx < oldRootsNum; oldIdx++ {
		toDel[toDelNum] = oldSorted[oldIdx].root
		toDelNum++
	}
	for ; newIdx < newRootsNum; newIdx++ {
		toAdd[toAddNum] = newSorted[newIdx].root
		toAddNum++
	}
	return toAdd, toAddNum, toDel, toDelNum
}

type transactionAccountStorageRootHash struct {
	root *cell.Cell
	hash cell.Hash
}

func transactionSortedAccountStorageRoots(roots [4]*cell.Cell, rootsNum int) [4]transactionAccountStorageRootHash {
	var out [4]transactionAccountStorageRootHash
	if rootsNum == 0 {
		return out
	}

	for i := 0; i < rootsNum; i++ {
		root := roots[i]
		out[i] = transactionAccountStorageRootHash{
			root: root,
			hash: root.HashKey(),
		}
	}

	for i := 1; i < rootsNum; i++ {
		next := out[i]
		j := i - 1
		for ; j >= 0 && bytes.Compare(out[j].hash[:], next.hash[:]) > 0; j-- {
			out[j+1] = out[j]
		}
		out[j+1] = next
	}
	return out
}

func transactionAccountStorageRefsUnchanged(oldStorage, newStorage *cell.Cell) (bool, error) {
	_, oldRefs, oldRefsNum, err := transactionLoadAccountStorageRootRefs(oldStorage)
	if err != nil {
		return false, err
	}
	_, newRefs, newRefsNum, err := transactionLoadAccountStorageRootRefs(newStorage)
	if err != nil {
		return false, err
	}
	if oldStorage == nil || newStorage == nil || oldRefsNum != newRefsNum {
		return false, nil
	}
	for i := 0; i < oldRefsNum; i++ {
		if oldRefs[i].HashKey() != newRefs[i].HashKey() {
			return false, nil
		}
	}
	return true, nil
}

func transactionAccountStorageUsageWithSameRefs(old tlb.StorageUsed, oldStorage, newStorage *cell.Cell) (transactionUsage, error) {
	cells := transactionStorageUsedUint64(old.CellsUsed)
	bits := transactionStorageUsedUint64(old.BitsUsed)
	if oldStorage == nil || newStorage == nil {
		return transactionUsage{cells: cells, bits: bits}, nil
	}

	loadedOldStorage, err := transactionLoadedCell(oldStorage)
	if err != nil {
		return transactionUsage{}, err
	}
	loadedNewStorage, err := transactionLoadedCell(newStorage)
	if err != nil {
		return transactionUsage{}, err
	}

	oldRootBits := uint64(loadedOldStorage.BitsSize())
	newRootBits := uint64(loadedNewStorage.BitsSize())
	// AccountStorage::storage_used uses uint64 counters in the reference. Keep
	// both operations separate so a malformed underreported input wraps before
	// the new root size is added; serialization rejects it if it no longer fits
	// VarUInteger 7.
	bits -= oldRootBits
	bits += newRootBits
	return transactionUsage{cells: cells, bits: bits}, nil
}

func transactionStorageUsedUint64(v *big.Int) uint64 {
	if v == nil || v.Sign() <= 0 {
		return 0
	}
	if !v.IsUint64() {
		return ^uint64(0)
	}
	return v.Uint64()
}

func transactionCloneUint64(v *uint64) *uint64 {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

func transactionFinalStateDepth(acc *transactionRuntimeAccount, cfg *PreparedBlockchainConfig) *uint64 {
	if cfg.globalVersion() >= 10 {
		return transactionCloneUint64(acc.stateDepth)
	}

	depth := acc.rewriteDepth()
	if depth == 0 {
		return nil
	}
	return &depth
}

func transactionInitialComputeStatus(status tlb.AccountStatus) tlb.AccountStatus {
	if status == tlb.AccountStatusNonExist {
		return tlb.AccountStatusUninit
	}
	return status
}

func transactionFinalizeAccountStatus(status tlb.AccountStatus, deleted bool, balance *big.Int, extraCurrencies *cell.Dictionary, activated bool) tlb.AccountStatus {
	if deleted {
		if (balance == nil || balance.Sign() == 0) && transactionExtraDictIsEmpty(extraCurrencies) {
			return tlb.AccountStatusNonExist
		}
		return tlb.AccountStatusUninit
	}
	if status == tlb.AccountStatusUninit && !activated && (balance == nil || balance.Sign() == 0) && transactionExtraDictIsEmpty(extraCurrencies) {
		return tlb.AccountStatusNonExist
	}
	return status
}

func transactionNormalizeFrozenFinalState(acc *transactionRuntimeAccount, status tlb.AccountStatus, code, data *cell.Cell, libs *cell.Dictionary, stateHash []byte, cfg *PreparedBlockchainConfig) (tlb.AccountStatus, tlb.AccountStatus, []byte, error) {
	originalAddr := acc.rawAddress()
	if status != tlb.AccountStatusFrozen || originalAddr == nil {
		return status, status, stateHash, nil
	}
	addrData := originalAddr.Data()
	if len(addrData) != 32 {
		return status, status, stateHash, nil
	}

	if len(stateHash) == 0 {
		stateInit := &tlb.StateInit{
			Depth:    transactionFinalStateDepth(acc, cfg),
			TickTock: acc.tickTock,
			Code:     code,
			Data:     data,
			Lib:      libs,
		}
		stateCell, err := buildTransactionStateInitCell(stateInit)
		if err != nil {
			return status, status, nil, err
		}
		stateHash = stateCell.Hash()
	}
	if bytes.Equal(stateHash, addrData) {
		if cfg.globalVersion() >= 13 {
			return tlb.AccountStatusUninit, tlb.AccountStatusUninit, nil, nil
		}
		return status, tlb.AccountStatusUninit, nil, nil
	}
	return status, status, stateHash, nil
}

func transactionPrepareComputeAccount(acc *transactionRuntimeAccount, status tlb.AccountStatus, deleted bool, msg *tlb.Message, addressSuspended bool, cfg *PreparedBlockchainConfig, historicalExternalStateInit, historicalPublicLibraryDeploy bool) (*transactionRuntimeAccount, bool, *tlb.ComputeSkipReason, error) {
	stateInit := transactionMessageStateInit(msg)
	disableAnycast := cfg.globalVersion() >= 10
	removeAnycast := disableAnycast && acc.rawAddress().Anycast() != nil
	if deleted {
		return acc, false, &tlb.ComputeSkipReason{Type: transactionNoStateSkipReason(stateInit)}, nil
	}
	if status == tlb.AccountStatusActive {
		// Early transactions used an active account's inbound StateInit only
		// for libraries. Its hash was not checked against the account address.
		if stateInit != nil && msg.MsgType == tlb.MsgTypeExternalIn && !(historicalExternalStateInit && cfg.globalVersion() <= 4) {
			stateCell, err := tlb.ToCell(stateInit)
			if err != nil {
				return nil, false, nil, fmt.Errorf("failed to serialize inbound state init: %w", err)
			}
			stateHash := stateCell.HashKey()
			if !bytes.Equal(stateHash[:], acc.addr.Data()) {
				return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonBadState}, nil
			}
		}
		if stateInit != nil && stateInit.Lib != nil && !stateInit.Lib.IsEmpty() {
			next := *acc
			next.inMsgLibraries = stateInit.Lib
			next.removeAnycast = removeAnycast
			return &next, false, nil, nil
		}
		if removeAnycast {
			next := *acc
			next.removeAnycast = true
			return &next, false, nil, nil
		}
		return acc, false, nil, nil
	}
	if stateInit == nil {
		return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonNoState}, nil
	}

	stateCell, err := tlb.ToCell(stateInit)
	if err != nil {
		return nil, false, nil, fmt.Errorf("failed to serialize inbound state init: %w", err)
	}
	switch status {
	case tlb.AccountStatusUninit, tlb.AccountStatusNonExist:
		if addressSuspended {
			return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonSuspended}, nil
		}
		stateHash := stateCell.HashKey()
		if !transactionStateInitMatchesAddress(stateHash[:], acc.addr, stateInit.Depth) {
			return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonBadState}, nil
		}
		if msg.MsgType == tlb.MsgTypeExternalIn && cfg.globalVersion() < 8 && !bytes.Equal(stateHash[:], acc.addr.Data()) {
			return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonBadState}, nil
		}
	case tlb.AccountStatusFrozen:
		if acc.status != tlb.AccountStatusFrozen {
			return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonBadState}, nil
		}
		var stateDepth uint64
		if stateInit.Depth != nil {
			stateDepth = *stateInit.Depth
		}
		accountDepth := acc.rewriteDepth()
		if cfg.globalVersion() < 16 && stateDepth != accountDepth {
			return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonBadState}, nil
		}
		stateHash := stateCell.HashKey()
		if !bytes.Equal(stateHash[:], acc.stateHash) {
			return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonBadState}, nil
		}
		if msg.MsgType == tlb.MsgTypeExternalIn && cfg.globalVersion() < 8 && !bytes.Equal(stateHash[:], acc.addr.Data()) {
			return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonBadState}, nil
		}
	default:
		return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonNoState}, nil
	}
	if cfg.globalVersion() >= 15 && (status == tlb.AccountStatusUninit || status == tlb.AccountStatusNonExist) && stateInit.Lib != nil && !stateInit.Lib.IsEmpty() {
		return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonBadState}, nil
	}
	if status == tlb.AccountStatusUninit && transactionIsMasterchain(acc.addr) {
		publicLibraries, err := transactionPublicLibrariesCountChecked(stateInit.Lib)
		if err != nil {
			return nil, false, nil, fmt.Errorf("failed to validate message state libraries: %w", err)
		}
		// TON 7262a66 added this deployment ban without a global-version gate.
		// Historical replay can retain the prior rule, with normal limits below.
		if publicLibraries > 0 && (!historicalPublicLibraryDeploy || cfg.globalVersion() > 4) {
			return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonBadState}, nil
		}
	}
	exceedsLimits, err := transactionAccountStateExceedsLimits(acc, stateInit.Code, stateInit.Data, stateInit.Lib, cfg)
	if err != nil {
		return nil, false, nil, err
	}
	if exceedsLimits {
		return acc, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonBadState}, nil
	}
	if (status == tlb.AccountStatusUninit || status == tlb.AccountStatusNonExist) && disableAnycast && stateInit.Depth != nil && *stateInit.Depth > transactionGetSizeLimits(cfg).maxAccFixedPrefixLength {
		next := *acc
		next.removeAnycast = removeAnycast
		return &next, false, &tlb.ComputeSkipReason{Type: tlb.ComputeSkipReasonBadState}, nil
	}

	next := *acc
	next.removeAnycast = removeAnycast
	if !disableAnycast && (status == tlb.AccountStatusUninit || status == tlb.AccountStatusNonExist) && stateInit.Depth != nil && *stateInit.Depth > 0 {
		// check_in_msg_state_hash/recompute_tmp_addr uses the StateInit hash
		// as the original address and the account ID as its rewrite prefix.
		// This address is visible in c7 and outgoing messages during deployment,
		// while compute_state still serializes the original account address.
		next.addrVM = acc.addr.Copy()
		copy(next.addrVM.Data(), stateCell.Hash())
		next.addrVM.SetAnycast(address.NewAnycast(uint(*stateInit.Depth), acc.addr.Data()))
	}
	next.status = tlb.AccountStatusActive
	next.activated = true
	next.code = stateInit.Code
	next.data = stateInit.Data
	next.libraries = stateInit.Lib
	next.stateDepth = nil
	if cfg.globalVersion() >= 10 && stateInit.Depth != nil && *stateInit.Depth > 0 {
		next.stateDepth = transactionCloneUint64(stateInit.Depth)
	}
	next.tickTock = stateInit.TickTock
	next.stateHash = nil
	return &next, true, nil, nil
}

func transactionStateInitMatchesAddress(stateHash []byte, addr *address.Address, fixedPrefixLength *uint64) bool {
	if addr == nil || len(stateHash) != 32 {
		return false
	}
	addrData := addr.Data()
	if len(addrData) != 32 {
		return false
	}
	depth := 0
	if fixedPrefixLength != nil {
		if *fixedPrefixLength > 30 {
			return false
		}
		depth = int(*fixedPrefixLength)
	}
	for i := depth; i < 256; i++ {
		if transactionBit(stateHash, i) != transactionBit(addrData, i) {
			return false
		}
	}
	return true
}

func transactionBit(src []byte, idx int) byte {
	return (src[idx/8] >> (7 - uint(idx%8))) & 1
}

func transactionNoStateSkipReason(stateInit *tlb.StateInit) tlb.ComputeSkipReasonType {
	if stateInit != nil {
		return tlb.ComputeSkipReasonBadState
	}
	return tlb.ComputeSkipReasonNoState
}

func transactionMessageStateInit(msg *tlb.Message) *tlb.StateInit {
	if msg == nil {
		return nil
	}
	switch msg.MsgType {
	case tlb.MsgTypeInternal:
		return msg.AsInternal().StateInit
	case tlb.MsgTypeExternalIn:
		return msg.AsExternalIn().StateInit
	case tlb.MsgTypeExternalOut:
		return msg.AsExternalOut().StateInit
	default:
		return nil
	}
}

// transactionValidateMessageStateInitLibs is the StateInitWithLibs validation
// of a message: the library dictionary is walked node by node under its own
// budget of 1024 cells. A referenced StateInit is validated through its
// reference, which spends one of them on the StateInit root before the
// dictionary; an inline one is validated in place and leaves the dictionary
// all 1024. A valid dictionary of n entries has 2*n-1 nodes, so either way it
// holds at most 512 entries.
//
// The walk does not load a node once the budget is spent, so the layout
// decides which node of an oversized dictionary is the first one a proof may
// leave out: the 1024th under a referenced StateInit, the 1025th under an
// inline one.
func transactionValidateMessageStateInitLibs(msg *tlb.Message, stateInitInRef bool) error {
	state := transactionMessageStateInit(msg)
	if state == nil {
		return nil
	}

	budget := 1024
	if stateInitInRef {
		budget--
	}
	return transactionValidateStateInitLibraries(state.Lib, &budget)
}
