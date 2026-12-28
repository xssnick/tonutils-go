package address

import (
	"bytes"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
)

func TestRawAddressRoundTrip(t *testing.T) {
	for wc := -128; wc <= 127; wc++ {
		data := bytes.Repeat([]byte{byte(wc), 0xbf}, 16)
		raw := strconv.Itoa(wc) + ":" + hex.EncodeToString(data)
		a, err := ParseRawAddr(strings.ToUpper(raw))
		if err != nil || a.StringRaw() != raw || a.Workchain() != int32(wc) || !bytes.Equal(a.Data(), data) {
			t.Fatalf("raw address %s: %v", raw, err)
		}
		for _, flags := range []byte{0x11, 0x51, 0x91, 0xd1} {
			addr := NewAddress(flags, byte(wc), data)
			encoded, err := addr.MarshalJSON()
			if err != nil || string(encoded) != strconv.Quote(addr.String()) {
				t.Fatalf("JSON wc=%d flags=%x: %v", wc, flags, err)
			}
			parsed, err := ParseAddr(addr.String())
			if err != nil || parsed.StringRaw() != raw || parsed.FlagsToByte() != flags {
				t.Fatalf("friendly wc=%d flags=%x: %v", wc, flags, err)
			}
		}
	}
}

func TestRawAddressHexErrors(t *testing.T) {
	for _, tc := range []struct {
		hex  string
		want error
	}{
		{"x", hex.InvalidByteError('x')},
		{"0", hex.ErrLength},
		{strings.Repeat("x", 64), hex.InvalidByteError('x')},
	} {
		if _, err := ParseRawAddr("bad:" + tc.hex); err != tc.want {
			t.Errorf("%q: got %v, want %v", tc.hex, err, tc.want)
		}
	}
}
