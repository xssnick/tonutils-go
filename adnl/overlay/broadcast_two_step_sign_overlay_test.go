package overlay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/tl"
)

// Constructor ids of the two-step to-sign objects: CRC32 of their lines in
// tl/generate/scheme/ton_api.tl of the C++ node, computed outside of this
// package. The toSign pair equals the ids of the generated C++ ton_api.h
// (710161795 and -2037350263 as int32).
const (
	wantTwoStepSimpleToSignID   uint32 = 0x2a543583
	wantTwoStepSimpleToSignV2ID uint32 = 0x79408644
	wantTwoStepFECToSignID      uint32 = 0x86908089
	wantTwoStepFECToSignV2ID    uint32 = 0x2f5cd2ef
)

func twoStepSignTestOverlayID() []byte {
	id := make([]byte, 32)
	for i := range id {
		id[i] = byte(0xA0 + i)
	}
	return id
}

func twoStepSignTestBroadcastID() []byte {
	id := make([]byte, 32)
	for i := range id {
		id[i] = byte(0x10 + i)
	}
	return id
}

func TestTwoStepToSignConstructorIDs(t *testing.T) {
	for _, tc := range []struct {
		name string
		got  uint32
		want uint32
	}{
		{"simple", broadcastTwoStepSimpleToSignTLID, wantTwoStepSimpleToSignID},
		{"simple v2", broadcastTwoStepSimpleToSignV2TLID, wantTwoStepSimpleToSignV2ID},
		{"fec", broadcastTwoStepFECToSignTLID, wantTwoStepFECToSignID},
		{"fec v2", broadcastTwoStepFECToSignV2TLID, wantTwoStepFECToSignV2ID},
	} {
		if tc.got != tc.want {
			t.Errorf("%s constructor id = %#x, want %#x", tc.name, tc.got, tc.want)
		}
	}

	for _, tc := range []struct {
		name  string
		value tl.Serializable
		want  uint32
	}{
		{"simple", BroadcastTwoStepSimpleToSign{}, wantTwoStepSimpleToSignID},
		{"simple v2", BroadcastTwoStepSimpleToSignV2{}, wantTwoStepSimpleToSignV2ID},
		{"fec", BroadcastTwoStepFECToSign{}, wantTwoStepFECToSignID},
		{"fec v2", BroadcastTwoStepFECToSignV2{}, wantTwoStepFECToSignV2ID},
	} {
		raw, err := tl.Serialize(tc.value, true)
		if err != nil {
			t.Fatalf("%s: serialize registered type: %v", tc.name, err)
		}
		if got := binary.LittleEndian.Uint32(raw); got != tc.want {
			t.Errorf("%s registered constructor id = %#x, want %#x", tc.name, got, tc.want)
		}
	}
}

