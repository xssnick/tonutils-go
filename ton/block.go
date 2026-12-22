package ton

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"reflect"
	"time"

	"github.com/xssnick/tonutils-go/tl"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func init() {
	tl.Register(MasterchainInfo{}, "liteServer.masterchainInfo last:tonNode.blockIdExt state_root_hash:int256 init:tonNode.zeroStateIdExt = liteServer.MasterchainInfo")
	tl.Register(BlockIDExt{}, "tonNode.blockIdExt workchain:int shard:long seqno:int root_hash:int256 file_hash:int256 = tonNode.BlockIdExt")
	tl.Register(ZeroStateIDExt{}, "tonNode.zeroStateIdExt workchain:int root_hash:int256 file_hash:int256 = tonNode.ZeroStateIdExt")
	tl.Register(GetBlockData{}, "liteServer.getBlock id:tonNode.blockIdExt = liteServer.BlockData")
	tl.Register(ListBlockTransactions{}, "liteServer.listBlockTransactions id:tonNode.blockIdExt mode:# count:# after:mode.7?liteServer.transactionId3 reverse_order:mode.6?true want_proof:mode.5?true = liteServer.BlockTransactions")
	tl.Register(ListBlockTransactionsExt{}, "liteServer.listBlockTransactionsExt id:tonNode.blockIdExt mode:# count:# after:mode.7?liteServer.transactionId3 reverse_order:mode.6?true want_proof:mode.5?true = liteServer.BlockTransactionsExt")
	tl.Register(GetAllShardsInfo{}, "liteServer.getAllShardsInfo id:tonNode.blockIdExt = liteServer.AllShardsInfo")
	tl.Register(GetMasterchainInf{}, "liteServer.getMasterchainInfo = liteServer.MasterchainInfo")
	tl.Register(WaitMasterchainSeqno{}, "liteServer.waitMasterchainSeqno seqno:int timeout_ms:int = Object")
	tl.Register(LookupBlock{}, "liteServer.lookupBlock mode:# id:tonNode.blockId lt:mode.1?long utime:mode.2?int = liteServer.BlockHeader")
	tl.Register(BlockInfoShort{}, "tonNode.blockId workchain:int shard:long seqno:int = tonNode.BlockId")
	tl.Register(BlockData{}, "liteServer.blockData id:tonNode.blockIdExt data:bytes = liteServer.BlockData")
	tl.Register(BlockHeader{}, "liteServer.blockHeader id:tonNode.blockIdExt mode:# header_proof:bytes = liteServer.BlockHeader")
	tl.Register(BlockTransactions{}, "liteServer.blockTransactions id:tonNode.blockIdExt req_count:# incomplete:Bool ids:(vector liteServer.transactionId) proof:bytes = liteServer.BlockTransactions")
	tl.Register(BlockTransactionsExt{}, "liteServer.blockTransactionsExt id:tonNode.blockIdExt req_count:# incomplete:Bool transactions:bytes proof:bytes = liteServer.BlockTransactionsExt")
	tl.Register(AllShardsInfo{}, "liteServer.allShardsInfo id:tonNode.blockIdExt proof:bytes data:bytes = liteServer.AllShardsInfo")
	tl.Register(ShardInfo{}, "liteServer.shardInfo id:tonNode.blockIdExt shardblk:tonNode.blockIdExt shard_proof:bytes shard_descr:bytes = liteServer.ShardInfo")
	tl.Register(ShardBlockProof{}, "liteServer.shardBlockProof masterchain_id:tonNode.blockIdExt links:(vector liteServer.shardBlockLink) = liteServer.ShardBlockProof")
	tl.Register(ShardBlockLink{}, "liteServer.shardBlockLink id:tonNode.blockIdExt proof:bytes = liteServer.ShardBlockLink")
	tl.Register(Object{}, "object ? = Object")
	tl.Register(True{}, "true = True")
	tl.Register(TransactionID3{}, "liteServer.transactionId3 account:int256 lt:long = liteServer.TransactionId3")
	tl.Register(TransactionID{}, "liteServer.transactionId#b12f65af mode:# account:mode.0?int256 lt:mode.1?long hash:mode.2?int256 metadata:mode.8?liteServer.transactionMetadata = liteServer.TransactionId")

	tl.Register(GetState{}, "liteServer.getState id:tonNode.blockIdExt = liteServer.BlockState")
	tl.Register(BlockState{}, "liteServer.blockState id:tonNode.blockIdExt root_hash:int256 file_hash:int256 data:bytes = liteServer.BlockState")

	tl.Register(GetBlockProof{}, "liteServer.getBlockProof mode:# known_block:tonNode.blockIdExt target_block:mode.0?tonNode.blockIdExt = liteServer.PartialBlockProof")
	tl.Register(PartialBlockProof{}, "liteServer.partialBlockProof complete:Bool from:tonNode.blockIdExt to:tonNode.blockIdExt steps:(vector liteServer.BlockLink) = liteServer.PartialBlockProof")
	tl.Register(BlockLinkBackward{}, "liteServer.blockLinkBack to_key_block:Bool from:tonNode.blockIdExt to:tonNode.blockIdExt dest_proof:bytes proof:bytes state_proof:bytes = liteServer.BlockLink")
	tl.Register(BlockLinkForward{}, "liteServer.blockLinkForward to_key_block:Bool from:tonNode.blockIdExt to:tonNode.blockIdExt dest_proof:bytes config_proof:bytes signatures:liteServer.SignatureSet = liteServer.BlockLink")
	tl.Register(SignatureSet{}, "liteServer.signatureSet validator_set_hash:int catchain_seqno:int signatures:(vector liteServer.signature) = liteServer.SignatureSet")
	tl.Register(SignatureSetOrdinary{}, "liteServer.signatureSet.ordinary#f644a6e6 validator_set_hash:int catchain_seqno:int signatures:(vector liteServer.signature) = liteServer.SignatureSet")
	tl.Register(SignatureSetSimplex{}, "liteServer.signatureSet.simplex cc_seqno:int validator_set_hash:int signatures:(vector liteServer.signature) session_id:int256 slot:int candidate:bytes = liteServer.SignatureSet")
	tl.Register(Signature{}, "liteServer.signature node_id_short:int256 signature:bytes = liteServer.Signature")
	tl.Register(BlockID{}, "ton.blockId root_cell_hash:int256 file_hash:int256 = ton.BlockId")
	tl.Register(ConsensusDataToSign{}, "consensus.dataToSign session_id:int256 data:bytes = consensus.DataToSign")
	tl.Register(ConsensusCandidateID{}, "consensus.candidateId slot:int hash:int256 = consensus.CandidateId")
	tl.Register(ConsensusSimplexFinalizeVote{}, "consensus.simplex.finalizeVote id:consensus.CandidateId = consensus.simplex.UnsignedVote")
	tl.Register(ConsensusCandidateParent{}, "consensus.candidateParent id:consensus.CandidateId = consensus.CandidateParent")
	tl.Register(ConsensusCandidateWithoutParents{}, "consensus.candidateWithoutParents = consensus.CandidateParent")
	tl.Register(ConsensusCandidateHashDataOrdinary{}, "consensus.candidateHashDataOrdinary block:tonNode.blockIdExt collated_file_hash:int256 parent:consensus.CandidateParent = consensus.CandidateHashData")
	tl.Register(ConsensusCandidateHashDataEmpty{}, "consensus.candidateHashDataEmpty block:tonNode.blockIdExt parent:consensus.candidateId = consensus.CandidateHashData")

	tl.Register(GetVersion{}, "liteServer.getVersion = liteServer.Version")
	tl.Register(Version{}, "liteServer.version mode:# version:int capabilities:long now:int = liteServer.Version")

	tl.Register(GetShardBlockProof{}, "liteServer.getShardBlockProof id:tonNode.blockIdExt = liteServer.ShardBlockProof")
	tl.Register(GetShardInfo{}, "liteServer.getShardInfo id:tonNode.blockIdExt workchain:int shard:long exact:Bool = liteServer.ShardInfo")
	tl.Register(GetBlockHeader{}, "liteServer.getBlockHeader id:tonNode.blockIdExt mode:# = liteServer.BlockHeader")
	tl.Register(GetMasterchainInfoExt{}, "liteServer.getMasterchainInfoExt mode:# = liteServer.MasterchainInfoExt")
	tl.Register(MasterchainInfoExt{}, "liteServer.masterchainInfoExt mode:# version:int capabilities:long last:tonNode.blockIdExt last_utime:int now:int state_root_hash:int256 init:tonNode.zeroStateIdExt = liteServer.MasterchainInfoExt")
	tl.Register(LookupBlockWithProof{}, "liteServer.lookupBlockWithProof mode:# id:tonNode.blockId mc_block_id:tonNode.blockIdExt lt:mode.1?long utime:mode.2?int = liteServer.LookupBlockResult")
	tl.Register(LookupBlockResult{}, "liteServer.lookupBlockResult id:tonNode.blockIdExt mode:# mc_block_id:tonNode.blockIdExt client_mc_state_proof:bytes mc_block_proof:bytes shard_links:(vector liteServer.shardBlockLink) header:bytes prev_header:bytes = liteServer.LookupBlockResult")
	tl.Register(GetValidatorStats{}, "liteServer.getValidatorStats#091a58bc mode:# id:tonNode.blockIdExt limit:int start_after:mode.0?int256 modified_after:mode.2?int = liteServer.ValidatorStats")
	tl.Register(ValidatorStats{}, "liteServer.validatorStats mode:# id:tonNode.blockIdExt count:int complete:Bool state_proof:bytes data_proof:bytes = liteServer.ValidatorStats")
	tl.Register(DebugVerbosity{}, "liteServer.debug.verbosity value:int = liteServer.debug.Verbosity")
}

