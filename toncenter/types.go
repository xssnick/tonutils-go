package toncenter

import (
	"encoding/json"
	"math/big"
	"strconv"

	"github.com/xssnick/tonutils-go/internal/bigint"
	"github.com/xssnick/tonutils-go/tlb"
)

const TonDecimals = 9

type TransactionID struct {
	LT   uint64 `json:"lt,string"`
	Hash []byte `json:"hash"`
}

type BlockID struct {
	Workchain int32  `json:"workchain"`
	Shard     int64  `json:"shard,string"`
	Seqno     uint64 `json:"seqno"`
	RootHash  []byte `json:"root_hash"`
	FileHash  []byte `json:"file_hash"`
}

type NanoCoins struct {
	val *big.Int
}

func (n *NanoCoins) Coins(decimals int) (tlb.Coins, error) {
	return tlb.FromNano(n.val, decimals)
}

func (n *NanoCoins) MustCoins(decimals int) tlb.Coins {
	c, err := n.Coins(decimals)
	if err != nil {
		panic(err)
	}
	return c
}

func (n *NanoCoins) UnmarshalJSON(b []byte) error {
	// UnmarshalText auto-detects the base, including octal for leading
	// zeroes. Only shortcut ordinary unsigned decimal strings.
	if len(b) >= 3 && len(b) <= 22 && b[0] == '"' && b[len(b)-1] == '"' {
		digits := b[1 : len(b)-1]
		if len(digits) == 1 || digits[0] != '0' {
			if v, err := strconv.ParseUint(string(digits), 10, 64); err == nil {
				n.val = bigint.FromUint64(v)
				return nil
			}
		}
	}

	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	n.val = new(big.Int)
	return n.val.UnmarshalText([]byte(s))
}

func (n *NanoCoins) MarshalJSON() ([]byte, error) {
	if n.val == nil {
		// Preserve JSON escaping of the zero value's "<nil>" text.
		return json.Marshal(n.val.String())
	}

	out := make([]byte, 1, 22)
	out[0] = '"'
	if n.val.IsUint64() {
		out = strconv.AppendUint(out, n.val.Uint64(), 10)
	} else {
		out = n.val.Append(out, 10)
	}
	return append(out, '"'), nil
}
