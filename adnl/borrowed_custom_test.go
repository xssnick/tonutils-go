package adnl

import (
	"bytes"
	"encoding/binary"
	"math"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/xssnick/tonutils-go/tl"
)

func TestBorrowedCustomDispatch(t *testing.T) {
	t.Run("interface", func(t *testing.T) { testBorrowedCustomDispatch(t, false) })
	t.Run("typed", func(t *testing.T) { testBorrowedCustomDispatch(t, true) })
}

func testBorrowedCustomDispatch(t *testing.T, typed bool) {
	_, sender, recv := packetBuildPeer(t)
	a := recv.adnl
	a.channelPtr = unsafe.Pointer(recv)
	atomic.StoreInt64(&a.respondWithNopAfter, math.MaxInt64)
	var got []any
	handler := func(m *MessageCustom) error {
		got = append(got, m.Data)
		return nil
	}
	a.SetCustomMessageHandler(handler)
	message := TestMsg{Data: bytes.Repeat([]byte{0x7b}, 768)}
	wire, err := tl.Serialize(message, true)
	if err != nil {
		t.Fatal(err)
	}
	var borrowed int
	var packet []byte
	check := func(value *TestMsg) error {
		borrowed++
		b := value.Data
		index := bytes.Index(packet, message.Data)
		if index < 0 || &packet[index] != &b[0] || cap(b) != len(b) {
			t.Fatal("borrowed handler did not receive a capped view into the datagram")
		}
		return nil
	}
	p := &peerConn{client: a}
	id := binary.LittleEndian.Uint32(wire)
	if typed {
		// A matching constructor in the envelope must not bypass the
		// type check or consume the sequence number on parse failure.
		SetTypedBorrowedCustomMessageHandler(p, id, func(*ADNLBenchMessage) error {
			t.Fatal("dispatched a mismatched TL type")
			return nil
		})
		invalid, err := sender.createPacket(1, MessageCustom{Data: message})
		if err != nil {
			t.Fatal(err)
		}
		if err = recv.process(invalid[32:]); err == nil {
			t.Fatal("accepted a mismatched TL type")
		}
		SetTypedBorrowedCustomMessageHandler(p, id, check)
	} else {
		SetBorrowedCustomMessageHandler(p, id, func(value any) error {
			m := value.(TestMsg)
			return check(&m)
		})
	}
	send := func(seq int64, data any) {
		t.Helper()
		packet, err = sender.createPacket(seq, MessageCustom{Data: data})
		if err != nil {
			t.Fatal(err)
		}
		if err = recv.process(packet[32:]); err != nil {
			t.Fatal(err)
		}
		clear(packet)
	}
	send(1, message)
	send(1, message)
	send(2, []tl.Serializable{message, MessageNop{}})
	send(3, ADNLBenchMessage{Data: message.Data})
	a.SetCustomMessageHandler(handler)
	send(4, message)
	if borrowed != 1 || len(got) != 3 {
		t.Fatalf("borrowed=%d, owned=%d", borrowed, len(got))
	}
	if !bytes.Equal(got[0].([]tl.Serializable)[0].(TestMsg).Data, message.Data) ||
		!bytes.Equal(got[1].(ADNLBenchMessage).Data, message.Data) ||
		!bytes.Equal(got[2].(TestMsg).Data, message.Data) {
		t.Fatal("retained custom message changed after datagram was recycled")
	}
}

func BenchmarkBorrowedCustomParser(b *testing.B) {
	wire, err := tl.Serialize(TestMsg{Data: make([]byte, 832)}, true)
	if err != nil {
		b.Fatal(err)
	}
	body, err := tl.Serialize(MessageCustom{Data: tl.Raw(wire)}, true)
	if err != nil {
		b.Fatal(err)
	}
	var buf bytes.Buffer
	serializeChannelPacket(&buf, make([]byte, 16), make([]byte, 16), 1, 1, body)
	for _, mode := range []string{"owned", "borrowed", "typed"} {
		b.Run(mode, func(b *testing.B) {
			_, _, recv := packetBuildPeer(b)
			a := recv.adnl
			a.SetCustomMessageHandler(func(*MessageCustom) error { return nil })
			p := &peerConn{client: a}
			id := binary.LittleEndian.Uint32(wire)
			switch mode {
			case "borrowed":
				SetBorrowedCustomMessageHandler(p, id, func(any) error { return nil })
			case "typed":
				SetTypedBorrowedCustomMessageHandler(p, id, func(*TestMsg) error { return nil })
			}
			handlers := a.customMessageHandler.Load()
			packet := new(PacketContent)
			b.ReportAllocs()
			for b.Loop() {
				if err := parsePacketWithHandlers(packet, buf.Bytes(), handlers); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
