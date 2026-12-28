package toncenter

import (
	"encoding/base64"
	"encoding/json"
	"math/big"
	"strconv"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestStackWireV3(t *testing.T) {
	addr := address.NewAddress(0, 0, make([]byte, 32))
	c := cell.BeginCell().MustStoreUInt(5, 3).EndCell()
	s := c.MustBeginParse()
	s.MustLoadBoolBit()
	got, err := encodeStackV3([]any{c, s, addr, big.NewInt(-42)})
	if err != nil {
		t.Fatal(err)
	}

	quote := func(c *cell.Cell) string {
		return strconv.Quote(base64.StdEncoding.EncodeToString(c.ToBOC()))
	}
	types := []string{"cell", "slice", "slice", "num"}
	values := []string{quote(c), quote(cell.BeginCell().MustStoreUInt(1, 2).EndCell()),
		quote(cell.BeginCell().MustStoreAddr(addr).EndCell()), `"0x-2a"`}
	if len(got) != len(values) {
		t.Fatalf("unexpected stack length %d", len(got))
	}
	for i, item := range got {
		if item.Type != types[i] || string(item.Value) != values[i] {
			t.Fatalf("stack[%d] = %s %s, want %s %s", i, item.Type, item.Value, types[i], values[i])
		}
	}

	empty, err := encodeStackV3(nil)
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := json.Marshal(empty); err != nil || string(raw) != "[]" {
		t.Fatalf("empty stack: %s, %v", raw, err)
	}
}
