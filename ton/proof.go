package ton

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/tl"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
	"hash/crc32"
	"math/big"
	"reflect"
	"sort"
)

func init() {
	tl.Register(ValidatorSetHashable{}, "test0.validatorSet#901660ed")
	tl.Register(ValidatorItemHashable{}, "")
}

var ErrNoProof = fmt.Errorf("liteserver has no proof for this account in a given block, request newer block or disable proof checks")
var ErrNoAddrInProof = errors.New("no addr info in proof hashmap")

func CheckShardMcStateExtraProof(master *BlockIDExt, shardProof []*cell.Cell) (*tlb.McStateExtra, error) {
	shardState, err := CheckBlockShardStateProof(shardProof, master.RootHash)
	if err != nil {
		return nil, fmt.Errorf("check block proof failed: %w", err)
	}

	if shardState.McStateExtra == nil {
		return nil, fmt.Errorf("not a masterchain block")
	}

	var stateExtra tlb.McStateExtra
	if err = tlb.Parse(&stateExtra, shardState.McStateExtra); err != nil {
		return nil, fmt.Errorf("failed to load masterchain state extra: %w", err)
	}
	return &stateExtra, nil
}

func CheckShardInMasterProof(master *BlockIDExt, shardProof []*cell.Cell, workchain int32, shardRootHash []byte) error {
	return checkShardInMasterProof(master, shardProof, workchain, shardRootHash, nil)
}

func CheckShardInMasterProofForAccount(master *BlockIDExt, shardProof []*cell.Cell, shard *BlockIDExt, addr *address.Address) error {
	if shard == nil {
		return fmt.Errorf("shard block not passed")
	}
	if addr == nil {
		return fmt.Errorf("account address is nil")
	}
	if shard.Workchain != addr.Workchain() {
		return fmt.Errorf("shard workchain does not match account workchain")
	}
	if shard.Shard == 0 || len(shard.RootHash) != 32 || len(shard.FileHash) != 32 {
		return fmt.Errorf("invalid shard block id")
	}
	if !tlb.ShardID(uint64(shard.Shard)).ContainsAddress(addr) {
		return fmt.Errorf("account address is not in shard")
	}

	return checkShardInMasterProof(master, shardProof, shard.Workchain, shard.RootHash, shard)
}

func checkShardInMasterProof(master *BlockIDExt, shardProof []*cell.Cell, workchain int32, shardRootHash []byte, expected *BlockIDExt) error {
	stateExtra, err := CheckShardMcStateExtraProof(master, shardProof)
	if err != nil {
		return fmt.Errorf("failed to check proof for mc state extra: %w", err)
	}

	shards, err := LoadShardsFromHashes(stateExtra.ShardHashes, true)
	if err != nil {
		return fmt.Errorf("failed to load shard hashes: %w", err)
	}

	for _, shard := range shards {
		if shard.Workchain != workchain || !bytes.Equal(shard.RootHash, shardRootHash) {
			continue
		}
		if expected != nil {
			if shard.Shard != expected.Shard || shard.SeqNo != expected.SeqNo ||
				!bytes.Equal(shard.FileHash, expected.FileHash) {
				continue
			}
		}
		return nil
	}
	return fmt.Errorf("required shard hash not found in proof")
}