// The expected bytes were produced by an independent encoder written from the
// TL definitions (constructor id, int256 fields verbatim, int little-endian,
// bytes with a length header and zero padding to four).
func TestTwoStepToSignGoldenBytes(t *testing.T) {
	overlayID := twoStepSignTestOverlayID()
	id := twoStepSignTestBroadcastID()
	data := []byte("two-step")
	part := []byte{1, 2, 3, 4, 5}
	const seqno = 0x01020304

	long := make([]byte, 300)
	for i := range long {
		long[i] = byte(i*7 + 3)
	}

	for _, tc := range []struct {
		name string
		got  func() ([]byte, error)
		tl   tl.Serializable
		want string
		// wantSHA256 stands in for want where the object is too long to spell out.
		wantSHA256 string
	}{
		{
			name: "simple",
			got:  func() ([]byte, error) { return serializeBroadcastTwoStepSimpleToSign(nil, id, data) },
			tl:   BroadcastTwoStepSimpleToSign{ID: id, Data: data},
			want: "8335542a" +
				"101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f" +
				"0874776f2d73746570000000",
		},
		{
			name: "simple v2",
			got:  func() ([]byte, error) { return serializeBroadcastTwoStepSimpleToSign(overlayID, id, data) },
			tl:   BroadcastTwoStepSimpleToSignV2{Overlay: overlayID, ID: id, Data: data},
			want: "44864079" +
				"a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebf" +
				"101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f" +
				"0874776f2d73746570000000",
		},
		{
			name: "fec",
			got:  func() ([]byte, error) { return serializeBroadcastTwoStepFECToSign(nil, id, seqno, part) },
			tl:   BroadcastTwoStepFECToSign{ID: id, Seqno: seqno, Part: part},
			want: "89809086" +
				"101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f" +
				"04030201" +
				"0501020304050000",
		},
		{
			name: "fec v2",
			got:  func() ([]byte, error) { return serializeBroadcastTwoStepFECToSign(overlayID, id, seqno, part) },
			tl:   BroadcastTwoStepFECToSignV2{Overlay: overlayID, ID: id, Seqno: seqno, Part: part},
			want: "efd25c2f" +
				"a0a1a2a3a4a5a6a7a8a9aaabacadaeafb0b1b2b3b4b5b6b7b8b9babbbcbdbebf" +
				"101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f" +
				"04030201" +
				"0501020304050000",
		},
		{
			name:       "simple long",
			got:        func() ([]byte, error) { return serializeBroadcastTwoStepSimpleToSign(nil, id, long) },
			tl:         BroadcastTwoStepSimpleToSign{ID: id, Data: long},
			wantSHA256: "f7bc693459bcbe5a0ae46a4cea9e76ad2f6fa5c4bf2c05f195ca4990efcc7171",
		},
		{
			name:       "simple v2 long",
			got:        func() ([]byte, error) { return serializeBroadcastTwoStepSimpleToSign(overlayID, id, long) },
			tl:         BroadcastTwoStepSimpleToSignV2{Overlay: overlayID, ID: id, Data: long},
			wantSHA256: "d3823d9317d0a8eb6f06268d80c40a09a9cdddb979e75e79bc0b9cac514a93d1",
		},
		{
			name:       "fec long",
			got:        func() ([]byte, error) { return serializeBroadcastTwoStepFECToSign(nil, id, seqno, long) },
			tl:         BroadcastTwoStepFECToSign{ID: id, Seqno: seqno, Part: long},
			wantSHA256: "7cae8dd24c22d9e578de5dd966dcf6bb21370fb0ee621c259c78c73955b93a6a",
		},
		{
			name:       "fec v2 long",
			got:        func() ([]byte, error) { return serializeBroadcastTwoStepFECToSign(overlayID, id, seqno, long) },
			tl:         BroadcastTwoStepFECToSignV2{Overlay: overlayID, ID: id, Seqno: seqno, Part: long},
			wantSHA256: "c4c109cd5aa59588961b15782d7d620bf1a0c64d272318168316cffeb37ec7eb",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.got()
			if err != nil {
				t.Fatalf("serialize to-sign: %v", err)
			}
			registered, err := tl.Serialize(tc.tl, true)
			if err != nil {
				t.Fatalf("serialize registered type: %v", err)
			}
			if !bytes.Equal(got, registered) {
				t.Fatalf("signed bytes differ from the registered TL type:\n got %x\nwant %x", got, registered)
			}

			if tc.wantSHA256 != "" {
				if sum := sha256.Sum256(got); hex.EncodeToString(sum[:]) != tc.wantSHA256 {
					t.Fatalf("to-sign sha256 = %x, want %s", sum, tc.wantSHA256)
				}
				return
			}
			if hex.EncodeToString(got) != tc.want {
				t.Fatalf("to-sign bytes:\n got %x\nwant %s", got, tc.want)
			}
		})
	}
}

