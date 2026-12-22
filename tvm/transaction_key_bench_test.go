package tvm

import (
	"crypto/ed25519"
	"crypto/sha256"
	"fmt"
	"math/big"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	walletpkg "github.com/xssnick/tonutils-go/ton/wallet"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func useWalletKey(tb testing.TB, machine *TVM, key []byte) *TVM {
	tb.Helper()
	m, err := machine.WithEd25519PublicKey(key)
	if err != nil {
		tb.Fatal(err)
	}
	return m
}

func walletPublicKey(tb testing.TB, p *archiveReplay) []byte {
	tb.Helper()
	s := p.initial[p.trace[0].lane].State().StateInit.Data.MustBeginParse()
	if err := s.SkipBits(1 + 32 + 32); err != nil {
		tb.Fatal(err)
	}
	return s.MustLoadSlice(256)
}

type testWalletInputs struct {
	pub      ed25519.PublicKey
	account  *PreparedAccount
	messages []*PreparedMessage
	invalid  *PreparedMessage
}

// Freshly signed local inputs with the test-only seed from wallet_send_test.
// Generate all messages before timing. The archive is used for block config,
// never for access to a wallet or for transmitting a transaction.
func newWalletInputs(tb testing.TB, block *BlockContext) testWalletInputs {
	tb.Helper()
	return walletInputsForSeed(tb, block, walletSendTestSeed, scenarioCount)
}

func walletInputsForSeed(tb testing.TB, block *BlockContext, seed []byte, count int) testWalletInputs {
	tb.Helper()
	key := ed25519.NewKeyFromSeed(seed)
	pub := key.Public().(ed25519.PublicKey)
	cfg := walletpkg.ConfigV5R1Final{NetworkGlobalID: walletSendNetworkGlobalID, Workchain: 0}
	w, err := walletpkg.FromPrivateKeyWithOptions(key, cfg)
	if err != nil {
		tb.Fatal(err)
	}
	init, err := walletpkg.GetStateInit(pub, cfg, 0)
	if err != nil {
		tb.Fatal(err)
	}
	state := tlb.AccountState{IsValid: true, Address: w.WalletAddress(), AccountStorage: tlb.AccountStorage{
		Balance: tlb.FromNanoTONU(walletSendTestBalance), Status: tlb.AccountStatusActive, StateInit: init,
	}}
	storage, err := state.AccountStorage.ToCell()
	if err != nil {
		tb.Fatal(err)
	}
	usage, _, err := transactionComputeAccountStorageStat(storage, 0)
	if err != nil {
		tb.Fatal(err)
	}
	state.StorageInfo = tlb.StorageInfo{StorageUsed: tlb.StorageUsed{
		CellsUsed: new(big.Int).SetUint64(usage.cells), BitsUsed: new(big.Int).SetUint64(usage.bits),
	}, StorageExtra: tlb.StorageExtraNone{}, LastPaid: block.Now()}
	account, err := state.ToCell()
	if err != nil {
		tb.Fatal(err)
	}
	prepared, err := PrepareAccount(&tlb.ShardAccount{Account: account, LastTransHash: make([]byte, 32)}, state.Address)
	if err != nil {
		tb.Fatal(err)
	}
	inputs := testWalletInputs{pub: pub, account: prepared, messages: make([]*PreparedMessage, count)}
	id := walletpkg.V5R1ID{NetworkGlobalID: walletSendNetworkGlobalID}.Serialized()
	for i := range count + 1 {
		dst := walletpkg.SimpleMessage(walletSendTestAddr, tlb.FromNanoTONU(100_000_000+uint64(i)), cell.BeginCell().MustStoreUInt(uint64(i), 32).EndCell())
		actions, err := walletpkg.PackV5OutActions([]*walletpkg.Message{dst})
		if err != nil {
			tb.Fatal(err)
		}
		unsigned := cell.BeginCell().MustStoreUInt(0x7369676e, 32).MustStoreUInt(uint64(id), 32).
			MustStoreUInt(uint64(block.Now())+3600, 32).MustStoreUInt(0, 32).MustStoreBuilder(actions)
		sig := unsigned.EndCell().Sign(key)
		if i == count {
			sig[0] ^= 1
		}
		ext, err := tlb.ToCell(&tlb.ExternalMessage{DstAddr: state.Address, Body: unsigned.MustStoreSlice(sig, 512).EndCell()})
		if err != nil {
			tb.Fatal(err)
		}
		msg, err := PrepareMessage(ext)
		if err != nil {
			tb.Fatal(err)
		}
		if i == count {
			inputs.invalid = msg
		} else {
			inputs.messages[i] = msg
		}
	}
	return inputs
}

func TestWalletKeyParity(t *testing.T) {
	p := prepareArchive(t)
	root := p.trace[0]
	m := p.block.machine
	block := p.block.blockCtx
	inputs := newWalletInputs(t, block)
	machines := []*TVM{m, useWalletKey(t, m, inputs.pub), useWalletKey(t, m, walletPublicKey(t, p))}

	for i, machine := range machines {
		p.block.machine = machine
		if _, err := p.checkOne(0, p.initial[root.lane], root.message); err != nil {
			t.Fatal(err)
		}
		hash := sha256.New()
		unique := map[cell.Hash]bool{}
		for j, in := range inputs.messages {
			r, err := machine.EmulateTransaction(block, inputs.account, in, TransactionOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !r.Accepted || r.ExitCode != 0 || r.TransactionCell == nil || r.NextAccount == nil || len(r.OutMessages) != 1 {
				t.Fatalf("path %d input %d exit=%d accepted=%v gas=%d", i, j, r.ExitCode, r.Accepted, r.GasUsed)
			}
			unique[r.TransactionCell.HashKey()] = true
			hash.Write(r.TransactionCell.Hash())
			hash.Write(r.NextAccount.ShardAccount().Account.Hash())
			fmt.Fprintf(hash, "%d %d %d\n", r.GasUsed, r.Steps, r.ExitCode)
		}
		if len(unique) != scenarioCount {
			t.Fatal("expected distinct signed transactions")
		}
		if got := fmt.Sprintf("%x", hash.Sum(nil)); got != "a1e7cce156fe84a2f2947d7dc68daaf80014ed9e31f12e47954a4c74bbb02873" {
			t.Fatalf("path %d wallet digest %s", i, got)
		}
		bad, err := machine.EmulateTransaction(block, inputs.account, inputs.invalid, TransactionOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if bad.Accepted || bad.TransactionCell != nil || bad.ExitCode == 0 {
			t.Fatalf("accepted modified signature on path %d", i)
		}
	}
}

func BenchmarkWalletKey(b *testing.B) {
	p := prepareArchive(b)
	block := p.block.blockCtx
	root := p.trace[0]
	m := p.block.machine
	key := walletPublicKey(b, p)
	b.Run("Prepare", func(b *testing.B) {
		for b.Loop() {
			if _, err := m.WithEd25519PublicKey(key); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("SignedPrepared", func(b *testing.B) {
		p.block.machine = useWalletKey(b, m, key)
		for b.Loop() {
			if _, err := p.checkOne(0, p.initial[root.lane], root.message); err != nil {
				b.Fatal(err)
			}
		}
	})
	for _, prepared := range []bool{false, true} {
		name := "VarySignature"
		if prepared {
			name += "Prepared"
		}
		b.Run(name, func(b *testing.B) {
			inputs := newWalletInputs(b, block)
			machine := m
			if prepared {
				machine = useWalletKey(b, m, inputs.pub)
			}
			pos := 0
			for b.Loop() {
				res, err := machine.EmulateTransaction(block, inputs.account, inputs.messages[pos], TransactionOptions{})
				if err != nil || !res.Accepted || res.TransactionCell == nil || res.ExitCode != 0 {
					b.Fatalf("signed transaction failed: %v", err)
				}
				pos = (pos + 1) % len(inputs.messages)
			}
		})
	}
}
