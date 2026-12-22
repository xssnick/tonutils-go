package rldp

import (
	"bytes"
	"testing"
	"time"

	"github.com/xssnick/raptorq"
	"github.com/xssnick/tonutils-go/tl"
)

func TestRaptorQViewEncoderReuse(t *testing.T) {
	const blockSize = 4051
	var first repairEncoder
	for i := range 2 {
		buf := bytes.Repeat([]byte{byte(i + 1)}, blockSize*(i+1))
		p := prepareOutboundPart(t, buf[:blockSize:blockSize])
		// Simulate a non-final part on reuse. Its backing array also
		// contains the rest of the transfer.
		p.transfer.totalSize = uint64(len(buf))
		b := symbolBatch{end: p.fecSymbolsCount + 1}
		if _, err := p.symbol(p.fecSymbolsCount, &b); err != nil {
			t.Fatal(err)
		}

		if i == 0 {
			first = p.encoder
		} else if p.encoder != first {
			t.Fatal("expected encoder reuse")
		}
		if &p.encoder.(*raptorq.Encoder).GenSymbol(0)[0] != &buf[0] {
			t.Fatalf("block %d: encoder did not borrow the source", i)
		}
		p.releaseEncoder()
	}
	if enc := outboundEncoders.take(blockSize, DefaultSymbolSize); enc != nil {
		t.Fatal("pooled encoder would retain the multipart buffer")
	}
}

type recordingViewDecoder struct {
	recordingFECDecoder
	data []byte
}

func (d *recordingViewDecoder) DecodeView() (bool, []byte, error) {
	return true, d.data, nil
}

func TestRaptorQViewDecoderRetirement(t *testing.T) {
	dec := &recordingViewDecoder{data: []byte("part")}
	dec.canDecode = true
	stream := &decoderStream{
		totalSize:     8,
		nextPartIndex: 1,
		activeParts: map[uint32]*decoderStreamPart{
			0: {decoder: dec, fecDataSize: 4, fecSymbolSize: 4, fecSymbolsCount: 1},
		},
		dataParts: make([][]byte, 1),
	}
	c := newInertClient()
	part := &MessagePart{TransferID: make([]byte, 32), TotalSize: 8, Data: []byte("part")}
	now := time.Now()
	for i := range 2 {
		part.Seqno = uint32(i)
		if err := c.processStreamMessagePart(stream, part, now, true); err != nil {
			t.Fatal(err)
		}
	}

	if dec.addCalls != 1 || dec.decodeCalls != 0 || len(stream.activeParts) != 0 {
		t.Fatalf("decoder not retired after DecodeView: %+v", dec)
	}
	if data := stream.dataParts[0]; len(data) != len(dec.data) || &data[0] != &dec.data[0] {
		t.Fatal("stream did not keep the decoded view")
	}
}

func TestRaptorQViewRetainedMessageAfterRepair(t *testing.T) {
	c := newInertClient()
	var received [][]byte
	c.SetOnMessage(func(_ []byte, data []byte) error {
		received = append(received, data)
		return nil
	})

	for i := range 2 {
		id := bytes.Repeat([]byte{byte(i + 1)}, 32)
		buf, err := tl.Serialize(Message{ID: id, Data: bytes.Repeat(id, 101)}, true)
		if err != nil {
			t.Fatal(err)
		}
		p := prepareOutboundPart(t, buf)
		stream := &decoderStream{totalSize: uint64(len(buf)), activeParts: make(map[uint32]*decoderStreamPart)}
		part := &MessagePart{TransferID: id, FecType: p.fec, TotalSize: stream.totalSize}
		b := symbolBatch{end: p.fecSymbolsCount + 8}
		for seq := uint32(0); seq < b.end && !stream.retired; seq++ {
			// Lose the partial last source and require a repair to decode.
			if seq == p.fecSymbolsCount-1 {
				continue
			}
			part.Seqno = seq
			part.Data, err = p.symbol(seq, &b)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.processStreamMessagePart(stream, part, time.Now(), true); err != nil {
				t.Fatal(err)
			}
		}
		p.releaseEncoder()
		if len(received) != i+1 {
			t.Fatalf("transfer %d did not deliver one message", i)
		}
	}

	for i, got := range received {
		if !bytes.Equal(got, bytes.Repeat([]byte{byte(i + 1)}, 32*101)) {
			t.Fatalf("message %d changed after decoder retirement", i)
		}
	}
}
