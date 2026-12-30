package tlb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// FindTransaction follows the account and LT keys of a verified block. The
// account ID is relative to the block's workchain. A missing account or LT
// returns [cell.ErrNoSuchKeyInDict].
func (b *Block) FindTransaction(account [32]byte, lt uint64) (*Transaction, error) {
	accounts, err := b.accountBlockDict()
	if err != nil {
		return nil, err
	}

	var value cell.Slice
	root := accounts.AsCell().AsAugDict(256, AugShardAccountBlocks{})
	if err = root.LoadValueByBytesKeyInto(account[:], &value); err != nil {
		return nil, err
	}

	if err = loadAccountBlockHeader(&value, account); err != nil {
		return nil, err
	}
	raw, err := findBlockTransactionRef(&value, lt)
	if err != nil {
		return nil, err
	}
	var tx Transaction
	if err = Parse(&tx, raw); err != nil {
		return nil, fmt.Errorf("failed to load tx from cell: %w", err)
	}
	if tx.LT != lt || !bytes.Equal(tx.AccountAddr, account[:]) {
		return nil, errors.New("transaction key mismatch")
	}

	tx.Hash = raw.Hash(0)
	return &tx, nil
}

func findBlockTransactionRef(value *cell.Slice, lt uint64) (*cell.Cell, error) {
	// A long 64-bit leaf without extra currencies has two references,
	// the transaction and the account update. Keep the general reader for
	// traced trees, alternate encodings and incomplete nodes.
	if value.RefsNum() == 2 && value.Trace() == nil && !value.RawCell().IsVirtualized() && value.BitsLeft() >= 78 {
		high := value.PreloadUInt64Padded()
		if high>>55 == 0b10_1000000 {
			probe := *value
			probe.SkipFirst(64, 0)
			word := probe.PreloadUInt64Padded()
			rest := word >> 48
			found := high<<9 | uint64(rest>>7)
			off := 13 + uint((rest>>3)&15)*8
			var ok bool
			if off < 64 {
				ok = off < probe.BitsLeft() && word>>((63-off)&63)&1 == 0
			} else {
				bit, err := probe.BitAt(off)
				ok = err == nil && bit == 0
			}
			if ok {
				raw, err := value.PeekRefCell()
				// Match the prefix reader's reference and depth checks
				// without finalizing and hashing a temporary root.
				var guard cell.Builder
				if err == nil && guard.StoreRef(raw) == nil {
					if found != lt {
						return nil, cell.ErrNoSuchKeyInDict
					}
					return raw, nil
				}
			}
		}
	}
	txs, err := loadAccountTransactions(value)
	if err != nil {
		return nil, err
	}
	if err = txs.LoadValueByUintKeyInto(lt, value); err != nil {
		return nil, err
	}

	raw, err := value.LoadRefCell()
	if err != nil {
		return nil, fmt.Errorf("failed to load tx ref: %w", err)
	}
	return raw, nil
}

func loadAccountBlockHeader(value *cell.Slice, account [32]byte) error {
	tag, err := value.LoadUInt(4)
	if err != nil {
		return fmt.Errorf("failed to load account block tag: %w", err)
	}
	if tag != 5 {
		return fmt.Errorf("invalid account block tag %d", tag)
	}

	var addr [32]byte
	if err = value.LoadSliceInto(addr[:], 256); err != nil {
		return fmt.Errorf("failed to load account block address: %w", err)
	}
	if addr != account {
		return errors.New("account block key mismatch")
	}
	return nil
}

func loadAccountTransactions(value *cell.Slice) (*AccountTransactionsAugDict, error) {
	var txs AccountTransactionsAugDict
	if err := txs.LoadFromCell(value); err != nil {
		return nil, fmt.Errorf("failed to load account transactions: %w", err)
	}
	if _, err := value.LoadRefCell(); err != nil {
		return nil, fmt.Errorf("failed to load account state update: %w", err)
	}
	return &txs, nil
}

