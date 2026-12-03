package liteclient

import (
	"bytes"
	"errors"
	"testing"

	"github.com/xssnick/tonutils-go/adnl"
	"github.com/xssnick/tonutils-go/tl"
)

func mixedEnvelopeWire(t *testing.T, depth int) []byte {
	t.Helper()
	wire, err := tl.Serialize(TCPAuthenticate{Nonce: []byte{1, 2, 3}}, true)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < depth; i++ {
		if i%2 == 0 {
			wire, err = tl.Serialize(adnl.MessageCustom{Data: tl.Raw(wire)}, true)
		} else {
			wire, err = tl.Serialize(LiteServerQuery{Data: tl.Raw(wire)}, true)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return wire
}

func TestMixedManualEnvelopesShareDepthAndOwnedBytes(t *testing.T) {
	for _, parse := range []func(tl.Serializable, []byte, bool) ([]byte, error){tl.Parse, tl.ParseNoCopy} {
		var value any
		if _, err := parse(&value, mixedEnvelopeWire(t, 256), true); !errors.Is(err, tl.ErrParseDepth) {
			t.Fatalf("alternating wrappers bypassed depth: %v", err)
		}
		wire := mixedEnvelopeWire(t, 8)
		if _, err := parse(&value, wire, true); err != nil {
			t.Fatal(err)
		}
		clear(wire)
		for {
			switch current := value.(type) {
			case adnl.MessageCustom:
				value = current.Data
			case LiteServerQuery:
				value = current.Data
			case TCPAuthenticate:
				if !bytes.Equal(current.Nonce, []byte{1, 2, 3}) {
					t.Fatal("nested payload aliases original wire")
				}
				goto done
			default:
				t.Fatalf("unexpected nested type %T", value)
			}
		}
	done:
	}
}
