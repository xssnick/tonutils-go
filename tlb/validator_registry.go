package tlb

import (
	"fmt"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func init() {
	Register(ValidatorRegistryConfigV1{})
	Register(ValidatorRegistryConfigV2{})
}

// ValidatorRegistryConfig contains the legacy per-validator or role-based
// configuration. The deployed contract can change independently of this tag.
type ValidatorRegistryConfig struct {
	Config any `tlb:"[ValidatorRegistryConfigV1,ValidatorRegistryConfigV2]"`
}

type ValidatorRegistryConfigV1 struct {
	_                        Magic  `tlb:"#3601163e"`
	ContractAddress          []byte `tlb:"bits 256"`
	MaxCollatorsPerValidator uint32 `tlb:"## 32"`
	NewCodeHash              []byte `tlb:"maybe bits 256"`
}

type ValidatorRegistryConfigV2 struct {
	_                Magic            `tlb:"#3601163f"`
	ContractAddress  []byte           `tlb:"bits 256"`
	NewCodeHash      []byte           `tlb:"maybe bits 256"`
	Roles            *cell.Dictionary `tlb:"dict 5"`
	VotingTimeout    uint32           `tlb:"## 32"`
	VotingPrice      Coins            `tlb:"."`
	NodeUpdatePeriod uint32           `tlb:"## 32"`
}

type ValidatorRegistryRoleConfig struct {
	_               Magic  `tlb:"#e19f2d29"`
	ThresholdAdd    uint16 `tlb:"## 16"`
	ThresholdRemove uint16 `tlb:"## 16"`
	MaxNodes        uint32 `tlb:"## 32"`
}

func (c ValidatorRegistryRoleConfig) Validate() error {
	if c.ThresholdAdd < 1 || c.ThresholdAdd > 10000 || c.ThresholdRemove < 1 || c.ThresholdRemove > 10000 {
		return fmt.Errorf("validator registry thresholds out of range: add %d, remove %d", c.ThresholdAdd, c.ThresholdRemove)
	}
	return nil
}

type ValidatorRegistryStorageV1 struct {
	_                        Magic            `tlb:"#9bc722a8"`
	Registry                 *cell.Dictionary `tlb:"dict 256"`
	LastCleanupKeyBlockSeqno uint32           `tlb:"## 32"`
}

type ValidatorRegistryValidator struct {
	_             Magic      `tlb:"#57766eec"`
	AllowUpdateAt uint32     `tlb:"## 32"`
	Entry         *cell.Cell `tlb:"maybe ^"`
}

type ValidatorRegistryStorageV2 struct {
	_                           Magic            `tlb:"#9bc722a9"`
	Nodes                       *cell.Dictionary `tlb:"dict 256"`
	Votings                     *cell.Dictionary `tlb:"dict 320"`
	VotingsGC                   *cell.Dictionary `tlb:"dict 352"`
	Extra                       *cell.Cell       `tlb:"^"`
	LastValidatorSetUpdateSeqno uint32           `tlb:"## 32"`
}

type ValidatorRegistryStorageExtra struct {
	_                    Magic            `tlb:"#c0c74297"`
	NodesCountByRole     *cell.Dictionary `tlb:"dict 5"`
	CurrentValidatorSets *cell.Cell       `tlb:"^"`
}

// ValidatorRegistryValidatorSets is AllValidatorSets in validator-registry.tolk.
type ValidatorRegistryValidatorSets struct {
	_        Magic      `tlb:"#ca4882d5"`
	Previous *cell.Cell `tlb:"maybe ^"`
	Current  *cell.Cell `tlb:"maybe ^"`
	Next     *cell.Cell `tlb:"maybe ^"`
}

type ValidatorRegistryNode struct {
	_                     Magic      `tlb:"#ac83c7be"`
	Roles                 uint32     `tlb:"## 32"`
	IsValidator           uint32     `tlb:"## 32"`
	AllowUpdateADNLNodeAt uint32     `tlb:"## 32"`
	ADNLNode              *cell.Cell `tlb:"maybe ^"`
}

type ValidatorRegistryVoting struct {
	_              Magic      `tlb:"#fb84df63"`
	EndsAt         uint32     `tlb:"## 32"`
	CreatedLT      uint64     `tlb:"## 64"`
	VotedWeight    uint64     `tlb:"## 64"`
	RequiredWeight uint64     `tlb:"## 64"`
	IsReverse      bool       `tlb:"bool"`
	Votes          *cell.Cell `tlb:"^"`
	ValidatorSet   *cell.Cell `tlb:"^"`
}

// ValidatorRegistryShardSet encodes the legacy binary shard mask. At depth
// zero its single bit applies to all shards.
type ValidatorRegistryShardSet struct {
	Depth uint8
	Mask  []byte
}

func (s *ValidatorRegistryShardSet) LoadFromCell(src *cell.Slice) error {
	depth, err := src.LoadUInt(4)
	if err != nil {
		return err
	}
	if depth > 8 {
		return fmt.Errorf("validator registry shard depth %d exceeds 8", depth)
	}
	mask, err := src.LoadSlice(uint(1) << depth)
	if err != nil {
		return err
	}
	s.Depth, s.Mask = uint8(depth), mask
	return nil
}

func (s ValidatorRegistryShardSet) ToCell() (*cell.Cell, error) {
	if s.Depth > 8 {
		return nil, fmt.Errorf("validator registry shard depth %d exceeds 8", s.Depth)
	}
	bits := uint(1) << s.Depth
	if len(s.Mask) != int((bits+7)/8) {
		return nil, fmt.Errorf("validator registry shard mask needs %d bits", bits)
	}
	return cell.BeginCell().MustStoreUInt(uint64(s.Depth), 4).MustStoreSlice(s.Mask, bits).EndCell(), nil
}

type ValidatorRegistryEntry struct {
	_                Magic                     `tlb:"#eae0b274"`
	Collators        *cell.Dictionary          `tlb:"dict 256"`
	MonitoringShards ValidatorRegistryShardSet `tlb:"."`
}

type ValidatorRegistryCollator struct {
	_                Magic                     `tlb:"#10364494"`
	MonitoringShards ValidatorRegistryShardSet `tlb:"."`
}

type ValidatorRegistryLegacyUpdate struct {
	_                 Magic      `tlb:"#fbd82b02"`
	LastKeyBlockSeqno uint32     `tlb:"## 32"`
	ValidatorSet      uint8      `tlb:"## 8"`
	ValidatorIndex    uint16     `tlb:"## 16"`
	ValidUntil        uint32     `tlb:"## 32"`
	NewEntry          *cell.Cell `tlb:"maybe ^"`
}

type ValidatorRegistryLegacySignedRequest struct {
	_         Magic                         `tlb:"#cdb9d286"`
	Signature []byte                        `tlb:"bits 512"`
	Request   ValidatorRegistryLegacyUpdate `tlb:"."`
}

type ValidatorRegistryLegacyCleanup struct {
	_ Magic `tlb:"#32b85a9b"`
}

type ValidatorRegistryNewVoting struct {
	_           Magic  `tlb:"#3b02088d"`
	ADNLID      []byte `tlb:"bits 256"`
	RolesAdd    uint32 `tlb:"## 32"`
	RolesRemove uint32 `tlb:"## 32"`
}

type ValidatorRegistryUpdateCode struct {
	_       Magic      `tlb:"#34bdaa6c"`
	NewCode *cell.Cell `tlb:"^"`
}

type ValidatorRegistryGCVotings struct {
	_     Magic  `tlb:"#6065837c"`
	Nonce uint64 `tlb:"## 64"`
}

type ValidatorRegistryUpdateValidatorSet struct {
	_     Magic  `tlb:"#5cf70d63"`
	Nonce uint64 `tlb:"## 64"`
}

type ValidatorRegistrySignedRequest struct {
	_         Magic      `tlb:"#17bbf84f"`
	Signature []byte     `tlb:"bits 512"`
	Request   *cell.Cell `tlb:"^"`
}

type ValidatorRegistryVote struct {
	_              Magic  `tlb:"#fcfffd3b"`
	ADNLID         []byte `tlb:"bits 256"`
	RolesAdd       uint32 `tlb:"## 32"`
	RolesRemove    uint32 `tlb:"## 32"`
	ValidatorIndex uint16 `tlb:"## 16"`
	CreatedLT      uint64 `tlb:"## 64"`
	ValidUntil     uint32 `tlb:"## 32"`
}

type ValidatorRegistryUpdateADNLNode struct {
	_           Magic      `tlb:"#dbcf8cf8"`
	ADNLIDFull  []byte     `tlb:"bits 256"`
	ValidUntil  uint32     `tlb:"## 32"`
	NewADNLNode *cell.Cell `tlb:"maybe ^"`
}