// WalkTransactionCells visits original transaction cells of a verified block
// in account and LT order without parsing their contents. For just the header,
// state hashes and inbound message, parse a [TransactionLean] in visit. In a
// block taken from a proof, the transaction hash is tx.HashKeyAt(0).
func (b *Block) WalkTransactionCells(visit func(account [32]byte, lt uint64, tx *cell.Cell) error) error {
	budget := cell.DefaultDictWalkBudget
	return b.WalkTransactionCellsWithBudget(&budget, visit)
}

// WalkTransactionCellsWithBudget shares the visit budget across both dictionary
// levels. A callback error stops the walk immediately. A later error can leave
// the caller with partial results.
func (b *Block) WalkTransactionCellsWithBudget(budget *cell.DictWalkBudget, visit func(account [32]byte, lt uint64, tx *cell.Cell) error) error {
	accounts, err := b.accountBlockDict()
	if err != nil {
		return err
	}

	return accounts.ForEachRawWithBudget(budget, false, func(key []byte, value cell.Slice) error {
		if err := skipCurrencyCollectionBoundary(&value); err != nil {
			return fmt.Errorf("failed to load account block fees: %w", err)
		}

		account := [32]byte(key)
		if err := loadAccountBlockHeader(&value, account); err != nil {
			return err
		}

		if hasInlineTransaction(&value) {
			lt, raw, err := loadInlineTransaction(&value, budget)
			if err != nil {
				return err
			}
			return visit(account, lt, raw)
		}

		// Forks and alternate label encodings use the regular HashmapAug reader.
		txs, err := loadAccountTransactions(&value)
		if err != nil {
			return err
		}
		return txs.RootCell().AsDict(64).ForEachRawWithBudget(budget, false, func(k []byte, item cell.Slice) error {
			raw, err := loadBlockTransactionRef(&item)
			if err != nil {
				return err
			}
			return visit(account, binary.BigEndian.Uint64(k), raw)
		})
	})
}

// Most accounts have one transaction. A long label with all 64 key bits
// identifies an inline leaf, so no synthetic root needs hashing.
func hasInlineTransaction(value *cell.Slice) bool {
	prefix, err := value.PreloadUInt(9)
	return err == nil && prefix == 0b10_1000000
}

// loadInlineTransaction reads the rest of an account block accepted by
// hasInlineTransaction and charges its only dictionary node to budget.
func loadInlineTransaction(value *cell.Slice, budget *cell.DictWalkBudget) (uint64, *cell.Cell, error) {
	if err := budget.Visit(); err != nil {
		return 0, nil, err
	}

	if err := value.SkipBits(9); err != nil {
		return 0, nil, err
	}
	lt, err := value.LoadUInt(64)
	if err != nil {
		return 0, nil, err
	}

	raw, err := loadBlockTransactionRef(value)
	if err != nil {
		return 0, nil, err
	}
	if _, err = value.LoadRefCell(); err != nil {
		return 0, nil, fmt.Errorf("failed to load account state update: %w", err)
	}
	return lt, raw, nil
}

func loadBlockTransactionRef(value *cell.Slice) (*cell.Cell, error) {
	if err := skipCurrencyCollectionBoundary(value); err != nil {
		return nil, fmt.Errorf("failed to load tx fees: %w", err)
	}
	raw, err := value.LoadRefCell()
	if err != nil {
		return nil, fmt.Errorf("failed to load tx ref: %w", err)
	}
	return raw, nil
}

// ErrNoLocalTransaction means the block has a message descriptor but no
// transaction at this end of the route, e.g. for a transit message.
var ErrNoLocalTransaction = errors.New("message descriptor has no local transaction")