type GetVersion struct{}

type Version struct {
	Mode         uint32 `tl:"flags"`
	Version      int32  `tl:"int"`
	Capabilities int64  `tl:"long"`
	Now          uint32 `tl:"int"`
}

type GetState struct {
	ID *BlockIDExt `tl:"struct"`
}

type BlockState struct {
	ID       *BlockIDExt `tl:"struct"`
	RootHash []byte      `tl:"int256"`
	FileHash []byte      `tl:"int256"`
	Data     []byte      `tl:"bytes"`
}

type GetShardBlockProof struct {
	ID *BlockIDExt `tl:"struct"`
}

type ShardBlockProof struct {
	MasterchainID *BlockIDExt      `tl:"struct"`
	Links         []ShardBlockLink `tl:"vector struct"`
}

type ShardBlockLink struct {
	ID    *BlockIDExt `tl:"struct"`
	Proof []byte      `tl:"bytes"`
}

type BlockID struct {
	RootHash []byte `tl:"int256"`
	FileHash []byte `tl:"int256"`
}

type PartialBlockProof struct {
	Complete bool        `tl:"bool"`
	From     *BlockIDExt `tl:"struct"`
	To       *BlockIDExt `tl:"struct"`
	Steps    []any       `tl:"vector struct boxed [liteServer.blockLinkForward, liteServer.blockLinkBack]"`
}