func CheckBlockShardStateProof(proof []*cell.Cell, blockRootHash []byte) (*tlb.ShardStateUnsplit, error) {
	if len(proof) != 2 {
		return nil, fmt.Errorf("should have 2 roots")
	}

	block, err := CheckBlockProof(proof[0], blockRootHash)
	if err != nil {
		return nil, fmt.Errorf("incorrect block proof: %w", err)
	}

	// Both state update formats commit to the new state hash in their header;
	// only the header knows where. A compact update additionally has to carry
	// its right MerkleProof child in the block proof. The block was parsed from
	// the raw proof body, so the update is viewed at the block's own level
	// first: what the proof pruned below it must not count as its level.
	upd, err := cell.UnpackMerkleUpdateHeader(block.StateUpdate.Virtualize(0))
	if err != nil {
		return nil, fmt.Errorf("failed to load state update header: %w", err)
	}

	shardStateProofData, err := cell.UnwrapProof(proof[1], upd.NewHash[:])
	if err != nil {
		return nil, fmt.Errorf("incorrect shard state proof: %w", err)
	}

	var shardState tlb.ShardStateUnsplit
	loader, err := shardStateProofData.BeginParse()
	if err != nil {
		return nil, fmt.Errorf("failed to load ShardStateUnsplit proof: %w", err)
	}
	if err = tlb.LoadFromCellAsProof(&shardState, loader, false); err != nil {
		return nil, fmt.Errorf("failed to parse ShardStateUnsplit: %w", err)
	}

	return &shardState, nil
}

func CheckBlockProof(proof *cell.Cell, blockRootHash []byte) (*tlb.Block, error) {
	blockProof, err := cell.UnwrapProof(proof, blockRootHash)
	if err != nil {
		return nil, fmt.Errorf("block proof check failed: %w", err)
	}

	var block tlb.Block
	loader, err := blockProof.BeginParse()
	if err != nil {
		return nil, fmt.Errorf("failed to load Block proof: %w", err)
	}
	if err := tlb.LoadFromCellAsProof(&block, loader, false); err != nil {
		return nil, fmt.Errorf("failed to parse Block: %w", err)
	}

	return &block, nil
}

func CheckAccountStateProof(addr *address.Address, block *BlockIDExt, stateProof []*cell.Cell, shardProof []*cell.Cell, shardHash []byte, skipBlockCheck bool) (*tlb.ShardAccount, *tlb.DepthBalanceInfo, error) {
	return checkAccountStateProof(addr, block, stateProof, shardProof, nil, shardHash, skipBlockCheck)
}

func CheckAccountStateProofForShard(addr *address.Address, block *BlockIDExt, stateProof []*cell.Cell, shardProof []*cell.Cell, shard *BlockIDExt, skipBlockCheck bool) (*tlb.ShardAccount, *tlb.DepthBalanceInfo, error) {
	return checkAccountStateProof(addr, block, stateProof, shardProof, shard, nil, skipBlockCheck)
}

func checkAccountStateProof(addr *address.Address, block *BlockIDExt, stateProof []*cell.Cell, shardProof []*cell.Cell, shard *BlockIDExt, shardHash []byte, skipBlockCheck bool) (*tlb.ShardAccount, *tlb.DepthBalanceInfo, error) {
	if len(stateProof) != 2 {
		return nil, nil, fmt.Errorf("proof should have 2 roots")
	}

	var shardState *tlb.ShardStateUnsplit

	if !skipBlockCheck {
		blockHash := block.RootHash
		// we need shard proof only for not masterchain
		if shard != nil && block.Workchain == address.MasterchainID {
			if err := CheckShardInMasterProofForAccount(block, shardProof, shard, addr); err != nil {
				return nil, nil, fmt.Errorf("shard proof is incorrect: %w", err)
			}
			blockHash = shard.RootHash
		} else if len(shardHash) > 0 && block.Workchain == address.MasterchainID {
			if err := CheckShardInMasterProof(block, shardProof, addr.Workchain(), shardHash); err != nil {
				return nil, nil, fmt.Errorf("shard proof is incorrect: %w", err)
			}
			blockHash = shardHash
		}

		var err error
		shardState, err = CheckBlockShardStateProof(stateProof, blockHash)
		if err != nil {
			return nil, nil, fmt.Errorf("incorrect block proof: %w", err)
		}
	} else {
		stateProofLoader, err := stateProof[1].BeginParse()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to load shard state proof: %w", err)
		}
		shardStateProofData, err := stateProofLoader.LoadRef()
		if err != nil {
			return nil, nil, fmt.Errorf("shard state proof should have ref: %w", err)
		}

		var state tlb.ShardStateUnsplit
		if err = tlb.LoadFromCellAsProof(&state, shardStateProofData, false); err != nil {
			return nil, nil, fmt.Errorf("failed to parse ShardStateUnsplit: %w", err)
		}
		shardState = &state
	}

	if shardState.Accounts.ShardAccounts == nil {
		return nil, nil, errors.New("no shard accounts in proof")
	}

	var value, extra cell.Slice
	err := shardState.Accounts.ShardAccounts.LoadValueExtraByBytesKeyInto(addr.Data(), &value, &extra)
	if err != nil {
		if errors.Is(err, cell.ErrNoSuchKeyInDict) {
			return nil, nil, ErrNoAddrInProof
		}

		// A pruned or malformed lookup does not prove that the account is absent.
		return nil, nil, fmt.Errorf("failed to load account from proof: %w", err)
	}

	var balanceInfo tlb.DepthBalanceInfo
	err = tlb.LoadFromCell(&balanceInfo, &extra)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load DepthBalanceInfo: %w", err)
	}

	var accInfo tlb.ShardAccount
	err = tlb.LoadFromCell(&accInfo, &value)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to load ShardAccount: %w", err)
	}

	return &accInfo, &balanceInfo, nil
}

