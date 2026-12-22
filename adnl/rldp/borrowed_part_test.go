package rldp

import (
	"bytes"
	"context"
	"testing"

	"github.com/xssnick/tonutils-go/tl"
)

func TestBorrowedPartQueueOwnership(t *testing.T) {
	for _, name := range []string{"RaptorQ", "RoundRobin"} {
		t.Run(name, func(t *testing.T) {
			c := newInertClient()
			defer c.closeState()
			entered, unblock := make(chan struct{}), make(chan struct{})
			var ackID, doneID, received []byte
			c.adnl = MockADNL{sendCustomMessage: func(_ context.Context, v tl.Serializable) error {
				switch msg := v.(type) {
				case ConfirmV2:
					ackID = msg.TransferID
					close(entered)
					<-unblock
				case CompleteV2:
					doneID = msg.TransferID
				}
				return nil
			}}
			c.SetOnMessage(func(_ []byte, data []byte) error { received = data; return nil })
			want := bytes.Repeat([]byte{0x82}, 900)
			buf, err := tl.Serialize(Message{ID: make([]byte, 32), Data: want}, true)
			if err != nil {
				t.Fatal(err)
			}
			transfer := bytes.Repeat([]byte{0x57}, 32)
			var fec FEC = FECRaptorQ{DataSize: uint32(len(buf)), SymbolsCount: 2, SymbolSize: 512}
			if name == "RoundRobin" {
				fec = FECRoundRobin(fec.(FECRaptorQ))
			}
			makePart := func(seq uint32) MessagePartV2 {
				part := MessagePartV2{TransferID: bytes.Clone(transfer), FecType: fec, Seqno: seq, TotalSize: uint64(len(buf)), Data: make([]byte, 512)}
				copy(part.Data, buf[seq*512:])
				return part
			}
			first, second := makePart(0), makePart(1)
			done := make(chan error, 1)
			go func() { done <- c.handleBorrowedPart(&first) }()
			<-entered
			// The first worker is in its ACK callback. The second worker
			// must enqueue an owned symbol before releasing its datagram.
			secondErr := c.handleBorrowedPart(&second)
			clear(second.Data)
			clear(second.TransferID)
			second = MessagePartV2{}
			close(unblock)
			if err = <-done; err != nil {
				t.Fatal(err)
			}
			if secondErr != nil {
				t.Fatal(secondErr)
			}
			clear(first.Data)
			clear(first.TransferID)
			if !bytes.Equal(ackID, transfer) || !bytes.Equal(doneID, transfer) || !bytes.Equal(received, want) {
				t.Fatal("queued symbol, retained control message ID or retained application payload was overwritten")
			}
		})
	}
}

func TestBorrowedPartCompleteOwnership(t *testing.T) {
	c := newInertClient()
	defer c.closeState()
	var sent [][]byte
	c.adnl = MockADNL{sendCustomMessage: func(_ context.Context, v tl.Serializable) error {
		if m, ok := v.(CompleteV2); ok {
			sent = append(sent, m.TransferID)
		}
		return nil
	}}
	part := (*MessagePartV2)(singleSymbolMessage(t, 123))
	want := bytes.Clone(part.TransferID)
	if err := c.handleBorrowedPart(part); err != nil {
		t.Fatal(err)
	}
	// Permit the late duplicate to trigger its own Complete immediately.
	c.mx.RLock()
	receipt := c.completedTransfers[[32]byte(want)]
	c.mx.RUnlock()
	if receipt == nil {
		t.Fatal("missing transfer receipt")
	}
	receipt.lastCompleteMS.Store(0)
	if err := c.handleBorrowedPart(part); err != nil {
		t.Fatal(err)
	}
	clear(part.TransferID)
	if len(sent) != 2 || !bytes.Equal(sent[0], want) || !bytes.Equal(sent[1], want) {
		t.Fatal("Complete retained a borrowed transfer ID")
	}
}