type BlockLinkBackward struct {
	ToKeyBlock bool        `tl:"bool"`
	From       *BlockIDExt `tl:"struct"`
	To         *BlockIDExt `tl:"struct"`
	DestProof  []byte      `tl:"bytes"`
	Proof      []byte      `tl:"bytes"`
	StateProof []byte      `tl:"bytes"`
}

type BlockLinkForward struct {
	ToKeyBlock   bool        `tl:"bool"`
	From         *BlockIDExt `tl:"struct"`
	To           *BlockIDExt `tl:"struct"`
	DestProof    []byte      `tl:"bytes"`
	ConfigProof  []byte      `tl:"bytes"`
	SignatureSet any         `tl:"struct boxed [liteServer.signatureSet,liteServer.signatureSet.ordinary,liteServer.signatureSet.simplex]"`
}

type SignatureSet struct {
	ValidatorSetHash int32       `tl:"int"`
	CatchainSeqno    int32       `tl:"int"`
	Signatures       []Signature `tl:"vector struct"`
}

type SignatureSetOrdinary struct {
	ValidatorSetHash int32       `tl:"int"`
	CatchainSeqno    int32       `tl:"int"`
	Signatures       []Signature `tl:"vector struct"`
}

type SignatureSetSimplex struct {
	CCSeqno          int32       `tl:"int"`
	ValidatorSetHash int32       `tl:"int"`
	Signatures       []Signature `tl:"vector struct"`
	SessionID        []byte      `tl:"int256"`
	Slot             int32       `tl:"int"`
	Candidate        []byte      `tl:"bytes"`
}

type Signature struct {
	NodeIDShort []byte `tl:"int256"`
	Signature   []byte `tl:"bytes"`
}

type ConsensusDataToSign struct {
	SessionID []byte `tl:"int256"`
	Data      []byte `tl:"bytes"`
}

type ConsensusCandidateID struct {
	Slot int32  `tl:"int"`
	Hash []byte `tl:"int256"`
}

type ConsensusSimplexFinalizeVote struct {
	ID any `tl:"struct boxed [consensus.candidateId]"`
}

type ConsensusCandidateParent struct {
	ID any `tl:"struct boxed [consensus.candidateId]"`
}

type ConsensusCandidateWithoutParents struct{}

type ConsensusCandidateHashDataOrdinary struct {
	Block            BlockIDExt `tl:"struct"`
	CollatedFileHash []byte     `tl:"int256"`
	Parent           any        `tl:"struct boxed [consensus.candidateParent,consensus.candidateWithoutParents]"`
}

type ConsensusCandidateHashDataEmpty struct {
	Block  BlockIDExt           `tl:"struct"`
	Parent ConsensusCandidateID `tl:"struct"`
}

type Object struct{}
type True struct{}

func (o Object) Serialize(buf *bytes.Buffer) error {
	return nil
}

func (o *Object) Parse(data []byte) ([]byte, error) {
	return data, nil
}

func (t True) Serialize(buf *bytes.Buffer) error {
	return nil
}

func (t *True) Parse(data []byte) ([]byte, error) {
	return data, nil
}

type BlockIDExt struct {
	Workchain int32  `tl:"int"`
	Shard     int64  `tl:"long"`
	SeqNo     uint32 `tl:"int"`
	RootHash  []byte `tl:"int256"`
	FileHash  []byte `tl:"int256"`
}

func (h *BlockIDExt) Equals(h2 *BlockIDExt) bool {
	return h.Shard == h2.Shard && h.SeqNo == h2.SeqNo && h.Workchain == h2.Workchain &&
		bytes.Equal(h.FileHash, h2.FileHash) && bytes.Equal(h.RootHash, h2.RootHash)
}

func (h *BlockIDExt) Copy() *BlockIDExt {
	root := make([]byte, len(h.RootHash))
	file := make([]byte, len(h.FileHash))
	copy(root, h.RootHash)
	copy(file, h.FileHash)

	return &BlockIDExt{
		Workchain: h.Workchain,
		Shard:     h.Shard,
		SeqNo:     h.SeqNo,
		RootHash:  root,
		FileHash:  file,
	}
}

