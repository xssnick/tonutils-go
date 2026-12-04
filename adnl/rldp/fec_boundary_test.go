package rldp

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/adnl"
	"github.com/xssnick/tonutils-go/tl"
)

func TestMessagePartRejectsEnvelopeBeforeFECDispatch(t *testing.T) {
	nested, err := tl.Serialize(adnl.MessageNop{}, true)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 256; i++ {
		nested, err = tl.Serialize(adnl.MessageCustom{Data: tl.Raw(nested)}, true)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []uint32{
		tl.CRC("rldp.messagePart transfer_id:int256 fec_type:fec.Type part:int total_size:long seqno:int data:bytes = rldp.MessagePart"),
		tl.CRC("rldp2.messagePart transfer_id:int256 fec_type:fec.Type part:int total_size:long seqno:int data:bytes = rldp2.MessagePart"),
	} {
		wire := make([]byte, 36)
		binary.LittleEndian.PutUint32(wire, id)
		wire = append(wire, nested...)
		wire = append(wire, make([]byte, 20)...)
		for _, parse := range []func(tl.Serializable, []byte, bool) ([]byte, error){tl.Parse, tl.ParseNoCopy} {
			var value any
			if _, err := parse(&value, wire, true); err == nil || !strings.Contains(err.Error(), "invalid fec type") {
				t.Fatalf("wrong FEC dispatch: %v", err)
			}
		}
	}
	for _, fec := range []FEC{FECRaptorQ{DataSize: 1, SymbolSize: 1, SymbolsCount: 1}, FECRoundRobin{DataSize: 1, SymbolSize: 1, SymbolsCount: 1}} {
		wire, err := tl.Serialize(fec, true)
		if err != nil {
			t.Fatal(err)
		}
		decoded, rest, err := parseFEC(wire)
		if err != nil || len(rest) != 0 {
			t.Fatal("valid FEC rejected", err)
		}
		got, err := tl.Serialize(decoded, true)
		if err != nil || !bytes.Equal(got, wire) {
			t.Fatal("FEC changed", err)
		}
	}
}

func TestMessagePartUnsupportedOnlineFECDoesNotPanic(t *testing.T) {
	wire, err := tl.Serialize(FECOnline{DataSize: 1, SymbolSize: 1, SymbolsCount: 1}, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = parseFEC(wire); err == nil {
		t.Fatal("unsupported online FEC accepted")
	}
}