func CheckTransactionProof(txHash []byte, txLT uint64, txAccount []byte, shardAccounts *tlb.ShardAccountBlocks) error {
	if shardAccounts.Accounts.GetKeySize() != 256 {
		return fmt.Errorf("no tx account in proof")
	}

	var accProofSlice, accExtra cell.Slice
	err := shardAccounts.Accounts.LoadValueExtraByBytesKeyInto(txAccount, &accProofSlice, &accExtra)
	if err != nil {
		return fmt.Errorf("no tx account in proof")
	}

	err = tlb.LoadFromCellAsProof(new(tlb.CurrencyCollection), &accExtra)
	if err != nil {
		return fmt.Errorf("failed to load account CurrencyCollection proof cell: %w", err)
	}

	var accBlock tlb.AccountBlock
	err = tlb.LoadFromCellAsProof(&accBlock, &accProofSlice)
	if err != nil {
		return fmt.Errorf("failed to load account from proof cell: %w", err)
	}

	var accTxSlice, accTxExtra cell.Slice
	err = accBlock.Transactions.LoadValueExtraByUintKeyInto(txLT, &accTxSlice, &accTxExtra)
	if err != nil {
		return fmt.Errorf("no tx in account block proof")
	}

	err = tlb.LoadFromCellAsProof(new(tlb.CurrencyCollection), &accTxExtra)
	if err != nil {
		return fmt.Errorf("failed to load tx CurrencyCollection proof cell: %w", err)
	}

	txAccProof, err := accTxSlice.LoadRef()
	if err != nil {
		return fmt.Errorf("failed to load ref of acc tx proof cell: %w", err)
	}

	txAccHash := txAccProof.MustToCell().HashKey(0)
	if !bytes.Equal(txHash, txAccHash[:]) {
		return fmt.Errorf("incorrect tx hash in proof")
	}

	return nil
}

