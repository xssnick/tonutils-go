package adnl

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"testing"

	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/tl"
)

type channelTestSide struct {
	adnl *ADNL
	key  ed25519.PrivateKey
	out  *capturePacketWriter
}

func newChannelTestPair(t *testing.T) (*channelTestSide, *channelTestSide) {
	t.Helper()

	newSide := func(key, peerKey ed25519.PrivateKey) *channelTestSide {
		side := &channelTestSide{adnl: NewGateway(key).initADNL(), key: key, out: &capturePacketWriter{}}
		peerPub := peerKey.Public().(ed25519.PublicKey)

		var err error
		side.adnl.peerKey = peerPub
		if side.adnl.peerID, err = tl.Hash(keys.PublicKeyED25519{Key: peerPub}); err != nil {
			t.Fatal(err)
		}
		if side.adnl.peerKeyX25519, err = keys.Ed25519PubToX25519(peerPub); err != nil {
			t.Fatal(err)
		}
		side.adnl.writer = side.out
		side.adnl.SetCustomMessageHandler(func(*MessageCustom) error { return nil })
		return side
	}

	_, aKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, bKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return newSide(aKey, bKey), newSide(bKey, aKey)
}

func (s *channelTestSide) sendCustom(t *testing.T) {
	t.Helper()

	if err := s.adnl.SendCustomMessage(context.Background(), TestMsg{Data: []byte{1}}); err != nil {
		t.Fatal(err)
	}
}

// deliverTo hands over everything sent so far and returns the number of root packets.
func (s *channelTestSide) deliverTo(t *testing.T, to *channelTestSide) int {
	t.Helper()

	packets := s.out.packets
	s.out.packets = nil

	roots := 0
	for _, packet := range packets {
		var err error
		if ch := currentTestChannel(to.adnl); ch != nil && ch.ready.Load() && bytes.Equal(packet[:32], ch.id) {
			err = ch.process(packet[32:])
		} else {
			roots++
			err = to.adnl.processPacket(parseRootPacketFromBytes(t, to.key, packet), false)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return roots
}

func TestConfirmedChannelIsUsedByReceivingSideAtOnce(t *testing.T) {
	a, b := newChannelTestPair(t)

	// The side that opens the channel then only receives.
	a.sendCustom(t)
	a.deliverTo(t, b)
	b.sendCustom(t)
	b.deliverTo(t, a)

	if roots := a.deliverTo(t, b); roots != 0 {
		t.Fatalf("confirmed channel answered with %d root packets", roots)
	}
	b.sendCustom(t)
	if roots := b.deliverTo(t, a); roots != 0 {
		t.Fatal("peer still sends root packets after the channel is confirmed")
	}
}

func TestCrossedChannelCreationLeavesRootPackets(t *testing.T) {
	a, b := newChannelTestPair(t)

	// Both creations are sent before either side sees the other one.
	a.sendCustom(t)
	b.sendCustom(t)
	fromA, fromB := a.out.packets, b.out.packets
	a.out.packets, b.out.packets = nil, nil
	for _, delivery := range []struct {
		to      *channelTestSide
		packets [][]byte
	}{{b, fromA}, {a, fromB}} {
		for _, packet := range delivery.packets {
			if err := delivery.to.adnl.processPacket(parseRootPacketFromBytes(t, delivery.to.key, packet), false); err != nil {
				t.Fatal(err)
			}
		}
	}
	a.out.packets, b.out.packets = nil, nil

	// Only one side has data to send.
	b.sendCustom(t)
	b.deliverTo(t, a)
	a.deliverTo(t, b)

	b.sendCustom(t)
	if roots := b.deliverTo(t, a); roots != 0 {
		t.Fatal("peer still sends root packets after both sides created the channel")
	}
}