// The hand-written serializer must stay byte-identical to the registered TL
// types on both sides of every TL bytes header boundary, and cost exactly the
// one buffer it returns.
func TestTwoStepToSignMatchesRegisteredTypes(t *testing.T) {
	overlayID := twoStepSignTestOverlayID()
	id := twoStepSignTestBroadcastID()

	for _, size := range []int{0, 1, 2, 3, 4, 5, 252, 253, 254, 255, 256, 257, 768, 1<<16 + 1, 1<<24 - 1, 1 << 24} {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte(i*31 + size)
		}

		for _, tc := range []struct {
			name string
			got  func() ([]byte, error)
			want tl.Serializable
		}{
			{
				name: "simple",
				got:  func() ([]byte, error) { return serializeBroadcastTwoStepSimpleToSign(nil, id, payload) },
				want: &BroadcastTwoStepSimpleToSign{ID: id, Data: payload},
			},
			{
				name: "simple v2",
				got:  func() ([]byte, error) { return serializeBroadcastTwoStepSimpleToSign(overlayID, id, payload) },
				want: &BroadcastTwoStepSimpleToSignV2{Overlay: overlayID, ID: id, Data: payload},
			},
			{
				name: "fec",
				got:  func() ([]byte, error) { return serializeBroadcastTwoStepFECToSign(nil, id, uint32(size)+7, payload) },
				want: &BroadcastTwoStepFECToSign{ID: id, Seqno: uint32(size) + 7, Part: payload},
			},
			{
				name: "fec v2",
				got: func() ([]byte, error) {
					return serializeBroadcastTwoStepFECToSign(overlayID, id, uint32(size)+7, payload)
				},
				want: &BroadcastTwoStepFECToSignV2{Overlay: overlayID, ID: id, Seqno: uint32(size) + 7, Part: payload},
			},
		} {
			got, err := tc.got()
			if err != nil {
				t.Fatalf("%s size %d: serialize to-sign: %v", tc.name, size, err)
			}
			want, err := tl.Serialize(tc.want, true)
			if err != nil {
				t.Fatalf("%s size %d: serialize registered type: %v", tc.name, size, err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("%s size %d: signed bytes differ from the registered TL type", tc.name, size)
			}
			if cap(got) != len(got) {
				t.Fatalf("%s size %d: to-sign buffer cap %d for %d bytes", tc.name, size, cap(got), len(got))
			}
			if size > 1<<16 {
				continue
			}
			if allocs := testing.AllocsPerRun(20, func() { _, _ = tc.got() }); allocs != 1 {
				t.Fatalf("%s size %d: %v allocations per to-sign object, want 1", tc.name, size, allocs)
			}
		}
	}
}

func TestTwoStepToSignRejectsMalformedIDs(t *testing.T) {
	overlayID := twoStepSignTestOverlayID()
	id := twoStepSignTestBroadcastID()

	for _, tc := range []struct {
		name      string
		overlayID []byte
		id        []byte
	}{
		{"short broadcast id", nil, id[:31]},
		{"empty broadcast id", overlayID, nil},
		{"short overlay id", overlayID[:31], id},
		{"empty overlay id", []byte{}, id},
	} {
		if _, err := serializeBroadcastTwoStepSimpleToSign(tc.overlayID, tc.id, []byte("data")); err == nil {
			t.Errorf("%s: simple to-sign was serialized", tc.name)
		}
		if _, err := serializeBroadcastTwoStepFECToSign(tc.overlayID, tc.id, 1, []byte("part")); err == nil {
			t.Errorf("%s: fec to-sign was serialized", tc.name)
		}
	}
}