func CheckBackwardBlockProof(from, to *BlockIDExt, toKey bool, stateProof, destProof, proof *cell.Cell) error {
	if from.Workchain != address.MasterchainID || to.Workchain != address.MasterchainID {
		return fmt.Errorf("both blocks should be from masterchain")
	}

	if from.SeqNo <= to.SeqNo {
		return fmt.Errorf("to seqno should be < from seqno")
	}

	toBlock, err := CheckBlockProof(destProof, to.RootHash)
	if err != nil {
		return fmt.Errorf("failed to check target block proof: %w", err)
	}

	if toBlock.BlockInfo.KeyBlock != toKey {
		return fmt.Errorf("target block type not matches requested")
	}

	stateExtra, err := CheckShardMcStateExtraProof(from, []*cell.Cell{proof, stateProof})
	if err != nil {
		return fmt.Errorf("failed to check proof for mc state extra: %w", err)
	}

	var info tlb.McStateExtraBlockInfo
	loader, err := stateExtra.Info.BeginParse()
	if err != nil {
		return fmt.Errorf("failed to load tx CurrencyCollection proof cell: %w", err)
	}
	err = tlb.LoadFromCellAsProof(&info, loader)
	if err != nil {
		return fmt.Errorf("failed to load tx CurrencyCollection proof cell: %w", err)
	}

	slc, extra, err := info.PrevBlocks.LoadValueExtraByIntKey(big.NewInt(int64(to.SeqNo)))
	if err != nil {
		return fmt.Errorf("target block not found in state proof")
	}

	err = tlb.LoadFromCellAsProof(new(tlb.KeyMaxLt), extra)
	if err != nil {
		return fmt.Errorf("failed to load block KeyMaxLt proof cell: %w", err)
	}

	var blk tlb.KeyExtBlkRef
	err = tlb.LoadFromCellAsProof(&blk, slc)
	if err != nil {
		return fmt.Errorf("failed to load block KeyExtBlkRef proof cell: %w", err)
	}

	if blk.IsKey != toKey {
		return fmt.Errorf("target block type in proof not matches requested")
	}

	if !bytes.Equal(blk.BlkRef.RootHash, to.RootHash) {
		return fmt.Errorf("incorrect target block hash in proof")
	}
	return nil
}

func CheckForwardBlockProof(from, to *BlockIDExt, toKey bool, configProof, destProof *cell.Cell, sigSet any) error {
	if from.Workchain != address.MasterchainID || to.Workchain != address.MasterchainID {
		return fmt.Errorf("both blocks should be from masterchain")
	}

	if from.SeqNo >= to.SeqNo {
		return fmt.Errorf("to seqno should be > from seqno")
	}

	toBlock, err := CheckBlockProof(destProof, to.RootHash)
	if err != nil {
		return fmt.Errorf("failed to check target block proof: %w", err)
	}

	if toBlock.BlockInfo.KeyBlock != toKey {
		return fmt.Errorf("target block type not matches requested")
	}

	if toBlock.BlockInfo.SeqNo <= from.SeqNo {
		return fmt.Errorf("invalid target block seqno")
	}

	fromBlock, err := CheckBlockProof(configProof, from.RootHash)
	if err != nil {
		return fmt.Errorf("failed to check source block proof: %w", err)
	}

	if fromBlock.Extra == nil || fromBlock.Extra.Custom == nil {
		return fmt.Errorf("source block proof is lack of info")
	}

	catchainCfgVal, err := fromBlock.Extra.Custom.ConfigParams.Config.Params.LoadValueByIntKey(big.NewInt(28))
	if err != nil {
		return fmt.Errorf("not all required configs are in proof")
	}
	blockValidatorsVal, err := fromBlock.Extra.Custom.ConfigParams.Config.Params.LoadValueByIntKey(big.NewInt(34))
	if err != nil {
		return fmt.Errorf("not all required configs are in proof")
	}
	catchainCfgCell, err := catchainCfgVal.ToCell()
	if err != nil {
		return fmt.Errorf("failed to load catchain config: %w", err)
	}
	blockValidatorsCell, err := blockValidatorsVal.ToCell()
	if err != nil {
		return fmt.Errorf("failed to load validator config: %w", err)
	}
	if catchainCfgCell, err = catchainCfgCell.PeekRef(0); err != nil {
		return fmt.Errorf("no ref in catchain cell")
	}
	if blockValidatorsCell, err = blockValidatorsCell.PeekRef(0); err != nil {
		return fmt.Errorf("no ref in validators cell")
	}

	var catchainCfg tlb.CatchainConfig
	if err = tlb.Parse(&catchainCfg, catchainCfgCell); err != nil {
		return fmt.Errorf("failed to parse catchain config: %w", err)
	}

	var blockValidators tlb.ValidatorSetAny
	if err = tlb.Parse(&blockValidators, blockValidatorsCell); err != nil {
		return fmt.Errorf("failed to parse validators config: %w", err)
	}

	validators, err := GetMainValidators(to, catchainCfg, blockValidators, toBlock.BlockInfo.GenCatchainSeqno)
	if err != nil {
		return fmt.Errorf("failed to verify and get main block validators: %w", err)
	}

	var valSetHash uint32
	var valSetSeqno uint32
	var signatures []Signature
	var simplexSet *SignatureSetSimplex
	switch t := sigSet.(type) {
	case SignatureSet:
		valSetSeqno = uint32(t.CatchainSeqno)
		valSetHash = uint32(t.ValidatorSetHash)
		signatures = t.Signatures
	case SignatureSetOrdinary:
		valSetSeqno = uint32(t.CatchainSeqno)
		valSetHash = uint32(t.ValidatorSetHash)
		signatures = t.Signatures
	case SignatureSetSimplex:
		valSetSeqno = uint32(t.CCSeqno)
		valSetHash = uint32(t.ValidatorSetHash)
		signatures = t.Signatures
		simplexSet = &t
	default:
		return fmt.Errorf("unsupported signature set type %T", sigSet)
	}

	if toBlock.BlockInfo.GenValidatorListHashShort != valSetHash {
		return fmt.Errorf("incorrect validator set hash")
	}

	if toBlock.BlockInfo.GenCatchainSeqno != valSetSeqno {
		return fmt.Errorf("incorrect catchain seqno")
	}

	if simplexSet != nil {
		err = CheckBlockSignaturesSimplex(to, valSetSeqno, valSetHash, simplexSet.SessionID, simplexSet.Slot, simplexSet.Candidate, signatures, validators)
	} else {
		err = CheckBlockSignatures(to, valSetSeqno, valSetHash, signatures, validators)
	}
	if err != nil {
		return fmt.Errorf("failed to check validators signatures: %w", err)
	}

	return nil
}

