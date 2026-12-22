package rldp

import (
	"bytes"
	"testing"
	"time"

	"github.com/xssnick/raptorq"
	"github.com/xssnick/tonutils-go/adnl/rldp/roundrobin"
	"github.com/xssnick/tonutils-go/tl"
)

func TestInboundAssembly(t *testing.T) {
	const sym, split = 768, 2*768 + 61
	for _, mode := range []string{"sources", "repair", "mixed", "budget"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "budget" {
				pendingAssemblyBytes.Add(maxAssemblyBytes)
				defer pendingAssemblyBytes.Add(-maxAssemblyBytes)
			}
			before := pendingAssemblyBytes.Load()
			id := bytes.Repeat([]byte{0x57}, 32)
			payload := bytes.Repeat([]byte("non-aligned"), 327)
			wire, err := tl.Serialize(Message{ID: id, Data: payload}, true)
			if err != nil {
				t.Fatal(err)
			}

			c := newInertClient()
			var got []byte
			c.SetOnMessage(func(_ []byte, data []byte) error {
				got = data
				return nil
			})
			s := &decoderStream{totalSize: uint64(len(wire)), activeParts: make(map[uint32]*decoderStreamPart)}
			defer c.retireInboundStream(s, inboundStreamCanceled)

			var parts [2]MessagePart
			var enc [2]interface{ GenSymbol(id uint32) []byte }
			for i, block := range [][]byte{wire[:split], wire[split:]} {
				part := &parts[i]
				part.TransferID = id
				part.TotalSize = s.totalSize
				part.Part = uint32(i)
				n := uint32((len(block) + sym - 1) / sym)
				if mode == "mixed" && i == 1 {
					part.FecType = FECRoundRobin{DataSize: uint32(len(block)), SymbolSize: sym, SymbolsCount: n}
					enc[i], err = roundrobin.NewEncoder(block, sym)
				} else {
					part.FecType = FECRaptorQ{DataSize: uint32(len(block)), SymbolSize: sym, SymbolsCount: n}
					enc[i], err = raptorq.NewRaptorQ(sym).CreateEncoder(block)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			send := func(i int, seq uint32) {
				t.Helper()
				part := &parts[i]
				part.Seqno = seq
				part.Data = enc[i].GenSymbol(seq)
				if err := c.processStreamMessagePart(s, part, time.Now(), true); err != nil {
					t.Fatal(err)
				}
			}

			send(0, 0)
			direct := mode != "budget"
			buf := s.assembly
			if direct != (buf != nil) || (direct && len(s.dataParts) != 0) {
				t.Fatal("incorrect choice of destination")
			}
			if direct && (!bytes.Equal(buf[:sym], wire[:sym]) || pendingAssemblyBytes.Load() != before+int64(len(wire))) {
				t.Fatal("first source was not collected in the reserved buffer")
			}

			// Complete part 1 before the partial final source of part 0.
			for j := range parts[1].FecType.GetSymbolsCount() {
				send(1, j)
			}
			if got != nil || (direct && !bytes.Equal(buf[split:], wire[split:])) {
				t.Fatal("second part was not assembled at its final offset")
			}
			send(0, 1)
			if mode == "sources" {
				send(0, 2)
			} else {
				for j := uint32(3); j < 11 && !s.retired; j++ {
					send(0, j)
				}
			}
			if !s.retired || s.assembly != nil || pendingAssemblyBytes.Load() != before || !bytes.Equal(got, payload) {
				t.Fatal("bad message or leaked multipart reservation")
			}
			if direct && (!bytes.Equal(buf, wire) || &got[0] != &buf[bytes.Index(wire, payload)]) {
				t.Fatal("TL did not retain the assembled message")
			}
		})
	}
}

func TestInboundAssemblyLimits(t *testing.T) {
	before := pendingAssemblyBytes.Load()
	c := newInertClient()
	fec := FECRaptorQ{DataSize: 1200, SymbolSize: 768, SymbolsCount: 2}
	for _, n := range []uint64{1200, 1200*maxActiveStreamParts + 1, _MTU} {
		s := &decoderStream{totalSize: n}
		if _, err := s.createFECDecoder(fec); err != nil || s.assembly != nil {
			t.Fatalf("unexpected allocation for size %d, err %v", n, err)
		}
	}

	s := &decoderStream{totalSize: 2400}
	if _, err := s.createFECDecoder(fec); err != nil || s.assembly == nil {
		t.Fatal("missing assembly", err)
	}
	s.partsOffset = 1200
	tooLarge := fec
	tooLarge.DataSize++
	if _, err := s.createFECDecoder(tooLarge); err == nil {
		t.Fatal("accepted part beyond end of assembly")
	}
	c.retireInboundStream(s, inboundStreamExpired)
	c.retireInboundStream(s, inboundStreamCanceled)
	if s.assembly != nil || pendingAssemblyBytes.Load() != before {
		t.Fatal("stream expiry must return the reservation exactly once")
	}
}
