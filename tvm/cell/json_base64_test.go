package cell

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestCellJSONBase64(t *testing.T) {
	data := bytes.Repeat([]byte{0xff, 0xfe, 0x00, 0xfd}, 32)
	for i := uint(0); i <= 1023; i++ {
		c := BeginCell().MustStoreSlice(data, i).EndCell()
		if i%2 != 0 {
			c = BeginCell().MustStoreRef(c).MustStoreRef(c).EndCell()
		}
		got, err := c.MarshalJSON()
		want := `"` + base64.StdEncoding.EncodeToString(c.ToBOC()) + `"`
		if err != nil || string(got) != want {
			t.Fatalf("JSON at %d bits: %s, %v", i, got, err)
		}

		var parsed Cell
		if err := json.Unmarshal(got, &parsed); err != nil || parsed.HashKey() != c.HashKey() {
			t.Fatalf("round trip at %d bits: %v", i, err)
		}
	}
}