func GetMainValidators(block *BlockIDExt, catConfig tlb.CatchainConfig, validatorConfig tlb.ValidatorSetAny, ccSeqno uint32) ([]*tlb.ValidatorAddr, error) {
	if block.Workchain != address.MasterchainID {
		return nil, fmt.Errorf("only masterchain blocks currently supported")
	}

	var shuffle = false
	var validatorsNum int
	var validatorsListDict *cell.Dictionary

	switch t := catConfig.Config.(type) {
	case tlb.CatchainConfigV1:
	case tlb.CatchainConfigV2:
		shuffle = t.ShuffleMcValidators
	default:
		return nil, fmt.Errorf("unknown validator set type")
	}

	var definedWeight *uint64
	switch t := validatorConfig.Validators.(type) {
	case tlb.ValidatorSet:
		validatorsNum = int(t.Main)
		validatorsListDict = t.List
	case tlb.ValidatorSetExt:
		definedWeight = &t.TotalWeight
		validatorsNum = int(t.Main)
		validatorsListDict = t.List
	default:
		return nil, fmt.Errorf("unknown validator set type")
	}

	// Main is supplied by the configuration, so bound the initial capacity.
	validators := make([]*tlb.ValidatorAddr, 0, min(validatorsNum, 256))
	keyBits := validatorsListDict.GetKeySize()
	var input cell.Slice
	var totalWeight uint64
	var seen bool
	var entryErr error
	err := validatorsListDict.ForEachRaw(func(_ []byte, value cell.Slice) error {
		// Finish the traversal so a broken branch still takes precedence.
		if entryErr != nil {
			return nil
		}

		// Unsigned dictionary order is validator index order. Only the
		// first Main entries take part in the shuffle, but every weight counts.
		input = value
		var weight uint64
		if len(validators) < validatorsNum {
			val := new(tlb.ValidatorAddr)
			entryErr = tlb.LoadFromCell(val, &input)
			if entryErr == nil {
				weight = val.Weight
				validators = append(validators, val)
			}
		} else {
			weight, entryErr = tlb.LoadValidatorAddrWeight(&input)
		}
		if entryErr != nil {
			entryErr = fmt.Errorf("failed to parse validator addr: %w", entryErr)
			return nil
		}
		if keyBits < 16 {
			entryErr = fmt.Errorf("failed to parse validator key: %w", cell.ErrNotEnoughData(int(keyBits), 16))
			return nil
		}

		seen = true
		totalWeight += weight
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to load validators list dict: %w", err)
	}
	if entryErr != nil {
		return nil, entryErr
	}
	if definedWeight != nil && totalWeight != *definedWeight {
		return nil, fmt.Errorf("incorrect sum of weights")
	}
	if !seen {
		return nil, fmt.Errorf("zero validators")
	}

	if shuffle {
		prng := NewValidatorSetPRNG(block.Shard, block.Workchain, ccSeqno, nil)
		for i := range validators {
			j := prng.NextRanged(uint64(i) + 1)
			validators[i], validators[j] = validators[j], validators[i]
		}
	}

	return validators, nil
}

func CheckBlockSignatures(block *BlockIDExt, chainSeqno, setHash uint32, sigs []Signature, validators []*tlb.ValidatorAddr) error {
	blockIDBytes, err := tl.Serialize(BlockID{RootHash: block.RootHash, FileHash: block.FileHash}, true)
	if err != nil {
		return fmt.Errorf("failed to serialize block id: %w", err)
	}

	return checkBlockSignaturesPayload(blockIDBytes, chainSeqno, setHash, sigs, validators)
}

func CheckBlockSignaturesSimplex(block *BlockIDExt, chainSeqno, setHash uint32, sessionID []byte, slot int32, candidate []byte, sigs []Signature, validators []*tlb.ValidatorAddr) error {
	toSign, err := buildSimplexToSignPayload(block, sessionID, slot, candidate)
	if err != nil {
		return err
	}
	return checkBlockSignaturesPayload(toSign, chainSeqno, setHash, sigs, validators)
}

func buildSimplexToSignPayload(block *BlockIDExt, sessionID []byte, slot int32, candidate []byte) ([]byte, error) {
	if len(sessionID) != 32 {
		return nil, fmt.Errorf("invalid simplex session id len %d", len(sessionID))
	}
	if len(candidate) == 0 {
		return nil, fmt.Errorf("empty simplex candidate")
	}

	candidateBlock, err := parseSimplexCandidateBlock(candidate)
	if err != nil {
		return nil, fmt.Errorf("failed to parse simplex candidate: %w", err)
	}
	if !candidateBlock.Equals(block) {
		return nil, fmt.Errorf("simplex candidate block id mismatch")
	}

	candidateHash := sha256.Sum256(candidate)
	voteData, err := tl.Serialize(ConsensusSimplexFinalizeVote{
		ID: ConsensusCandidateID{
			Slot: slot,
			Hash: candidateHash[:],
		},
	}, true)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize simplex finalize vote: %w", err)
	}

	toSign, err := tl.Serialize(ConsensusDataToSign{
		SessionID: sessionID,
		Data:      voteData,
	}, true)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize simplex data to sign: %w", err)
	}

	return toSign, nil
}

