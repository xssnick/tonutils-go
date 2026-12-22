package rldp

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/xssnick/tonutils-go/tl"
)

func TestMessagePartMatchesBoxedFEC(t *testing.T) {
	for _, fec := range []FEC{FECRaptorQ{999, 768, 2}, FECRoundRobin{123, 32, 4}} {
		boxed, err := tl.Serialize(fec, true)
		if err != nil {
			t.Fatal(err)
		}
		for i := range len(boxed) {
			if _, _, err := parseFEC(boxed[:i]); err == nil {
				t.Fatalf("accepted %d-byte FEC", i)
			}
		}

		part := MessagePart{TransferID: bytes.Repeat([]byte{0xa5}, 32), FecType: fec, Part: 5, TotalSize: 123456, Seqno: 17, Data: make([]byte, fec.GetSymbolSize())}
		var want bytes.Buffer
		want.Write(part.TransferID)
		want.Write(boxed)
		for _, v := range []any{part.Part, part.TotalSize, part.Seqno} {
			if err := binary.Write(&want, binary.LittleEndian, v); err != nil {
				t.Fatal(err)
			}
		}
		if err := tl.ToBytesToBuffer(&want, part.Data); err != nil {
			t.Fatal(err)
		}

		for _, value := range []tl.Serializable{part, MessagePartV2(part)} {
			got, err := tl.Serialize(value, false)
			if err != nil || !bytes.Equal(got, want.Bytes()) {
				t.Fatalf("%T with %T: changed wire body, err %v", value, fec, err)
			}
		}
	}
}

func BenchmarkMessagePartV2Serialize(b *testing.B) {
	p := MessagePartV2{TransferID: make([]byte, 32), FecType: FECRaptorQ{256 << 10, 768, 342}, TotalSize: 256 << 10, Data: make([]byte, 768)}
	var buf bytes.Buffer
	buf.Grow(1024)
	b.ReportAllocs()
	for b.Loop() {
		buf.Reset()
		if err := p.Serialize(&buf); err != nil {
			b.Fatal(err)
		}
	}
}
