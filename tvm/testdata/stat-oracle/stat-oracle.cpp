// Drives block::Account/Transaction exactly like Collator::create_ordinary_transaction /
// ValidateQuery::check_one_transaction for one account.
// argv[1] = collate | validate
//
// Built inside a checkout of the C++ node; crypto/CMakeLists.txt needs
//   add_executable(stat-oracle <this file>)
//   target_link_libraries(stat-oracle PUBLIC ton_db ton_crypto ton_block)
//
// stdin holds "key value" lines: config, now, lt, seed, addr, account, dict,
// force_dict and one msg per transaction, with cells as base64 BoCs. collate
// takes the full account and prints the transactions and the proofs the C++
// collator would ship; validate takes such proofs in account and dict.
#include <iostream>
#include <sstream>
#include <map>
#include "block/block.h"
#include "block/block-auto.h"
#include "block/block-parse.h"
#include "block/transaction.h"
#include "block/mc-config.h"
#include "vm/boc.h"
#include "vm/cells/MerkleProof.h"
#include "vm/cellslice.h"
#include "vm/vm.h"
#include "td/utils/base64.h"
#include "td/utils/logging.h"

using td::Ref;
using Tr = block::transaction::Transaction;

static Ref<vm::Cell> boc(const std::string& s) {
  return vm::std_boc_deserialize(td::base64_decode(s).move_as_ok()).move_as_ok();
}
static std::string b64(Ref<vm::Cell> c) {
  return td::base64_encode(vm::std_boc_serialize(c, 0).move_as_ok());
}

struct Dict {
  vm::MerkleProofBuilder mpb;
  vm::ProofStorageStat proof_stat;
  std::vector<Ref<vm::Cell>> storage_stat_updates;
  bool inited = false, add_to_collated_data = false;
};