// twoStepSignTestSend sends payload through a receiver of overlayID configured
// with signOverlayID and returns what each of the peers was handed. Peer set
// and local id come from the receiver's two-step configuration.
func twoStepSignTestSend(
	t *testing.T,
	overlayID []byte,
	signOverlayID bool,
	key ed25519.PrivateKey,
	localID []byte,
	payload []byte,
	date uint32,
	peerCount int,
) (BroadcastTwoStepSendResult, []tl.Serializable) {
	t.Helper()

	peers := mockBroadcastPeerSet{peers: make([]BroadcastPeer, peerCount)}
	for i := range peers.peers {
		peers.peers[i] = &mockBroadcastPeer{id: bytes.Repeat([]byte{byte(0x60 + i)}, 32)}
	}

	sender := newTestBroadcastReceiver(t, overlayID)
	sender.EnableBroadcastTwoStep(localID, peers)
	sender.SetBroadcastTwoStepSignOverlayID(signOverlayID)

	result, err := sender.SendBroadcastTwoStep(context.Background(), BroadcastTwoStepSendRequest{
		Key:         key,
		Certificate: CertificateEmpty{},
		Payload:     payload,
		Extra:       []byte("extra"),
	}, WithBroadcastTwoStepDate(date))
	if err != nil {
		t.Fatalf("send two-step broadcast: %v", err)
	}
	if result.Sent != peerCount {
		t.Fatalf("sent to %d peers, want %d", result.Sent, peerCount)
	}

	messages := make([]tl.Serializable, 0, peerCount)
	for index, peer := range peers.peers {
		sent := peer.(*mockBroadcastPeer).sent
		if len(sent) != 1 {
			t.Fatalf("peer %d was handed %d messages", index, len(sent))
		}
		messages = append(messages, sent[0])
	}
	return result, messages
}

type twoStepSignTestDelivery struct {
	errs      []error
	delivered [][]byte
	stats     BroadcastTwoStepStats
}

// twoStepSignTestReceive feeds messages, as received straight from their
// source, into a fresh receiver of overlayID configured with signOverlayID.
func twoStepSignTestReceive(
	t *testing.T,
	overlayID []byte,
	signOverlayID bool,
	sourceADNL []byte,
	messages []tl.Serializable,
) twoStepSignTestDelivery {
	t.Helper()

	receiver := newTestBroadcastReceiver(t, overlayID)
	receiver.EnableBroadcastTwoStep(bytes.Repeat([]byte{0x5F}, 32), nil)
	receiver.SetBroadcastTwoStepSignOverlayID(signOverlayID)

	var result twoStepSignTestDelivery
	receiver.SetBroadcastHandlerWithInfo(func(_ tl.Serializable, info BroadcastInfo) BroadcastDisposition {
		result.delivered = append(result.delivered, append([]byte(nil), info.Payload...))
		return BroadcastDispositionAcceptAndRelay
	})

	source := &mockBroadcastPeer{id: sourceADNL}
	for _, message := range messages {
		var err error
		switch typed := message.(type) {
		case *BroadcastTwoStepSimple:
			err = receiver.HandleMessage(source, *typed)
		case *BroadcastTwoStepFEC:
			err = receiver.HandleMessage(source, *typed)
		default:
			t.Fatalf("unexpected two-step message %T", message)
		}
		result.errs = append(result.errs, err)
	}
	result.stats = receiver.BroadcastTwoStepStats()
	return result
}

func (d twoStepSignTestDelivery) requireAccepted(t *testing.T, payload []byte) {
	t.Helper()

	for index, err := range d.errs {
		if err != nil {
			t.Fatalf("message %d was rejected: %v", index, err)
		}
	}
	if len(d.delivered) != 1 || !bytes.Equal(d.delivered[0], payload) {
		t.Fatalf("delivered %d broadcasts, want the sent payload once", len(d.delivered))
	}
	if d.stats.CompletedTotal != 1 {
		t.Fatalf("receiver stats after an accepted broadcast: %+v", d.stats)
	}
}

