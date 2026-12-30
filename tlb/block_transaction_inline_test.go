package tlb

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestFindBlockTransactionInline(t *testing.T) {
	// Match the reference loader's complete failure as well as a hit.
	readTree := func(value cell.Slice, lt uint64) (*cell.Cell, error) {
		txs, err := loadAccountTransactions(&value)
		if err != nil {
			return nil, err
		}
		if err = txs.LoadValueByUintKeyInto(lt, &value); err != nil {
			return nil, err
		}
		raw, err := value.LoadRefCell()
		if err != nil {
			return nil, fmt.Errorf("failed to load tx ref: %w", err)
		}
		return raw, nil
	}
	traced := func(s cell.Slice, lt uint64, read func(cell.Slice, uint64) (*cell.Cell, error)) []byte {
		var events []byte
		var trace *cell.Trace
		trace = cell.NewTrace(cell.TraceHooks{
			OnLoad:   func(*cell.Cell) { events = append(events, 0xfe) },
			OnCreate: func() { events = append(events, 0xff) },
			OnChild:  func(i int) *cell.Trace { events = append(events, byte(i)); return trace },
		})
		s.SetTrace(trace)
		if _, err := read(s, lt); err != nil {
			t.Fatal(err)
		}
		return events
	}
	const key uint64 = 0xc800222233334444
	check := func(s cell.Slice, lt uint64, tag string) {
		t.Helper()
		want, e := readTree(s, lt)
		got, err := findBlockTransactionRef(&s, lt)
		if (err == nil) != (e == nil) || fmt.Sprint(e) != fmt.Sprint(err) || (want == nil) != (got == nil) || want != nil && got.HashKey() != want.HashKey() {
			t.Fatalf("%s LT %x bits %d refs %d, got %v want %v", tag, lt, s.BitsLeft(), s.RefsNum(), err, e)
		}
	}
	tx := cell.BeginCell().MustStoreUInt(key, 64).EndCell()
	update := cell.BeginCell().MustStoreUInt(1, 1).EndCell()
	currencies := cell.BeginCell().MustStoreUInt(0, 1).EndCell()
	for prefix := uint(0); prefix < 8; prefix++ {
		for _, n := range []uint{0, 1, 3, 7, 8, 15} {
			for _, extra := range []bool{false, true} {
				b := cell.BeginCell().MustStoreUInt(0, prefix).MustStoreUInt(0b10_1000000, 9).MustStoreUInt(key, 64)
				b.MustStoreUInt(uint64(n), 4).MustStoreSlice(make([]byte, 15), 8*n).MustStoreBoolBit(extra)
				if extra {
					b.MustStoreRef(currencies)
				}
				b.MustStoreRef(tx).MustStoreRef(update)
				s := b.EndCell().MustBeginParse()
				if !s.SkipFirst(prefix, 0) {
					t.Fatal("prefix")
				}
				check(*s, key, "hit")
				check(*s, key^1, "miss")
				a := traced(*s, key, readTree)
				btrace := traced(*s, key, func(s cell.Slice, lt uint64) (*cell.Cell, error) { return findBlockTransactionRef(&s, lt) })
				if len(a) == 0 || !bytes.Equal(a, btrace) {
					t.Fatalf("trace %x vs %x", a, btrace)
				}
				for i := 1; i <= s.RefsNum(); i++ {
					v := *s
					if !v.SkipLast(0, i) {
						t.Fatal("refs")
					}
					check(v, key, "ref boundary")
				}
				for _, at := range []uint{1, 8, 9, 10, 72, 73, 74, 76, s.BitsLeft() - 1} {
					v := *s
					if !v.SkipLast(s.BitsLeft()-at, 0) {
						t.Fatal("bits")
					}
					check(v, key, "bit boundary")
				}
			}
		}
	}

	// The transaction may be the deepest reference accepted by StoreRef.
	deep := tx
	for i := 0; i < 1023; i++ {
		deep = cell.BeginCell().MustStoreRef(deep).EndCell()
	}
	b := cell.BeginCell().MustStoreUInt(0b10_1000000, 9).MustStoreUInt(key, 64).MustStoreUInt(0, 5).MustStoreRef(deep).MustStoreRef(update)
	deepest := b.EndCell().MustBeginParse()
	check(*deepest, key, "depth hit")
	check(*deepest, key^1, "depth miss")
	// With no trace on the parent, preserve a child's own trace.
	child := tx.WithTrace(cell.NewTrace(cell.TraceHooks{OnLoad: func(*cell.Cell) {}}))
	b = cell.BeginCell().MustStoreUInt(0b10_1000000, 9).MustStoreUInt(key, 64).MustStoreUInt(0, 5).MustStoreRef(child).MustStoreRef(update)
	s := b.EndCell().MustBeginParse()
	want, e := readTree(*s, key)
	got, err := findBlockTransactionRef(s, key)
	if e != nil || err != nil || got.Trace() != want.Trace() || got.HashKey() != want.HashKey() {
		t.Fatalf("child trace %v, %v", err, e)
	}
}