func parseSimplexCandidateBlock(candidate []byte) (*BlockIDExt, error) {
	var ordinary ConsensusCandidateHashDataOrdinary
	left, errOrdinary := tl.ParseNoCopy(&ordinary, candidate, true)
	if errOrdinary == nil {
		if len(left) > 0 {
			return nil, fmt.Errorf("unexpected trailing bytes in ordinary candidate")
		}
		return &ordinary.Block, nil
	}

	var empty ConsensusCandidateHashDataEmpty
	left, errEmpty := tl.ParseNoCopy(&empty, candidate, true)
	if errEmpty == nil {
		if len(left) > 0 {
			return nil, fmt.Errorf("unexpected trailing bytes in empty candidate")
		}
		return &empty.Block, nil
	}

	return nil, fmt.Errorf("unsupported candidate type: ordinary parse failed: %v; empty parse failed: %v", errOrdinary, errEmpty)
}

func checkBlockSignaturesPayload(toSign []byte, chainSeqno, setHash uint32, sigs []Signature, validators []*tlb.ValidatorAddr) error {
	if len(sigs) == 0 || len(validators) == 0 {
		return fmt.Errorf("zero signatures or validators")
	}

	calcedSetHash, err := calcValidatorSetHash(chainSeqno, validators)
	if err != nil {
		return fmt.Errorf("failed to calc validator set hash: %w", err)
	}

	if setHash != calcedSetHash {
		return fmt.Errorf("incorrect validator set hash")
	}

	var totalWeight, signedWeight uint64
	validatorsMap := map[string]*tlb.ValidatorAddr{}
	for _, v := range validators {
		kid, err := tl.Hash(keys.PublicKeyED25519{Key: v.PublicKey.Key})
		if err != nil {
			return fmt.Errorf("failed to calc validator key id: %w", err)
		}

		totalWeight += v.Weight
		validatorsMap[string(kid)] = v
	}

	sort.Slice(sigs, func(i, j int) bool {
		return string(sigs[i].NodeIDShort) < string(sigs[j].NodeIDShort)
	})

	for i, sig := range sigs {
		if i > 0 && string(sigs[i-1].NodeIDShort) == string(sig.NodeIDShort) {
			return fmt.Errorf("duplicated node signature")
		}

		v, ok := validatorsMap[string(sig.NodeIDShort)]
		if !ok {
			return fmt.Errorf("signature of unknown validator %s", hex.EncodeToString(sig.NodeIDShort))
		}

		if !ed25519.Verify(v.PublicKey.Key, toSign, sig.Signature) {
			return fmt.Errorf("incorrect signature of validator %s", hex.EncodeToString(sig.NodeIDShort))
		}
		signedWeight += v.Weight

		if signedWeight > totalWeight {
			break
		}
	}

	if 3*signedWeight <= 2*totalWeight {
		return fmt.Errorf("insufficient signed weight (%d/%d)", 3*signedWeight, 2*totalWeight)
	}

	return nil
}