func (d twoStepSignTestDelivery) requireBadSignature(t *testing.T) {
	t.Helper()

	for index, err := range d.errs {
		if err == nil || !strings.Contains(err.Error(), "invalid broadcast signature") {
			t.Fatalf("message %d: error = %v, want invalid broadcast signature", index, err)
		}
	}
	if len(d.delivered) != 0 {
		t.Fatalf("delivered %d broadcasts carrying a foreign signature", len(d.delivered))
	}
	if d.stats.ActiveStreams != 0 || d.stats.CompletedTotal != 0 || d.stats.DeliveredBroadcasts != 0 {
		t.Fatalf("receiver kept state for a rejected broadcast: %+v", d.stats)
	}
}

// A signature made for one to-sign form must not verify as the other, and a V2
// signature must not verify in any overlay but the one it names. Send and
// receive are exercised together in both delivery modes.
func TestTwoStepSignOverlayIDCrossRejection(t *testing.T) {
	_, key := keyPairFromSeed(201)
	overlayA := bytes.Repeat([]byte{0xA1}, 32)
	overlayB := bytes.Repeat([]byte{0xB1}, 32)
	localID := bytes.Repeat([]byte{0x51}, 32)

	simplePayload, err := tl.Serialize(Message{Overlay: bytes.Repeat([]byte{0x77}, 32)}, true)
	if err != nil {
		t.Fatalf("serialize simple payload: %v", err)
	}
	fecPayload, err := tl.Serialize(Broadcast{
		Source:      ed25519Public(key),
		Certificate: CertificateEmpty{},
		Data:        bytes.Repeat([]byte{0xE1}, 700),
		Date:        888,
	}, true)
	if err != nil {
		t.Fatalf("serialize fec payload: %v", err)
	}

	for _, tc := range []struct {
		name      string
		payload   []byte
		peerCount int
		mode      BroadcastTwoStepMode
	}{
		{"simple", simplePayload, 3, BroadcastTwoStepModeSimple},
		{"fec", fecPayload, 5, BroadcastTwoStepModeFEC},
	} {
		t.Run(tc.name, func(t *testing.T) {
			date := uint32(time.Now().Unix())
			resultV1, signedV1 := twoStepSignTestSend(t, overlayA, false, key, localID, tc.payload, date, tc.peerCount)
			resultV2, signedV2 := twoStepSignTestSend(t, overlayA, true, key, localID, tc.payload, date, tc.peerCount)
			if resultV1.Mode != tc.mode || resultV2.Mode != tc.mode {
				t.Fatalf("send modes = %d/%d, want %d", resultV1.Mode, resultV2.Mode, tc.mode)
			}
			if !bytes.Equal(resultV1.BroadcastID, resultV2.BroadcastID) {
				t.Fatalf("binding the overlay changed the broadcast id: %x != %x", resultV1.BroadcastID, resultV2.BroadcastID)
			}

			t.Run("v2 accepted in its overlay", func(t *testing.T) {
				twoStepSignTestReceive(t, overlayA, true, localID, signedV2).requireAccepted(t, tc.payload)
			})
			t.Run("v1 accepted without the option", func(t *testing.T) {
				twoStepSignTestReceive(t, overlayA, false, localID, signedV1).requireAccepted(t, tc.payload)
			})
			t.Run("v2 rejected without the option", func(t *testing.T) {
				twoStepSignTestReceive(t, overlayA, false, localID, signedV2).requireBadSignature(t)
			})
			t.Run("v1 rejected with the option", func(t *testing.T) {
				twoStepSignTestReceive(t, overlayA, true, localID, signedV1).requireBadSignature(t)
			})
			t.Run("v2 rejected in another overlay", func(t *testing.T) {
				twoStepSignTestReceive(t, overlayB, true, localID, signedV2).requireBadSignature(t)
			})
			t.Run("v1 replays into another overlay without the option", func(t *testing.T) {
				// The weakness the option closes: the original form carries nothing
				// of the overlay, so it verifies wherever the key is authorized.
				twoStepSignTestReceive(t, overlayB, false, localID, signedV1).requireAccepted(t, tc.payload)
			})
		})
	}
}