type MasterchainInfo struct {
	Last          *BlockIDExt     `tl:"struct"`
	StateRootHash []byte          `tl:"int256"`
	Init          *ZeroStateIDExt `tl:"struct"`
}

type MasterchainInfoExt struct {
	Mode          uint32          `tl:"flags"`
	Version       int32           `tl:"int"`
	Capabilities  int64           `tl:"long"`
	Last          *BlockIDExt     `tl:"struct"`
	LastUTime     uint32          `tl:"int"`
	Now           uint32          `tl:"int"`
	StateRootHash []byte          `tl:"int256"`
	Init          *ZeroStateIDExt `tl:"struct"`
}

type BlockHeader struct {
	ID          *BlockIDExt `tl:"struct"`
	Mode        uint32      `tl:"flags"`
	HeaderProof []byte      `tl:"bytes"`
}

type ZeroStateIDExt struct {
	Workchain int32  `tl:"int"`
	RootHash  []byte `tl:"int256"`
	FileHash  []byte `tl:"int256"`
}

type AllShardsInfo struct {
	ID    *BlockIDExt  `tl:"struct"`
	Proof []*cell.Cell `tl:"cell"`
	Data  *cell.Cell   `tl:"cell"`
}

type ShardInfo struct {
	ID               *BlockIDExt  `tl:"struct"`
	ShardBlock       *BlockIDExt  `tl:"struct"`
	ShardProof       []*cell.Cell `tl:"cell optional 2"`
	ShardDescription *cell.Cell   `tl:"cell optional"`
}

type BlockTransactions struct {
	ID             *BlockIDExt     `tl:"struct"`
	ReqCount       int32           `tl:"int"`
	Incomplete     bool            `tl:"bool"`
	TransactionIds []TransactionID `tl:"vector struct"`
	Proof          *cell.Cell      `tl:"cell optional"`
}

type BlockTransactionsExt struct {
	ID           *BlockIDExt  `tl:"struct"`
	ReqCount     int32        `tl:"int"`
	Incomplete   bool         `tl:"bool"`
	Transactions []*cell.Cell `tl:"cell optional"`
	Proof        []byte       `tl:"bytes"`
}

type BlockData struct {
	ID      *BlockIDExt `tl:"struct"`
	Payload []byte      `tl:"bytes"`
}

type LookupBlock struct {
	Mode  uint32          `tl:"flags"`
	ID    *BlockInfoShort `tl:"struct"`
	LT    uint64          `tl:"?1 long"`
	UTime uint32          `tl:"?2 int"`
}

type LookupBlockWithProof struct {
	Mode      uint32          `tl:"flags"`
	ID        *BlockInfoShort `tl:"struct"`
	MCBlockID *BlockIDExt     `tl:"struct"`
	LT        uint64          `tl:"?1 long"`
	UTime     uint32          `tl:"?2 int"`
}

type LookupBlockResult struct {
	ID                 *BlockIDExt      `tl:"struct"`
	Mode               uint32           `tl:"flags"`
	MCBlockID          *BlockIDExt      `tl:"struct"`
	ClientMCStateProof []byte           `tl:"bytes"`
	MCBlockProof       []byte           `tl:"bytes"`
	ShardLinks         []ShardBlockLink `tl:"vector struct"`
	Header             []byte           `tl:"bytes"`
	PrevHeader         []byte           `tl:"bytes"`
}

type GetBlockHeader struct {
	ID   *BlockIDExt `tl:"struct"`
	Mode uint32      `tl:"flags"`
}

type BlockInfoShort struct {
	Workchain int32 `tl:"int"`
	Shard     int64 `tl:"long"`
	Seqno     int32 `tl:"int"`
}

type WaitMasterchainSeqno struct {
	Seqno   int32 `tl:"int"`
	Timeout int32 `tl:"int"`
}

func (w WaitMasterchainSeqno) Serialize(buf *bytes.Buffer) error {
	var tmp [8]byte
	binary.LittleEndian.PutUint32(tmp[:4], uint32(w.Seqno))
	binary.LittleEndian.PutUint32(tmp[4:], uint32(w.Timeout))
	buf.Write(tmp[:])
	return nil
}

func (w *WaitMasterchainSeqno) Parse(data []byte) ([]byte, error) {
	if len(data) < 8 {
		return nil, fmt.Errorf("wait masterchain seqno is too short")
	}

	w.Seqno = int32(binary.LittleEndian.Uint32(data))
	w.Timeout = int32(binary.LittleEndian.Uint32(data[4:]))
	return data[8:], nil
}

type GetAllShardsInfo struct {
	ID *BlockIDExt `tl:"struct"`
}

type GetShardInfo struct {
	ID        *BlockIDExt `tl:"struct"`
	Workchain int32       `tl:"int"`
	Shard     int64       `tl:"long"`
	Exact     bool        `tl:"bool"`
}

type GetMasterchainInf struct{}

type GetMasterchainInfoExt struct {
	Mode uint32 `tl:"flags"`
}

type ListBlockTransactions struct {
	ID           *BlockIDExt     `tl:"struct"`
	Mode         uint32          `tl:"flags"`
	Count        uint32          `tl:"int"`
	After        *TransactionID3 `tl:"?7 struct"`
	ReverseOrder *True           `tl:"?6 struct"`
	WantProof    *True           `tl:"?5 struct"`
}

