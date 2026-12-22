package adnl

import (
	"encoding/binary"

	"github.com/xssnick/tonutils-go/tl"
)

type customMessageHandlers struct {
	owned       CustomMessageHandler
	constructor uint32
	newValue    func() any
	borrowed    func(any) error
}

// SetBorrowedCustomMessageHandler opts a native peer into synchronous handling
// of one custom TL constructor. The handler must not retain the value or any
// of its slices after returning. It is used only for single channel messages.
// Other peers and compound payloads keep the normal owning path. Replacing
// the peer's main custom message handler removes this opt-in.
func SetBorrowedCustomMessageHandler(peer Peer, constructor uint32, handler func(any) error) {
	var typed func(*any) error
	if handler != nil {
		typed = func(value *any) error { return handler(*value) }
	}
	SetTypedBorrowedCustomMessageHandler(peer, constructor, typed)
}

// SetTypedBorrowedCustomMessageHandler is like SetBorrowedCustomMessageHandler
// but parses the boxed TL message directly into a T instead of first boxing
// its value in an interface. The constructor is still checked by the TL parser.
// The handler must not retain the pointer or any borrowed slices.
func SetTypedBorrowedCustomMessageHandler[T any](peer Peer, constructor uint32, handler func(*T) error) {
	if p, ok := peer.(*peerConn); ok {
		peer = p.client
	}
	a, ok := peer.(*ADNL)
	if !ok {
		return
	}
	prev := a.customMessageHandler.Load()
	if prev == nil {
		return
	}
	next := &customMessageHandlers{owned: prev.owned}
	if handler != nil {
		next.constructor = constructor
		next.newValue = func() any { return new(T) }
		next.borrowed = func(value any) error { return handler(value.(*T)) }
	}
	a.customMessageHandler.CompareAndSwap(prev, next)
}

// Pin the handler that requested a view, so an ordinary handler installed
// concurrently can never receive a borrowed slice. Dispatch still runs after
// packet validation, replay checks and channel lifecycle checks.
type borrowedCustomMessage struct {
	value  any
	handle func(any) error
}

func (h *customMessageHandlers) parseSingleMessage(packet *PacketContent, data []byte) ([]byte, error) {
	if len(data) >= 4 && binary.LittleEndian.Uint32(data) == _MessageCustomID {
		source, rest, err := tl.FromBytesNoCopy(data[4:])
		if err != nil {
			return nil, err
		}
		if len(source) >= 4 && binary.LittleEndian.Uint32(source) == h.constructor {
			value := h.newValue()
			suffix, err := tl.ParseNoCopy(value, source, true)
			if err != nil {
				return nil, err
			}
			if len(suffix) == 0 {
				packet.borrowedStore = borrowedCustomMessage{value: value, handle: h.borrowed}
				packet.messageStore[0] = &packet.borrowedStore
				return rest, nil
			}
		}
	}
	return parseMessageNoCopyInto(&packet.messageStore[0], data)
}