// Binding the overlay changes the signed bytes only: the wire constructor,
// every wire field but the signature, and the broadcast id stay as they are.
func TestTwoStepSignOverlayIDChangesSignatureOnly(t *testing.T) {
	publicKey, key := keyPairFromSeed(202)
	overlayID := bytes.Repeat([]byte{0xC1}, 32)
	localID := bytes.Repeat([]byte{0x52}, 32)
	const date = 4242

	t.Run("simple", func(t *testing.T) {
		payload := []byte("candidate")
		_, signedV1 := twoStepSignTestSend(t, overlayID, false, key, localID, payload, date, 2)
		_, signedV2 := twoStepSignTestSend(t, overlayID, true, key, localID, payload, date, 2)

		for index := range signedV2 {
			v1 := *signedV1[index].(*BroadcastTwoStepSimple)
			v2 := *signedV2[index].(*BroadcastTwoStepSimple)

			id, err := v2.CalcID()
			if err != nil {
				t.Fatalf("calc broadcast id: %v", err)
			}
			toSign, err := tl.Serialize(BroadcastTwoStepSimpleToSignV2{Overlay: overlayID, ID: id, Data: v2.Data}, true)
			if err != nil {
				t.Fatalf("serialize toSignV2: %v", err)
			}
			if !ed25519.Verify(publicKey, toSign, v2.Signature) {
				t.Fatal("signature does not cover overlay.broadcastTwostepSimple.toSignV2 of the overlay short id")
			}
			if err = v2.VerifySignature(); err == nil {
				t.Fatal("overlay-bound signature also verifies as the original toSign object")
			}
			if err = v1.VerifySignature(); err != nil {
				t.Fatalf("signature without the option is not over the original toSign object: %v", err)
			}

			v1.Signature, v2.Signature = nil, nil
			wireV1, err := tl.Serialize(v1, true)
			if err != nil {
				t.Fatalf("serialize v1 wire message: %v", err)
			}
			wireV2, err := tl.Serialize(v2, true)
			if err != nil {
				t.Fatalf("serialize v2 wire message: %v", err)
			}
			if !bytes.Equal(wireV1, wireV2) {
				t.Fatal("binding the overlay changed the wire message beyond its signature")
			}
		}
	})

	t.Run("fec", func(t *testing.T) {
		payload := bytes.Repeat([]byte{0xD7}, 1024)
		_, signedV1 := twoStepSignTestSend(t, overlayID, false, key, localID, payload, date, 5)
		_, signedV2 := twoStepSignTestSend(t, overlayID, true, key, localID, payload, date, 5)

		for index := range signedV2 {
			v1 := *signedV1[index].(*BroadcastTwoStepFEC)
			v2 := *signedV2[index].(*BroadcastTwoStepFEC)

			id, err := v2.CalcID()
			if err != nil {
				t.Fatalf("calc broadcast id: %v", err)
			}
			toSign, err := tl.Serialize(BroadcastTwoStepFECToSignV2{Overlay: overlayID, ID: id, Seqno: v2.Seqno, Part: v2.Part}, true)
			if err != nil {
				t.Fatalf("serialize toSignV2: %v", err)
			}
			if !ed25519.Verify(publicKey, toSign, v2.Signature) {
				t.Fatal("signature does not cover overlay.broadcastTwostepFec.toSignV2 of the overlay short id")
			}
			if err = v2.VerifySignature(); err == nil {
				t.Fatal("overlay-bound signature also verifies as the original toSign object")
			}
			if err = v1.VerifySignature(); err != nil {
				t.Fatalf("signature without the option is not over the original toSign object: %v", err)
			}

			v1.Signature, v2.Signature = nil, nil
			wireV1, err := tl.Serialize(v1, true)
			if err != nil {
				t.Fatalf("serialize v1 wire message: %v", err)
			}
			wireV2, err := tl.Serialize(v2, true)
			if err != nil {
				t.Fatalf("serialize v2 wire message: %v", err)
			}
			if !bytes.Equal(wireV1, wireV2) {
				t.Fatal("binding the overlay changed the wire message beyond its signature")
			}
		}
	})
}