type ListBlockTransactionsExt struct {
	ID           *BlockIDExt     `tl:"struct"`
	Mode         uint32          `tl:"flags"`
	Count        uint32          `tl:"int"`
	After        *TransactionID3 `tl:"?7 struct"`
	ReverseOrder *True           `tl:"?6 struct"`
	WantProof    *True           `tl:"?5 struct"`
}

type TransactionShortInfo struct {
	Account []byte
	LT      uint64
	Hash    []byte
}

type GetBlockProof struct {
	Mode        uint32      `tl:"flags"`
	KnownBlock  *BlockIDExt `tl:"struct"`
	TargetBlock *BlockIDExt `tl:"?0 struct"`
}

type GetValidatorStats struct {
	Mode          uint32      `tl:"flags"`
	ID            *BlockIDExt `tl:"struct"`
	Limit         int32       `tl:"int"`
	StartAfter    []byte      `tl:"?0 int256"`
	ModifiedAfter uint32      `tl:"?2 int"`
}

type ValidatorStats struct {
	Mode       uint32      `tl:"flags"`
	ID         *BlockIDExt `tl:"struct"`
	Count      int32       `tl:"int"`
	Complete   bool        `tl:"bool"`
	StateProof []byte      `tl:"bytes"`
	DataProof  []byte      `tl:"bytes"`
}

type DebugVerbosity struct {
	Value int32 `tl:"int"`
}

func (t *TransactionShortInfo) ID3() *TransactionID3 {
	return &TransactionID3{
		Account: t.Account,
		LT:      t.LT,
	}
}

type TransactionID struct {
	Flags    uint32               `tl:"flags"`
	Account  []byte               `tl:"?0 int256"`
	LT       uint64               `tl:"?1 long"`
	Hash     []byte               `tl:"?2 int256"`
	Metadata *TransactionMetadata `tl:"?8 struct"`
}

type TransactionID3 struct {
	Account []byte `tl:"int256"`
	LT      uint64 `tl:"long"`
}

type GetBlockData struct {
	ID *BlockIDExt `tl:"struct"`
}

var ErrBlockNotFound = errors.New("block not found")
var ErrNoNewBlocks = errors.New("no new blocks in a given timeout or in 10 seconds")

func (c *APIClient) Client() LiteClient {
	return c.client
}

// CurrentMasterchainInfo - cached version of GetMasterchainInfo to not do it in parallel many times
func (c *APIClient) CurrentMasterchainInfo(ctx context.Context) (_ *BlockIDExt, err error) {
	root := c.root() // this method should use root level props, to share curMasters and lock.

	// if not sticky - id will be 0
	nodeID := c.client.StickyNodeID(ctx)

	root.curMastersLock.Lock()
	master := root.curMasters[nodeID]
	if master == nil {
		master = &masterInfo{}
		root.curMasters[nodeID] = master
	}
	root.curMastersLock.Unlock()

	master.mx.Lock()
	defer master.mx.Unlock()

	if time.Now().After(master.updatedAt.Add(1 * time.Second)) {
		ctx = c.client.StickyContext(ctx)

		var block *BlockIDExt
		block, err = c.GetMasterchainInfo(ctx)
		if err != nil {
			return nil, fmt.Errorf("get masterchain info error (%s): %w", reflect.TypeOf(c.client).String(), err)
		}

		master.updatedAt = time.Now()
		master.block = block
	}

	return master.block, nil
}

// GetMasterchainInfo - gets the latest state of master chain
func (c *APIClient) GetMasterchainInfo(ctx context.Context) (*BlockIDExt, error) {
	var resp tl.Serializable
	err := c.client.QueryLiteserver(ctx, GetMasterchainInf{}, &resp)
	if err != nil {
		return nil, err
	}

	switch t := resp.(type) {
	case MasterchainInfo:
		if c.proofCheckPolicy == ProofCheckPolicySecure {
			root := c.root()
			root.trustedLock.Lock()
			defer root.trustedLock.Unlock()

			if root.trustedBlock == nil {
				if root.trustedBlock == nil {
					// we have no block to trust, so trust first block we get
					root.trustedBlock = t.Last.Copy()
					log.Println("[WARNING] trusted block was not set on initialization, so first block we got was considered as trusted. " +
						"For better security you should use SetTrustedBlock(block) method and pass there init block from config on start")
				}
			} else {
				if err := c.VerifyProofChain(ctx, root.trustedBlock, t.Last); err != nil {
					return nil, fmt.Errorf("failed to verify proof chain: %w", err)
				}

				if t.Last.SeqNo > root.trustedBlock.SeqNo {
					root.trustedBlock = t.Last.Copy()
				}
			}
		}
		return t.Last, nil
	case LSError:
		return nil, t
	}
	return nil, errUnexpectedResponse(resp)
}