type ValidatorItemHashable struct {
	Key    []byte `tl:"int256"`
	Weight uint64 `tl:"long"`
	Addr   []byte `tl:"int256"`
}

type ValidatorSetHashable struct {
	CCSeqno    uint32                  `tl:"int"`
	Validators []ValidatorItemHashable `tl:"vector struct"`
}

var castTable = crc32.MakeTable(crc32.Castagnoli)

func calcValidatorSetHash(ccSeqno uint32, validators []*tlb.ValidatorAddr) (uint32, error) {
	var vls = make([]ValidatorItemHashable, len(validators))
	for i, validator := range validators {
		vls[i].Key = validator.PublicKey.Key
		vls[i].Weight = validator.Weight
		vls[i].Addr = validator.ADNLAddr
	}

	h := ValidatorSetHashable{
		CCSeqno:    ccSeqno,
		Validators: vls,
	}

	b, err := tl.Serialize(h, true)
	if err != nil {
		return 0, fmt.Errorf("failed to serialize: %w", err)
	}
	return crc32.Checksum(b, castTable), nil
}

func (c *APIClient) VerifyProofChain(ctx context.Context, from, to *BlockIDExt) error {
	isForward := to.SeqNo > from.SeqNo

	for from.SeqNo != to.SeqNo {
		prevSeqNo := from.SeqNo

		part, err := c.GetBlockProof(ctx, from, to)
		if err != nil {
			if lsErr, ok := err.(LSError); ok && (lsErr.Code == 651 || lsErr.Code == -400) { // block not applied error
				// try next node
				if ctx, err = c.client.StickyContextNextNode(ctx); err != nil {
					return fmt.Errorf("failed to pick next node: %w", err)
				}
				continue
			}
			return fmt.Errorf("failed to get master block proof from %d to %d: %w", from.SeqNo, to.SeqNo, err)
		}

		if !part.From.Equals(from) {
			return fmt.Errorf("unexpected from block: %d, want %d", part.From.SeqNo, from.SeqNo)
		}

		checkBackProof := func(bwd *BlockLinkBackward) error {
			destProof, err := cell.FromBOC(bwd.DestProof)
			if err != nil {
				return fmt.Errorf("dest proof boc parse err: %w", err)
			}

			stateProof, err := cell.FromBOC(bwd.StateProof)
			if err != nil {
				return fmt.Errorf("state proof boc parse err: %w", err)
			}

			proof, err := cell.FromBOC(bwd.Proof)
			if err != nil {
				return fmt.Errorf("proof boc parse err: %w", err)
			}

			err = CheckBackwardBlockProof(bwd.From, bwd.To, bwd.ToKeyBlock, stateProof, destProof, proof)
			if err != nil {
				return fmt.Errorf("invalid backward block from %d to %d proof: %w", bwd.From.SeqNo, bwd.To.SeqNo, err)
			}
			return nil
		}

		stepFrom := from
		if isForward {
			for _, step := range part.Steps {
				fwd, ok := step.(BlockLinkForward)
				if !ok {
					// proof back to key block
					bwd, bwdOk := step.(BlockLinkBackward)
					if !bwdOk {
						return fmt.Errorf("wrong proof step type %v", reflect.TypeOf(step).String())
					}

					if bwd.From == nil || !bwd.From.Equals(stepFrom) {
						return fmt.Errorf("backward proof step starts from unexpected block")
					}

					if err = checkBackProof(&bwd); err != nil {
						return err
					}

					stepFrom = bwd.To
					continue
				}

				if fwd.From == nil || !fwd.From.Equals(stepFrom) {
					return fmt.Errorf("forward proof step starts from unexpected block")
				}

				destProof, err := cell.FromBOC(fwd.DestProof)
				if err != nil {
					return fmt.Errorf("dest proof boc parse err: %w", err)
				}

				configProof, err := cell.FromBOC(fwd.ConfigProof)
				if err != nil {
					return fmt.Errorf("config proof boc parse err: %w", err)
				}

				err = CheckForwardBlockProof(stepFrom, fwd.To, fwd.ToKeyBlock, configProof, destProof, fwd.SignatureSet)
				if err != nil {
					return fmt.Errorf("invalid forward block from %d to %d proof: %w", fwd.From.SeqNo, fwd.To.SeqNo, err)
				}

				stepFrom = fwd.To
			}
		} else {
			for _, step := range part.Steps {
				bwd, ok := step.(BlockLinkBackward)
				if !ok {
					return fmt.Errorf("wrong proof direction in response bw %v", reflect.TypeOf(step).String())
				}

				if bwd.From == nil || !bwd.From.Equals(stepFrom) {
					return fmt.Errorf("backward proof step starts from unexpected block")
				}

				if err = checkBackProof(&bwd); err != nil {
					return err
				}

				stepFrom = bwd.To
			}
		}
		if !stepFrom.Equals(part.To) {
			return fmt.Errorf("proof chain ended at unexpected block: %d, want %d", stepFrom.SeqNo, part.To.SeqNo)
		}

		from = stepFrom
		if isForward {
			if from.SeqNo <= prevSeqNo {
				return fmt.Errorf("proof chain did not progress forward from %d to %d", prevSeqNo, from.SeqNo)
			}
			if from.SeqNo > to.SeqNo {
				return fmt.Errorf("proof chain overshot target block: %d > %d", from.SeqNo, to.SeqNo)
			}
		} else {
			if from.SeqNo >= prevSeqNo {
				return fmt.Errorf("proof chain did not progress backward from %d to %d", prevSeqNo, from.SeqNo)
			}
			if from.SeqNo < to.SeqNo {
				return fmt.Errorf("proof chain overshot target block: %d < %d", from.SeqNo, to.SeqNo)
			}
		}
	}

	if !from.Equals(to) {
		return fmt.Errorf("target block not equals expected")
	}
	return nil
}