int main(int argc, char** argv) {
  SET_VERBOSITY_LEVEL(argc > 2 ? 5 : 0);
  bool collate = std::string(argv[1]) == "collate";
  std::map<std::string, std::string> kv;
  std::vector<Ref<vm::Cell>> msgs;
  std::string line;
  while (std::getline(std::cin, line)) {
    auto p = line.find(' ');
    if (p == std::string::npos) {
      continue;
    }
    auto k = line.substr(0, p), v = line.substr(p + 1);
    if (k == "msg") {
      msgs.push_back(boc(v));
    } else {
      kv[k] = v;
    }
  }
  vm::init_vm().ensure();
  ton::UnixTime now = (ton::UnixTime)std::stoull(kv["now"]);
  ton::LogicalTime lt = std::stoull(kv["lt"]);
  td::Bits256 addr;
  CHECK(addr.from_hex(kv["addr"]) == 256);
  auto config = block::Config::unpack_config(boc(kv["config"]), td::Bits256::zero(),
                                             block::Config::needWorkchainInfo | block::Config::needSpecialSmc |
                                                 block::Config::needCapabilities)
                    .move_as_ok();
  Ref<vm::Cell> old_mparams;
  std::vector<block::StoragePrices> storage_prices;
  block::StoragePhaseConfig storage_cfg{&storage_prices};
  block::ComputePhaseConfig compute_cfg;
  block::ActionPhaseConfig action_cfg;
  block::SerializeConfig ser_cfg;
  td::RefInt256 f1, f2;
  td::BitArray<256> rand_seed;
  CHECK(rand_seed.from_hex(kv["seed"]) == 256);
  block::FetchConfigParams::fetch_config_params(*config, {}, &old_mparams, &storage_prices, &storage_cfg, &rand_seed,
                                                &compute_cfg, &action_cfg, &ser_cfg, &f1, &f2, 0, now)
      .ensure();
  compute_cfg.libraries = std::make_unique<vm::Dictionary>(256);

  vm::ProofStorageStat collated;
  Dict dict;
  Dict* cur = nullptr;
  // Collator::on_cell_loaded
  auto on_loaded = [&](const vm::LoadedCell& c, bool& repeat) {
    auto ctx = block::StorageStatCalculationContext::get();
    bool in_stat = ctx && ctx->calculating_storage_stat() && cur;
    vm::ProofStorageStat* stat = in_stat ? &cur->proof_stat : &collated;
    repeat = in_stat;
    stat->add_loaded_cell(c.data_cell, static_cast<td::uint8>(c.effective_level));
  };
  vm::MerkleProofBuilder state_mpb;
  Ref<vm::Cell> shard_root, orig_root = boc(kv["account"]);
  if (collate) {
    state_mpb = vm::MerkleProofBuilder(orig_root);
    state_mpb.set_cell_load_callback(on_loaded);
    shard_root = state_mpb.root();
  } else {
    shard_root = vm::MerkleProof::virtualize(orig_root).move_as_ok();
  }
  int i = 0;
  try {
    block::Account acc{0, addr.cbits()};
    if (!acc.unpack(vm::load_cell_slice_ref(shard_root), now, false)) {
      std::cout << "ERR unpack\n";
      return 0;
    }
    acc.block_lt = lt - lt % 1000000;
    if (acc.storage_dict_hash) {
      if (collate) {
        // Collator::init_account_storage_dict, as with a cache hit
        block::Account acc2{0, addr.cbits()};
        CHECK(acc2.unpack(vm::load_cell_slice_ref(orig_root), now, false));
        dict.mpb = vm::MerkleProofBuilder(acc2.compute_account_storage_dict().move_as_ok());
        dict.mpb.set_cell_load_callback(on_loaded);
        dict.inited = true;
        cur = &dict;
        acc.init_account_storage_stat(dict.mpb.root()).ensure();
      } else if (kv.count("dict")) {
        // ValidateQuery::CheckAccountTxs::unpack_account
        auto S = acc.init_account_storage_stat(vm::MerkleProof::virtualize(boc(kv["dict"])).move_as_ok());
        if (S.is_error()) {
          std::cout << "ERR bind " << S.to_string() << "\n";
          return 0;
        }
      }
    }
    for (auto& msg : msgs) {
      ton::LogicalTime tlt = std::max(lt, acc.last_trans_end_lt_);
      auto trs = std::make_unique<Tr>(acc, Tr::tr_ord, tlt, now, msg);
      auto fail = [&](const char* s) {
        std::cout << "ERR " << i << " " << s << "\n";
        return 0;
      };
      auto mcs = vm::load_cell_slice(msg);
      bool external = block::gen::t_CommonMsgInfo.get_tag(mcs);
      if (!trs->unpack_input_msg(false, &action_cfg)) return fail("unpack_input_msg");
      if (trs->bounce_enabled) {
        if (!trs->prepare_storage_phase(storage_cfg, true)) return fail("storage");
        if (!external && !trs->prepare_credit_phase()) return fail("credit");
      } else {
        if (!external && !trs->prepare_credit_phase()) return fail("credit");
        if (!trs->prepare_storage_phase(storage_cfg, true, !external)) return fail("storage");
      }
      if (!trs->prepare_compute_phase(compute_cfg)) return fail("compute");
      if (trs->compute_phase->success && !trs->prepare_action_phase(action_cfg)) return fail("action");
      if (trs->bounce_enabled &&
          (!trs->compute_phase->success || trs->action_phase->state_exceeds_limits || trs->action_phase->bounce) &&
          !trs->prepare_bounce_phase(action_cfg))
        return fail("bounce");
      if (!trs->serialize(ser_cfg)) return fail("serialize");
      auto root = trs->commit(acc);
      if (root.is_null()) return fail("commit");
      for (auto& c : trs->storage_stat_updates) {
        if (c.not_null()) dict.storage_stat_updates.push_back(c);
      }
      std::cout << "TX " << i << " " << root->get_hash().to_hex() << " state=" << acc.total_state->get_hash().to_hex()
                << " status=" << acc.status << " cells=" << acc.storage_used.cells
                << " dict=" << (acc.storage_dict_hash ? acc.storage_dict_hash.value().to_hex() : "-")
                << " lt=" << acc.last_trans_lt_ << " exit=" << trs->compute_phase->exit_code
                << " act=" << (trs->action_phase ? trs->action_phase->result_code : -100) << "\n";
      ++i;
    }
  } catch (vm::VmVirtError& e) {
    std::cout << "ERR " << i << " VmVirtError " << e.get_msg() << "\n";
    return 0;
  } catch (vm::VmError& e) {
    std::cout << "ERR " << i << " VmError " << e.get_msg() << "\n";
    return 0;
  }
  if (!collate) {
    std::cout << "OK\n";
    return 0;
  }
  // Collator::process_account_storage_dict
  bool force_dict = kv.count("force_dict");
  if (dict.inited && !dict.storage_stat_updates.empty()) {
    td::HashSet<vm::CellHash> visited;
    bool calc = true;
    td::int64 diff = 0;
    vm::Dictionary original_dict{dict.mpb.original_root(), 256};
    std::function<bool(const Ref<vm::Cell>&)> dfs = [&](const Ref<vm::Cell>& cell) -> bool {
      if (cell.is_null() || !visited.emplace(cell->get_hash()).second) {
        return true;
      }
      auto loaded_cell = cell->load_cell().move_as_ok();
      if (original_dict.lookup(cell->get_hash().bits(), 256).not_null()) {
        if (calc) {
          switch (collated.get_cell_status(cell->get_hash())) {
            case vm::ProofStorageStat::c_none:
              diff += vm::ProofStorageStat::estimate_serialized_size(loaded_cell.data_cell);
              break;
            case vm::ProofStorageStat::c_prunned:
              diff -= vm::ProofStorageStat::estimate_prunned_size(loaded_cell.data_cell->get_level_mask());
              diff += vm::ProofStorageStat::estimate_serialized_size(loaded_cell.data_cell);
              break;
            case vm::ProofStorageStat::c_loaded:
              break;
          }
          if (diff > (td::int64)dict.proof_stat.estimate_proof_size()) {
            return false;
          }
        } else {
          collated.add_loaded_cell(loaded_cell.data_cell, static_cast<td::uint8>(loaded_cell.effective_level));
        }
      }
      vm::CellSlice cs{std::move(loaded_cell.data_cell)};
      for (unsigned j = 0; j < cs.size_refs(); ++j) {
        if (!dfs(cs.prefetch_ref(j))) {
          return false;
        }
      }
      return true;
    };
    bool too_big = false;
    // state_usage_tree_->set_ignore_loads(true)
    state_mpb.set_cell_load_callback([](const vm::LoadedCell&, bool&) {});
    for (const auto& cell : dict.storage_stat_updates) {
      if (!dfs(cell)) {
        too_big = true;
        break;
      }
    }
    if (too_big || force_dict) {
      dict.add_to_collated_data = true;
      collated.add_loaded_cells(dict.proof_stat);
    } else {
      calc = false;
      visited.clear();
      for (const auto& cell : dict.storage_stat_updates) {
        CHECK(dfs(cell));
      }
    }
    std::cout << "SIZES state_diff=" << diff << " dict=" << dict.proof_stat.estimate_proof_size() << "\n";
  }
  auto prune = [&](const Ref<vm::Cell>& c) { return !collated.is_loaded(c->get_hash()); };
  std::cout << "ACCOUNT " << b64(vm::MerkleProof::generate(orig_root, prune).move_as_ok()) << "\n";
  if (dict.add_to_collated_data) {
    std::cout << "DICT " << b64(vm::MerkleProof::generate(dict.mpb.original_root(), prune).move_as_ok()) << "\n";
  }
  std::cout << "OK\n";
  return 0;
}