// LookupBlock - find block information by seqno, shard and chain
func (c *APIClient) LookupBlock(ctx context.Context, workchain int32, shard int64, seqno uint32) (*BlockIDExt, error) {
	var resp tl.Serializable
	err := c.client.QueryLiteserver(ctx, LookupBlock{
		Mode: 1,
		ID: &BlockInfoShort{
			Workchain: workchain,
			Shard:     shard,
			Seqno:     int32(seqno),
		},
	}, &resp)
	if err != nil {
		return nil, err
	}

	switch t := resp.(type) {
	case BlockHeader:
		return t.ID, nil
	case LSError:
		// 651 = block not found code
		if t.Code == 651 {
			return nil, ErrBlockNotFound
		}
		return nil, t
	}
	return nil, errUnexpectedResponse(resp)
}

// GetBlockData - get block detailed information
func (c *APIClient) GetBlockData(ctx context.Context, block *BlockIDExt) (*tlb.Block, error) {
	cl, err := c.GetBlockDataAsCell(ctx, block)
	if err != nil {
		return nil, err
	}

	var bData tlb.Block
	if err = tlb.Parse(&bData, cl); err != nil {
		return nil, fmt.Errorf("failed to parse block data: %w", err)
	}
	return &bData, nil
}

// GetBlockHeader - get block detailed information
func (c *APIClient) GetBlockHeader(ctx context.Context, block *BlockIDExt) (*tlb.BlockHeader, error) {
	var resp tl.Serializable
	err := c.client.QueryLiteserver(ctx, GetBlockHeader{ID: block}, &resp)
	if err != nil {
		return nil, err
	}

	switch t := resp.(type) {
	case BlockHeader:
		pl, err := cell.FromBOC(t.HeaderProof)
		if err != nil {
			return nil, err
		}

		pl, err = cell.UnwrapProof(pl, block.RootHash)
		if err != nil {
			return nil, fmt.Errorf("incorrect proof: %w", err)
		}

		var bData tlb.Block
		loader, err := pl.BeginParse()
		if err != nil {
			return nil, fmt.Errorf("failed to load block data proof: %w", err)
		}
		if err = tlb.LoadFromCellAsProof(&bData, loader); err != nil {
			return nil, fmt.Errorf("failed to parse block data proof: %w", err)
		}
		return &bData.BlockInfo, nil
	case LSError:
		return nil, t
	}
	return nil, errUnexpectedResponse(resp)
}

// GetBlockDataAsCell - get block detailed information as a cell
func (c *APIClient) GetBlockDataAsCell(ctx context.Context, block *BlockIDExt) (*cell.Cell, error) {
	var resp tl.Serializable
	err := c.client.QueryLiteserver(ctx, GetBlockData{ID: block}, &resp)
	if err != nil {
		return nil, err
	}

	switch t := resp.(type) {
	case BlockData:
		pl, err := cell.FromBOC(t.Payload)
		if err != nil {
			return nil, err
		}

		plHash := pl.HashKey()
		if !bytes.Equal(plHash[:], block.RootHash) {
			return nil, fmt.Errorf("incorrect block")
		}

		return pl, nil
	case LSError:
		return nil, t
	}
	return nil, errUnexpectedResponse(resp)
}

// GetBlockTransactionsV2 - a list of block transactions
func (c *APIClient) GetBlockTransactionsV2(ctx context.Context, block *BlockIDExt, count uint32, after ...*TransactionID3) ([]TransactionShortInfo, bool, error) {
	withAfter := uint32(0)
	var afterTx *TransactionID3
	if len(after) > 0 && after[0] != nil {
		afterTx = after[0]
		withAfter = 1
	}

	mode := 0b111 | (withAfter << 7)
	if c.proofCheckPolicy != ProofCheckPolicyUnsafe {
		mode |= 1 << 5
	}

	var resp tl.Serializable
	err := c.client.QueryLiteserver(ctx, ListBlockTransactions{
		Mode:      mode,
		ID:        block,
		Count:     count,
		After:     afterTx,
		WantProof: &True{},
	}, &resp)
	if err != nil {
		return nil, false, err
	}

	switch t := resp.(type) {
	case BlockTransactions:
		var shardAccounts tlb.ShardAccountBlocks

		if c.proofCheckPolicy != ProofCheckPolicyUnsafe {
			if t.Proof == nil {
				return nil, false, fmt.Errorf("no proof passed by ls")
			}

			blockProof, err := CheckBlockProof(t.Proof, block.RootHash)
			if err != nil {
				return nil, false, fmt.Errorf("failed to check block proof: %w", err)
			}

			shardAccountsLoader, err := blockProof.Extra.ShardAccountBlocks.BeginParse()
			if err != nil {
				return nil, false, fmt.Errorf("failed to load shard accounts proof: %w", err)
			}
			if err = tlb.LoadFromCellAsProof(&shardAccounts, shardAccountsLoader); err != nil {
				return nil, false, fmt.Errorf("failed to load shard accounts from proof: %w", err)
			}
		}

		txIds := make([]TransactionShortInfo, 0, len(t.TransactionIds))
		for _, id := range t.TransactionIds {
			if id.LT == 0 || id.Hash == nil || id.Account == nil {
				return nil, false, fmt.Errorf("invalid ls response, fields are nil")
			}

			if c.proofCheckPolicy != ProofCheckPolicyUnsafe {
				if err = CheckTransactionProof(id.Hash, id.LT, id.Account, &shardAccounts); err != nil {
					return nil, false, fmt.Errorf("incorrect tx %s proof: %w", hex.EncodeToString(id.Hash), err)
				}
			}

			txIds = append(txIds, TransactionShortInfo{
				Account: id.Account,
				LT:      id.LT,
				Hash:    id.Hash,
			})
		}
		return txIds, t.Incomplete, nil
	case LSError:
		return nil, false, t
	}
	return nil, false, errUnexpectedResponse(resp)
}