// The free function has no overlay to bind, so it keeps signing the original
// object whatever any receiver is configured with.
func TestSendBroadcastTwoStepWithoutOverlaySignsOriginalObject(t *testing.T) {
	_, key := keyPairFromSeed(203)
	peer := &mockBroadcastPeer{id: bytes.Repeat([]byte{0x62}, 32)}

	_, err := SendBroadcastTwoStep(context.Background(), BroadcastTwoStepSendRequest{
		Key:         key,
		LocalADNLID: bytes.Repeat([]byte{0x61}, 32),
		Payload:     []byte("payload"),
		PeerSet:     mockBroadcastPeerSet{peers: []BroadcastPeer{peer}},
	})
	if err != nil {
		t.Fatalf("send two-step broadcast: %v", err)
	}
	if err = peer.sent[0].(*BroadcastTwoStepSimple).VerifySignature(); err != nil {
		t.Fatalf("signature is not over the original toSign object: %v", err)
	}
}

// A part already verified in a live stream skips Ed25519 on its duplicates. In
// an overlay that binds its id that shortcut must still be keyed by the
// signature: the same part under a signature of the other form is verified in
// full and refused.
func TestTwoStepSignOverlayIDVerifiedPartCache(t *testing.T) {
	_, key := keyPairFromSeed(204)
	overlayID := bytes.Repeat([]byte{0xC2}, 32)
	localID := bytes.Repeat([]byte{0x53}, 32)
	payload := bytes.Repeat([]byte{0xD8}, 1024)
	date := uint32(time.Now().Unix())

	_, signedV1 := twoStepSignTestSend(t, overlayID, false, key, localID, payload, date, 5)
	_, signedV2 := twoStepSignTestSend(t, overlayID, true, key, localID, payload, date, 5)

	receiver := newTestBroadcastReceiver(t, overlayID)
	receiver.EnableBroadcastTwoStep(bytes.Repeat([]byte{0x5F}, 32), nil)
	receiver.SetBroadcastTwoStepSignOverlayID(true)
	source := &mockBroadcastPeer{id: localID}

	first := *signedV2[0].(*BroadcastTwoStepFEC)
	if err := receiver.HandleMessage(source, first); err != nil {
		t.Fatalf("first overlay-bound part: %v", err)
	}
	if err := receiver.HandleMessage(source, first); err != nil {
		t.Fatalf("duplicate of a verified overlay-bound part: %v", err)
	}

	foreign := *signedV1[0].(*BroadcastTwoStepFEC)
	if !bytes.Equal(foreign.Part, first.Part) || foreign.Seqno != first.Seqno {
		t.Fatal("test parts differ in more than their signature")
	}
	err := receiver.HandleMessage(source, foreign)
	if err == nil || !strings.Contains(err.Error(), "invalid broadcast signature") {
		t.Fatalf("verified part under an unbound signature: error = %v, want invalid broadcast signature", err)
	}
	if stats := receiver.BroadcastTwoStepStats(); stats.ActiveStreams != 1 || stats.CompletedTotal != 0 {
		t.Fatalf("stream state after a refused duplicate: %+v", stats)
	}
}

