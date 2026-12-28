package toncenter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"testing"
)

func TestNanoCoinsWire(t *testing.T) {
	for _, input := range []string{
		`"1"`, `"0"`, `"-0"`, `"0x1f"`, `"+99"`, `"012"`, `"08"`, `"1_000"`, `"1e5"`,
		`"18446744073709551615"`, `"18446744073709551616"`, `"-1000000000000000000000000000000"`,
		`"99a"`, `"\u0032"`, "null", "", "{}", "0", " \t\"1\" \n",
	} {
		n := NanoCoins{val: big.NewInt(97)}
		var s string
		want := big.NewInt(97)
		err := json.Unmarshal([]byte(input), &s)
		if err == nil {
			want = new(big.Int)
			err = want.UnmarshalText([]byte(s))
		}

		got := n.UnmarshalJSON([]byte(input))
		if fmt.Sprint(got) != fmt.Sprint(err) || n.val.Cmp(want) != 0 {
			t.Errorf("%q: %v %v, want %v %v", input, n.val, got, want, err)
			continue
		}
		checkNanoJSON(t, &n)
	}
	checkNanoJSON(t, &NanoCoins{})
}

func checkNanoJSON(t *testing.T, n *NanoCoins) {
	t.Helper()
	got, err := n.MarshalJSON()
	want, _ := json.Marshal(n.val.String())
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s / %s: %v", got, want, err)
	}
}