// GetBlockShardsInfo - gets the information about workchains and its shards at given masterchain state
func (c *APIClient) GetBlockShardsInfo(ctx context.Context, master *BlockIDExt) ([]*BlockIDExt, error) {
	var resp tl.Serializable
	err := c.client.QueryLiteserver(ctx, GetAllShardsInfo{ID: master}, &resp)
	if err != nil {
		return nil, err
	}

	switch t := resp.(type) {
	case AllShardsInfo:
		var inf tlb.AllShardsInfo
		err = tlb.Parse(&inf, t.Data)
		if err != nil {
			return nil, err
		}

		if c.proofCheckPolicy != ProofCheckPolicyUnsafe {
			if len(t.Proof) == 0 {
				return nil, fmt.Errorf("empty proof")
			}

			switch len(t.Proof) {
			case 1:
				blockProof, err := CheckBlockProof(t.Proof[0], master.RootHash)
				if err != nil {
					return nil, fmt.Errorf("failed to check proof: %w", err)
				}

				if blockProof.Extra == nil || blockProof.Extra.Custom == nil ||
					blockProof.Extra.Custom.ShardHashes.AsCell().HashKey(0) != t.Data.MustPeekRef(0).HashKey() {
					return nil, fmt.Errorf("incorrect proof")
				}
			case 2: // old LS compatibility
				shardState, err := CheckBlockShardStateProof(t.Proof, master.RootHash)
				if err != nil {
					return nil, fmt.Errorf("failed to check proof: %w", err)
				}

				mcShort, err := shardState.McStateExtra.BeginParse()
				if err != nil {
					return nil, fmt.Errorf("failed to load mc extra in proof: %w", err)
				}
				if v, err := mcShort.LoadUInt(16); err != nil || v != 0xcc26 {
					return nil, fmt.Errorf("invalic mc extra in proof")
				}

				dictProof, err := mcShort.LoadMaybeRef()
				if err != nil {
					return nil, fmt.Errorf("failed to load dict proof: %w", err)
				}

				if dictProof == nil && inf.ShardHashes.IsEmpty() {
					return []*BlockIDExt{}, nil
				}

				if (dictProof == nil) != inf.ShardHashes.IsEmpty() ||
					dictProof.MustToCell().HashKey(0) != t.Data.MustPeekRef(0).HashKey() {
					return nil, fmt.Errorf("incorrect proof")
				}
			default:
				return nil, fmt.Errorf("incorrect proof roots num")
			}
		}

		return LoadShardsFromHashes(inf.ShardHashes, false)
	case LSError:
		return nil, t
	}
	return nil, errUnexpectedResponse(resp)
}

// LoadShardsFromHashes lists the shards using cell.DefaultDictWalkBudget.
func LoadShardsFromHashes(shardHashes *cell.Dictionary, skipPruned bool) ([]*BlockIDExt, error) {
	budget := cell.DefaultDictWalkBudget
	return LoadShardsFromHashesWithBudget(shardHashes, skipPruned, &budget)
}