// The verified-part shortcut covers what the signature covers. A part verified
// while the overlay signed the original object is not taken as verified once
// the overlay binds its id: the shortcut would otherwise let it into a stream
// it could no longer be verified for.
func TestTwoStepSignOverlayIDVerifiedPartCacheFollowsOption(t *testing.T) {
	_, key := keyPairFromSeed(205)
	overlayID := bytes.Repeat([]byte{0xC3}, 32)
	localID := bytes.Repeat([]byte{0x54}, 32)
	payload := bytes.Repeat([]byte{0xD9}, 1024)

	_, signedV1 := twoStepSignTestSend(t, overlayID, false, key, localID, payload, uint32(time.Now().Unix()), 5)
	part := *signedV1[0].(*BroadcastTwoStepFEC)

	receiver := newTestBroadcastReceiver(t, overlayID)
	receiver.EnableBroadcastTwoStep(bytes.Repeat([]byte{0x5F}, 32), nil)
	source := &mockBroadcastPeer{id: localID}

	if err := receiver.HandleMessage(source, part); err != nil {
		t.Fatalf("first part: %v", err)
	}
	if err := receiver.HandleMessage(source, part); err != nil {
		t.Fatalf("duplicate of a verified part: %v", err)
	}

	receiver.SetBroadcastTwoStepSignOverlayID(true)
	err := receiver.HandleMessage(source, part)
	if err == nil || !strings.Contains(err.Error(), "invalid broadcast signature") {
		t.Fatalf("part verified as the original object, overlay now binds its id: error = %v, want invalid broadcast signature", err)
	}

	id, err := part.CalcID()
	if err != nil {
		t.Fatalf("calc broadcast id: %v", err)
	}
	sourceKey := part.Source.(keys.PublicKeyED25519).Key
	unbound := broadcastTwoStepPartFingerprint(nil, id, sourceKey, part.Seqno, part.Part, part.Signature)
	bound := broadcastTwoStepPartFingerprint(overlayID, id, sourceKey, part.Seqno, part.Part, part.Signature)
	if unbound == bound {
		t.Fatal("verified-part fingerprint ignores the signed overlay id")
	}
}

func BenchmarkTwoStepToSign(b *testing.B) {
	_, key := keyPairFromSeed(211)
	signer := ed25519BroadcastSigner(key)
	source := keys.PublicKeyED25519{Key: key.Public().(ed25519.PublicKey)}
	id := bytes.Repeat([]byte{0x32}, 32)

	for _, scheme := range []struct {
		name      string
		overlayID []byte
	}{
		{"v1", nil},
		{"v2", bytes.Repeat([]byte{0x33}, 32)},
	} {
		for _, size := range []int{768, 256 << 10} {
			payload := bytes.Repeat([]byte{0x31}, size)

			b.Run(fmt.Sprintf("fec/%s/size_%d/serialize", scheme.name, size), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := serializeBroadcastTwoStepFECToSign(scheme.overlayID, id, 1, payload); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run(fmt.Sprintf("fec/%s/size_%d/sign", scheme.name, size), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := signBroadcastTwoStepFECWithSigner(signer, scheme.overlayID, id, 1, payload); err != nil {
						b.Fatal(err)
					}
				}
			})
			signature, err := signBroadcastTwoStepFECWithSigner(signer, scheme.overlayID, id, 1, payload)
			if err != nil {
				b.Fatal(err)
			}
			b.Run(fmt.Sprintf("fec/%s/size_%d/verify", scheme.name, size), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if err := verifyBroadcastTwoStepFECSignature(source, scheme.overlayID, id, 1, payload, signature); err != nil {
						b.Fatal(err)
					}
				}
			})

			b.Run(fmt.Sprintf("simple/%s/size_%d/serialize", scheme.name, size), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := serializeBroadcastTwoStepSimpleToSign(scheme.overlayID, id, payload); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run(fmt.Sprintf("simple/%s/size_%d/sign", scheme.name, size), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := signBroadcastTwoStepSimpleWithSigner(signer, scheme.overlayID, id, payload); err != nil {
						b.Fatal(err)
					}
				}
			})
			simpleSignature, err := signBroadcastTwoStepSimpleWithSigner(signer, scheme.overlayID, id, payload)
			if err != nil {
				b.Fatal(err)
			}
			b.Run(fmt.Sprintf("simple/%s/size_%d/verify", scheme.name, size), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if err := verifyBroadcastTwoStepSimpleSignature(source, scheme.overlayID, id, payload, simpleSignature); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