// FindMessageReceiver returns the original receiving transaction cell from
// InMsgDescr in a verified block. Use the full message cell hash, including
// its original encoding. A missing descriptor returns [cell.ErrNoSuchKeyInDict],
// while a non-local descriptor returns [ErrNoLocalTransaction]. In a block
// taken from a proof, the hash of the returned cell is its HashKeyAt(0).
func (b *Block) FindMessageReceiver(hash cell.Hash) (*cell.Cell, error) {
	if b.Extra == nil || b.Extra.InMsgDesc == nil {
		return nil, errors.New("block has no InMsgDescr")
	}

	var value cell.Slice
	if err := loadMessageDescriptor(b.Extra.InMsgDesc, hash, AugInMsgDescr{}, &value); err != nil {
		return nil, err
	}

	tag, err := value.LoadUInt(3)
	if err != nil {
		return nil, fmt.Errorf("failed to load in msg tag: %w", err)
	}
	switch tag {
	case 0b000, 0b011, 0b100: // ext, imm, fin
	case 0b001:
		suffix, err := value.LoadUInt(2)
		if err != nil {
			return nil, fmt.Errorf("failed to load deferred in msg tag: %w", err)
		}
		switch suffix {
		case 0: // deferred_fin
		case 1: // deferred_tr
			return nil, ErrNoLocalTransaction
		default:
			return nil, fmt.Errorf("unknown deferred in msg tag %b", 0b00100|suffix)
		}
	case 0b010:
		return nil, errors.New("msg_import_ihr is unsupported")
	default: // tr, discard_fin, discard_tr
		return nil, ErrNoLocalTransaction
	}
	return descriptorTransaction(&value, hash, tag == 0)
}

// FindMessageSender looks up the original sending transaction cell in
// OutMsgDescr with the same hash and error conventions as [Block.FindMessageReceiver].
func (b *Block) FindMessageSender(hash cell.Hash) (*cell.Cell, error) {
	if b.Extra == nil || b.Extra.OutMsgDesc == nil {
		return nil, errors.New("block has no OutMsgDescr")
	}

	var value cell.Slice
	if err := loadMessageDescriptor(b.Extra.OutMsgDesc, hash, AugOutMsgDescr{}, &value); err != nil {
		return nil, err
	}

	tag, err := preloadOutMsgTag(&value)
	if err != nil {
		return nil, err
	}
	switch tag {
	case 0b000, 0b001, 0b010, 0b10100: // ext, new, imm, new_defer
		return descriptorTransaction(&value, hash, tag == 0)
	case 0b011, 0b100, 0b111, 0b1100, 0b1101, 0b10101: // transit or dequeue
		return nil, ErrNoLocalTransaction
	default:
		return nil, fmt.Errorf("unknown out msg tag %b", tag)
	}
}

func loadMessageDescriptor(raw *cell.Cell, hash cell.Hash, aug cell.Augmentation, value *cell.Slice) error {
	var s cell.Slice
	if err := raw.BeginParseInto(&s); err != nil {
		return err
	}

	// Only the matching leaf needs its augmentation skipped. The root totals
	// and global-version-dependent fee rules aren't needed for this lookup.
	desc, err := s.LoadDict(256)
	if err != nil {
		return err
	}
	return desc.AsCell().AsAugDict(256, aug).LoadValueByBytesKeyInto(hash[:], value)
}

// Local descriptors store a message or its envelope first, then the transaction.
func descriptorTransaction(value *cell.Slice, hash cell.Hash, external bool) (*cell.Cell, error) {
	msg, err := value.LoadRefCell()
	if err != nil {
		return nil, fmt.Errorf("failed to load descriptor message: %w", err)
	}
	var s cell.Slice
	if !external {
		env, err := parseMsgEnvelopePrefix(msg, &s)
		if err != nil {
			return nil, err
		}
		msg = env.msg
	}
	// In a proof the message is usually pruned or has pruned children. Only
	// its level-0 hash is then the original one.
	if msg.HashKeyAt(0) != hash {
		return nil, errors.New("descriptor message hash mismatch")
	}

	tx, err := value.LoadRefCell()
	if err != nil {
		return nil, fmt.Errorf("failed to load descriptor transaction: %w", err)
	}
	if err = tx.BeginParseInto(&s); err != nil {
		return nil, err
	}
	tag, err := s.LoadUInt(4)
	if err != nil {
		return nil, fmt.Errorf("failed to load transaction magic: %w", err)
	}
	if tag != 0b0111 {
		return nil, fmt.Errorf("invalid transaction magic %b", tag)
	}
	return tx, nil
}