// LoadShardsFromHashesWithBudget shares the visit budget across the workchain dictionary and all shard trees.
func LoadShardsFromHashesWithBudget(shardHashes *cell.Dictionary, skipPruned bool, budget *cell.DictWalkBudget) (shards []*BlockIDExt, err error) {
	if shardHashes == nil {
		return []*BlockIDExt{}, nil
	}

	// Charge all workchain entries before walking their shard trees. Only
	// the trees may skip pruned branches, never the workchain dictionary.
	type shardTree struct {
		workchain [4]byte
		value     cell.Slice
	}
	var first [1]shardTree
	trees := first[:0]
	err = shardHashes.ForEachRawWithBudget(budget, false, func(key []byte, value cell.Slice) error {
		tree := shardTree{value: value}
		copy(tree.workchain[:], key)
		trees = append(trees, tree)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to load shard hashes dict: %w", err)
	}
	if bits := shardHashes.GetKeySize(); bits < 32 && len(trees) != 0 {
		return nil, fmt.Errorf("failed to load workchain: %w", cell.ErrNotEnoughData(int(bits), 32))
	}

	for _, tree := range trees {
		workchain := int32(binary.BigEndian.Uint32(tree.workchain[:]))
		binTreeRef, err := tree.value.LoadRef()
		if err != nil {
			return nil, fmt.Errorf("failed to load bin tree ref: %w", err)
		}

		var binTree tlb.BinTree
		if err = tlb.LoadFromCellAsProof(&binTree, binTreeRef); err != nil {
			return nil, fmt.Errorf("load BinTree err: %w", err)
		}

		if err = binTree.WalkWithBudget(budget, func(key *cell.Cell, value *cell.Cell) error {
			if skipPruned && value.GetType() != cell.OrdinaryCellType {
				// in case of split we have list with only needed shard,
				// and pruned branch for others.
				return nil
			}

			shardID, err := shardFromBinTreeKey(key)
			if err != nil {
				return err
			}

			loader, err := value.BeginParse()
			if err != nil {
				return fmt.Errorf("load ShardDesc err: %w", err)
			}

			ab, err := loader.LoadUInt(4)
			if err != nil {
				return fmt.Errorf("load ShardDesc magic err: %w", err)
			}

			switch ab {
			case 0xa:
				var shardDesc tlb.ShardDesc
				if err = tlb.LoadFromCell(&shardDesc, loader, true); err != nil {
					return fmt.Errorf("load ShardDesc err: %w", err)
				}
				shards = append(shards, &BlockIDExt{
					Workchain: workchain,
					Shard:     shardID,
					SeqNo:     shardDesc.SeqNo,
					RootHash:  shardDesc.RootHash,
					FileHash:  shardDesc.FileHash,
				})
			case 0xb:
				var shardDesc tlb.ShardDescB
				if err = tlb.LoadFromCell(&shardDesc, loader, true); err != nil {
					return fmt.Errorf("load ShardDescB err: %w", err)
				}
				shards = append(shards, &BlockIDExt{
					Workchain: workchain,
					Shard:     shardID,
					SeqNo:     shardDesc.SeqNo,
					RootHash:  shardDesc.RootHash,
					FileHash:  shardDesc.FileHash,
				})
			default:
				return fmt.Errorf("wrong ShardDesc magic: %x", ab)
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return
}

func shardFromBinTreeKey(key *cell.Cell) (int64, error) {
	if key == nil {
		return 0, fmt.Errorf("shard key is nil")
	}

	shard := tlb.ShardID(uint64(1) << 63)
	loader, err := key.BeginParse()
	if err != nil {
		return 0, fmt.Errorf("failed to load shard key: %w", err)
	}

	for loader.BitsLeft() > 0 {
		if uint64(shard)&1 != 0 {
			return 0, fmt.Errorf("shard key is too deep")
		}

		bit, err := loader.LoadUInt(1)
		if err != nil {
			return 0, fmt.Errorf("failed to load shard key bit: %w", err)
		}
		shard = shard.GetChild(bit == 0)
	}

	return int64(shard), nil
}

// GetBlockProof - gets proof chain for the block
func (c *APIClient) GetBlockProof(ctx context.Context, known, target *BlockIDExt) (*PartialBlockProof, error) {
	var resp tl.Serializable
	err := c.client.QueryLiteserver(ctx, GetBlockProof{
		Mode:        1,
		KnownBlock:  known,
		TargetBlock: target,
	}, &resp)
	if err != nil {
		return nil, err
	}

	switch t := resp.(type) {
	case PartialBlockProof:
		return &t, nil
	case LSError:
		return nil, t
	}
	return nil, errUnexpectedResponse(resp)
}

func GetParentBlocks(h *tlb.BlockHeader) ([]*BlockIDExt, error) {
	if h.PrevRef.Pruned {
		// the prev references were pruned away in the Merkle proof this header
		// was parsed from, there is no parent data to return
		return nil, fmt.Errorf("prev block references are pruned in this block header proof")
	}

	var parents []*BlockIDExt
	workchain, shard := tlb.ConvertShardIdentToShard(h.Shard)

	if !h.AfterMerge && !h.AfterSplit {
		return []*BlockIDExt{{
			Workchain: workchain,
			SeqNo:     h.PrevRef.Prev1.SeqNo,
			RootHash:  h.PrevRef.Prev1.RootHash,
			FileHash:  h.PrevRef.Prev1.FileHash,
			Shard:     int64(shard),
		}}, nil
	} else if !h.AfterMerge && h.AfterSplit {
		return []*BlockIDExt{{
			Workchain: workchain,
			SeqNo:     h.PrevRef.Prev1.SeqNo,
			RootHash:  h.PrevRef.Prev1.RootHash,
			FileHash:  h.PrevRef.Prev1.FileHash,
			Shard:     int64(tlb.ShardParent(shard)),
		}}, nil
	}

	if h.PrevRef.Prev2 == nil {
		return nil, fmt.Errorf("must be 2 parent blocks after merge")
	}
	parents = append(parents, &BlockIDExt{
		Workchain: workchain,
		SeqNo:     h.PrevRef.Prev1.SeqNo,
		RootHash:  h.PrevRef.Prev1.RootHash,
		FileHash:  h.PrevRef.Prev1.FileHash,
		Shard:     int64(tlb.ShardChild(shard, true)),
	})
	parents = append(parents, &BlockIDExt{
		Workchain: workchain,
		SeqNo:     h.PrevRef.Prev2.SeqNo,
		RootHash:  h.PrevRef.Prev2.RootHash,
		FileHash:  h.PrevRef.Prev2.FileHash,
		Shard:     int64(tlb.ShardChild(shard, false)),
	})
	return parents, nil
}
