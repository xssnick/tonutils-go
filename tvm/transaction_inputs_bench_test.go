package tvm

import (
	"fmt"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

type archivedInput struct {
	config, libraries, account, message []byte
	p                                   *archiveReplay
	n                                   int
}

func singleInput(p *archiveReplay, n int) archivedInput {
	in := p.trace[n]
	block := p.block.blockCtx
	return archivedInput{
		config:    block.Config().Root().ToBOC(),
		libraries: block.libraries[0].ToBOC(),
		account:   p.initial[in.lane].ShardAccountCell().ToBOC(),
		message:   in.message.Cell().ToBOC(), p: p, n: n,
	}
}

func (x archivedInput) inputs(stage string) (*BlockContext, *PreparedAccount, *PreparedMessage, error) {
	p := x.p
	ctx := p.block.blockCtx
	in := p.trace[x.n]
	account := p.initial[in.lane]
	if stage == "AllBOC" || stage == "ConfigCell" {
		config := ctx.Config().Root()
		libs := ctx.libraries[0]
		if stage == "AllBOC" {
			var err error
			config, err = cell.FromBOC(x.config)
			if err != nil {
				return nil, nil, nil, err
			}
			libs, err = cell.FromBOC(x.libraries)
			if err != nil {
				return nil, nil, nil, err
			}
		}
		cfg, err := PrepareBlockchainConfig(config)
		if err != nil {
			return nil, nil, nil, err
		}
		ctx, err = cfg.NewBlockContext(BlockOptions{Now: ctx.Now(), BlockLTUint64: ctx.BlockLTUint64(), RandSeed: p.block.block.Extra.RandSeed, Libraries: []*cell.Cell{libs}})
		if err != nil {
			return nil, nil, nil, err
		}
	}
	if stage == "AllBOC" || stage == "BlockReady" || stage == "ConfigCell" {
		root, err := cell.FromBOC(x.account)
		if err != nil {
			return nil, nil, nil, err
		}
		var state tlb.ShardAccount
		if err := tlb.Parse(&state, root); err != nil {
			return nil, nil, nil, err
		}
		account, err = PrepareAccount(&state, account.Address())
		if err != nil {
			return nil, nil, nil, err
		}
	}
	raw, err := cell.FromBOC(x.message)
	if err != nil {
		return nil, nil, nil, err
	}
	m, err := PrepareMessage(raw)
	return ctx, account, m, err
}

func (x archivedInput) run(machine *TVM, stage string) error {
	ctx, acc, m, err := x.inputs(stage)
	if err != nil {
		return err
	}
	in := x.p.trace[x.n]
	r, err := machine.EmulateTransaction(ctx, acc, m, in.tx.opts)
	if err != nil {
		return err
	}
	if r.TransactionCell == nil || r.TransactionCell.HashKey() != in.tx.cell.HashKey() || r.NextAccount.ShardAccount().Account.HashKey() != cell.Hash(in.tx.parsed.StateUpdate.NewHash) {
		return fmt.Errorf("unexpected result for %s transaction %d", stage, x.n)
	}
	return nil
}

func TestSingleInputs(t *testing.T) {
	p := prepareArchive(t)
	t.Logf("suspended addresses=%d", len(p.block.blockCtx.Config().suspended))
	for i := range 2 {
		in := singleInput(p, i)
		t.Logf("tx=%d bytes: config=%d libraries=%d account=%d message=%d", i, len(in.config), len(in.libraries), len(in.account), len(in.message))
		for _, stage := range []string{"AllBOC", "ConfigCell", "BlockReady", "AccountReady"} {
			if err := in.run(p.block.machine, stage); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func BenchmarkSingleInputs(b *testing.B) {
	p := prepareArchive(b)
	for i, name := range []string{"Signed", "Swap"} {
		x := singleInput(p, i)
		for _, stage := range []string{"AllBOC", "ConfigCell", "BlockReady", "AccountReady", "KeyReady"} {
			if i > 0 && stage == "KeyReady" {
				continue
			}
			b.Run(name+"/"+stage, func(b *testing.B) {
				m := p.block.machine
				if stage == "KeyReady" {
					m = useWalletKey(b, m, walletPublicKey(b, p))
				}
				for b.Loop() {
					if err := x.run(m, stage); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func BenchmarkExternalAcceptance(b *testing.B) {
	p := prepareArchive(b)
	in := p.trace[0]
	for _, name := range []string{"Plain", "Prepared"} {
		b.Run(name, func(b *testing.B) {
			m := p.block.machine
			if name == "Prepared" {
				m = useWalletKey(b, m, walletPublicKey(b, p))
			}
			for b.Loop() {
				ok, err := m.CheckExternalMessageAccepted(p.block.blockCtx, p.initial[in.lane], in.message, in.tx.opts)
				if err != nil || !ok {
					b.Fatalf("external ACCEPT check: accepted=%v, err=%v", ok, err)
				}
			}
		})
	}
}

func TestSuspendedArchive(t *testing.T) {
	p := prepareArchive(t)
	cfg := p.block.blockCtx.Config()
	bc := tlb.BlockchainConfig{Root: cfg.Root()}
	list, err := bc.GetSuspendedAddressList()
	if err != nil {
		t.Fatal(err)
	}
	items, err := list.Addresses.LoadAll()
	if err != nil || len(items) != len(cfg.suspended) {
		t.Fatalf("suspended count: %d / %d (%v)", len(items), len(cfg.suspended), err)
	}
	for _, item := range items {
		wc := item.Key.MustLoadInt(32)
		addr := address.NewAddress(0, byte(wc), item.Key.MustLoadSlice(256))
		if !cfg.isAddressSuspended(list.SuspendedUntil-1, addr) || cfg.isAddressSuspended(list.SuspendedUntil, addr) {
			t.Fatalf("unexpected suspension %s", addr.StringRaw())
		}
	}
}
