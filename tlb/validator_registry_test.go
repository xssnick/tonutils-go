package tlb

import (
	"encoding/hex"
	"errors"
	"math/big"
	"os"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// Raw testnet config 46 and registry account data at masterchain seqno
// 99801159 (root_hash jrmuhoJV6aud90wDRubS4/ywsH9D6sNW1tMXYd7G+bA=).
func TestValidatorRegistryTestnet99801159(t *testing.T) {
	read := func(name, hash string) *cell.Cell {
		t.Helper()
		wire, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		root, err := cell.FromBOC(wire)
		if err != nil || hex.EncodeToString(root.Hash()) != hash {
			t.Fatalf("%s: %v", name, err)
		}
		return root
	}
	param := read("validator_registry_config_99801159.boc", "8ca0dbab632fac9d1deb3dbe36525b2a60fba83670003d41f0f250abb9b0c323")
	params := cell.NewDict(32)
	if err := params.SetIntKey(big.NewInt(46), cell.BeginCell().MustStoreRef(param).EndCell()); err != nil {
		t.Fatal(err)
	}
	cfg, err := (BlockchainConfig{Root: params.AsCell()}).GetValidatorRegistryConfig()
	if err != nil {
		t.Fatal(err)
	}
	current, ok := cfg.Config.(ValidatorRegistryConfigV2)
	if !ok || hex.EncodeToString(current.ContractAddress) != "181331200204551f76b0557812b4aea28b45fe02513c6c36695d515345e23d57" ||
		current.VotingTimeout != 3600 || current.VotingPrice.Nano().Uint64() != 10000000000 ||
		current.NodeUpdatePeriod != 600 || len(current.NewCodeHash) != 0 {
		t.Fatalf("unexpected role registry config: %+v", current)
	}
	for index, threshold := range []uint16{6667, 3333} {
		value, err := current.Roles.LoadValueByUintKey(uint64(index))
		if err != nil {
			t.Fatal(err)
		}
		var role ValidatorRegistryRoleConfig
		if err := LoadFromCell(&role, value); err != nil {
			t.Fatal(err)
		}
		if err := role.Validate(); err != nil || role.ThresholdAdd != threshold || role.ThresholdRemove != threshold || role.MaxNodes != 100 {
			t.Fatalf("role %d: %+v, %v", index, role, err)
		}
	}
	encoded, err := ToCell(cfg)
	if err != nil || encoded.HashKey() != param.HashKey() {
		t.Fatalf("config round-trip: %v", err)
	}

	data := read("validator_registry_storage_99801159.boc", "a83411ed173d9c1f17b3948b5b7dad48c682047084fedd87c6b7294cf04ec9b2")
	var storage ValidatorRegistryStorageV2
	if err := Parse(&storage, data); err != nil {
		t.Fatal(err)
	}
	if storage.LastValidatorSetUpdateSeqno != 99798796 || !storage.Votings.IsEmpty() || !storage.VotingsGC.IsEmpty() {
		t.Fatalf("unexpected registry storage: %+v", storage)
	}
	var extra ValidatorRegistryStorageExtra
	if err := Parse(&extra, storage.Extra); err != nil {
		t.Fatal(err)
	}
	var sets ValidatorRegistryValidatorSets
	if err := Parse(&sets, extra.CurrentValidatorSets); err != nil || sets.Current == nil {
		t.Fatalf("current validator set: %v", err)
	}
	encoded, err = ToCell(&sets)
	if err != nil || encoded.HashKey() != extra.CurrentValidatorSets.HashKey() {
		t.Fatalf("validator sets round-trip: %v", err)
	}
	var total int
	var counts [2]uint64
	err = storage.Nodes.ForEachBorrowed(false, false, func(item cell.DictItemView) error {
		var node ValidatorRegistryNode
		if err := LoadFromCell(&node, &item.Value); err != nil {
			return err
		}
		total++
		for bit := range counts {
			if node.Roles&(uint32(1)<<bit) != 0 {
				counts[bit]++
			}
		}
		return nil
	})
	if err != nil || total != 34 || counts != [2]uint64{2, 20} {
		t.Fatalf("role counts %v, total %d: %v", counts, total, err)
	}
	for i, want := range counts {
		value, err := extra.NodesCountByRole.LoadValueByUintKey(uint64(i))
		if err != nil || value.MustLoadUInt(32) != want {
			t.Fatalf("counters for role %d: %v", i, err)
		}
	}
	encoded, err = ToCell(&storage)
	if err != nil || encoded.HashKey() != data.HashKey() {
		t.Fatalf("storage round-trip: %v", err)
	}
}

func TestValidatorRegistryConfigLegacyAndInvalid(t *testing.T) {
	dict := cell.NewDict(32)
	param := cell.BeginCell().MustStoreUInt(0x3601163e, 32).MustStoreSlice(make([]byte, 32), 256).MustStoreUInt(6, 32).MustStoreBoolBit(false).EndCell()
	put := func(id int64, value *cell.Cell) {
		t.Helper()
		if err := dict.SetIntKey(big.NewInt(id), cell.BeginCell().MustStoreRef(value).EndCell()); err != nil {
			t.Fatal(err)
		}
	}
	put(8, param)
	if _, err := (BlockchainConfig{Root: dict.AsCell()}).GetValidatorRegistryConfig(); !errors.Is(err, ErrBlockchainConfigParamAbsent) {
		t.Fatalf("absent registry parameter: %v", err)
	}
	put(46, param)
	cfg, err := (BlockchainConfig{Root: dict.AsCell()}).GetValidatorRegistryConfig()
	if err != nil || cfg.Config.(ValidatorRegistryConfigV1).MaxCollatorsPerValidator != 6 {
		t.Fatalf("legacy config: %v %v", cfg, err)
	}
	bad, err := ToCell(&ValidatorRegistryConfigV2{ContractAddress: make([]byte, 32), NodeUpdatePeriod: 1})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []*cell.Cell{bad, cell.BeginCell().MustStoreBuilder(param.ToBuilder()).MustStoreBoolBit(true).EndCell()} {
		put(46, raw)
		if _, err := (BlockchainConfig{Root: dict.AsCell()}).GetValidatorRegistryConfig(); err == nil {
			t.Fatal("invalid registry config accepted")
		}
	}
}
