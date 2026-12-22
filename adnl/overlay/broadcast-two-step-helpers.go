package overlay

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"reflect"

	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/tl"
)

var (
	broadcastTwoStepSimpleToSignTLID   = tl.CRC("overlay.broadcastTwostepSimple.toSign id:int256 data:bytes = overlay.broadcastTwostepSimple.ToSign")
	broadcastTwoStepSimpleToSignV2TLID = tl.CRC("overlay.broadcastTwostepSimple.toSignV2 overlay:int256 id:int256 data:bytes = overlay.broadcastTwostepSimple.ToSign")
	broadcastTwoStepFECToSignTLID      = tl.CRC("overlay.broadcastTwostepFec.toSign id:int256 seqno:int part:bytes = overlay.broadcastTwostepFec.ToSign")
	broadcastTwoStepFECToSignV2TLID    = tl.CRC("overlay.broadcastTwostepFec.toSignV2 overlay:int256 id:int256 seqno:int part:bytes = overlay.broadcastTwostepFec.ToSign")
)

func calcBroadcastTwoStepID(source any, flags int32, date uint32, sourceADNL, dataHash []byte, dataSize, partSize uint32, extra []byte) ([]byte, error) {
	sourceID, err := tl.Hash(source)
	if err != nil {
		return nil, fmt.Errorf("failed to compute source key id: %w", err)
	}
	return calcBroadcastTwoStepIDFromSourceID(sourceID, flags, date, sourceADNL, dataHash, dataSize, partSize, extra)
}

func calcBroadcastTwoStepIDFromSourceID(sourceID []byte, flags int32, date uint32, sourceADNL, dataHash []byte, dataSize, partSize uint32, extra []byte) ([]byte, error) {
	broadcastID, err := tl.Hash(&BroadcastTwoStepID{
		Flags:      flags,
		Date:       date,
		Source:     sourceID,
		SourceADNL: sourceADNL,
		DataHash:   dataHash,
		DataSize:   dataSize,
		PartSize:   partSize,
		Extra:      extra,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to compute two-step broadcast id: %w", err)
	}
	return broadcastID, nil
}

func calcBroadcastTwoStepDataHash(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

// serializeBroadcastTwoStepSimpleToSign builds the bytes a two-step simple
// broadcast is signed over. A nil signedOverlayID selects
// overlay.broadcastTwostepSimple.toSign; otherwise it is the overlay short id
// bound by overlay.broadcastTwostepSimple.toSignV2, as the C++ node does for an
// overlay with twostep_sign_overlay_id_ (overlay/broadcast-twostep.cpp,
// simple_to_sign).
func serializeBroadcastTwoStepSimpleToSign(signedOverlayID, id, data []byte) ([]byte, error) {
	constructor := broadcastTwoStepSimpleToSignTLID
	if signedOverlayID != nil {
		constructor = broadcastTwoStepSimpleToSignV2TLID
	}

	toSign, err := beginBroadcastTwoStepToSign(constructor, signedOverlayID, id, broadcastTwoStepTLBytesSize(len(data)))
	if err != nil {
		return nil, fmt.Errorf("failed to serialize two-step simple for sign check: %w", err)
	}

	toSign, err = tl.AppendBytes(toSign, data)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize two-step simple for sign check: %w", err)
	}
	return toSign, nil
}

// serializeBroadcastTwoStepFECToSign is the FEC counterpart of
// serializeBroadcastTwoStepSimpleToSign: overlay.broadcastTwostepFec.toSign for
// a nil signedOverlayID, overlay.broadcastTwostepFec.toSignV2 otherwise.
func serializeBroadcastTwoStepFECToSign(signedOverlayID, id []byte, seqno uint32, part []byte) ([]byte, error) {
	constructor := broadcastTwoStepFECToSignTLID
	if signedOverlayID != nil {
		constructor = broadcastTwoStepFECToSignV2TLID
	}

	toSign, err := beginBroadcastTwoStepToSign(constructor, signedOverlayID, id, 4+broadcastTwoStepTLBytesSize(len(part)))
	if err != nil {
		return nil, fmt.Errorf("failed to serialize two-step fec for sign check: %w", err)
	}

	toSign = binary.LittleEndian.AppendUint32(toSign, seqno)
	toSign, err = tl.AppendBytes(toSign, part)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize two-step fec for sign check: %w", err)
	}
	return toSign, nil
}

// beginBroadcastTwoStepToSign allocates a whole to-sign object at once and
// writes its constructor and int256 fields. The caller appends tailSize more
// bytes; the payload is copied exactly once, into this buffer.
func beginBroadcastTwoStepToSign(constructor uint32, signedOverlayID, id []byte, tailSize int) ([]byte, error) {
	if len(id) != sha256.Size {
		return nil, fmt.Errorf("broadcast id should be %d bytes", sha256.Size)
	}
	if signedOverlayID != nil && len(signedOverlayID) != sha256.Size {
		return nil, fmt.Errorf("overlay id should be %d bytes", sha256.Size)
	}

	toSign := make([]byte, 0, 4+len(signedOverlayID)+len(id)+tailSize)
	toSign = binary.LittleEndian.AppendUint32(toSign, constructor)
	toSign = append(toSign, signedOverlayID...)
	return append(toSign, id...), nil
}

// broadcastTwoStepTLBytesSize is the wire size of a TL bytes field: a 1-, 4- or
// 8-byte length header and the payload, padded to a multiple of four. It only
// sizes the to-sign buffer; tl.AppendBytes does the encoding.
func broadcastTwoStepTLBytesSize(dataLen int) int {
	header := 1
	if dataLen >= 0xFE {
		header = 4
	}
	if dataLen >= 1<<24 {
		header = 8
	}
	return (header + dataLen + 3) &^ 3
}

func verifyBroadcastTwoStepSignature(source any, toSign, signature []byte) error {
	sourceKey, ok := source.(keys.PublicKeyED25519)
	if !ok || len(sourceKey.Key) != ed25519.PublicKeySize {
		return fmt.Errorf("invalid signer key format")
	}
	if !ed25519.Verify(sourceKey.Key, toSign, signature) {
		return fmt.Errorf("invalid broadcast signature")
	}
	return nil
}

func verifyBroadcastTwoStepSimpleSignature(source any, signedOverlayID, id, data, signature []byte) error {
	toSign, err := serializeBroadcastTwoStepSimpleToSign(signedOverlayID, id, data)
	if err != nil {
		return err
	}
	return verifyBroadcastTwoStepSignature(source, toSign, signature)
}

func signBroadcastTwoStepSimple(key ed25519.PrivateKey, id, data []byte) ([]byte, error) {
	return signBroadcastTwoStepSimpleWithSigner(ed25519BroadcastSigner(key), nil, id, data)
}

func signBroadcastTwoStepSimpleWithSigner(signer BroadcastSigner, signedOverlayID, id, data []byte) ([]byte, error) {
	toSign, err := serializeBroadcastTwoStepSimpleToSign(signedOverlayID, id, data)
	if err != nil {
		return nil, err
	}

	return signBroadcastTwoStepPayload(signer, toSign)
}

func verifyBroadcastTwoStepFECSignature(source any, signedOverlayID, id []byte, seqno uint32, part, signature []byte) error {
	toSign, err := serializeBroadcastTwoStepFECToSign(signedOverlayID, id, seqno, part)
	if err != nil {
		return err
	}
	return verifyBroadcastTwoStepSignature(source, toSign, signature)
}

func signBroadcastTwoStepFEC(key ed25519.PrivateKey, id []byte, seqno uint32, part []byte) ([]byte, error) {
	return signBroadcastTwoStepFECWithSigner(ed25519BroadcastSigner(key), nil, id, seqno, part)
}

func signBroadcastTwoStepFECWithSigner(signer BroadcastSigner, signedOverlayID, id []byte, seqno uint32, part []byte) ([]byte, error) {
	toSign, err := serializeBroadcastTwoStepFECToSign(signedOverlayID, id, seqno, part)
	if err != nil {
		return nil, err
	}

	return signBroadcastTwoStepPayload(signer, toSign)
}

func signBroadcastTwoStepPayload(signer BroadcastSigner, payload []byte) ([]byte, error) {
	signature, err := signer.Sign(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to sign broadcast: %w", err)
	}
	if len(signature) != ed25519.SignatureSize {
		return nil, fmt.Errorf("broadcast signature should be %d bytes", ed25519.SignatureSize)
	}

	return signature, nil
}

func checkBroadcastTwoStepSignKey(source any, key ed25519.PrivateKey) error {
	sourceKey, ok := source.(keys.PublicKeyED25519)
	if !ok {
		return fmt.Errorf("unsupported source type %s", reflect.TypeOf(source).String())
	}
	if !sourceKey.Key.Equal(key.Public()) {
		return fmt.Errorf("incorrect private key")
	}
	return nil
}

func (t *BroadcastTwoStepSimple) CalcID() ([]byte, error) {
	if uint64(len(t.Data)) > math.MaxUint32 {
		return nil, fmt.Errorf("data is too large")
	}

	dataHash := calcBroadcastTwoStepDataHash(t.Data)
	dataSize := uint32(len(t.Data))
	return calcBroadcastTwoStepID(t.Source, t.Flags, t.Date, t.SourceADNL, dataHash, dataSize, dataSize, t.Extra)
}

// ToSign, VerifySignature and Sign work on the message alone, so they use the
// overlay-unbound overlay.broadcastTwostepSimple.toSign object. An overlay with
// SetBroadcastTwoStepSignOverlayID signs BroadcastTwoStepSimpleToSignV2 instead.
func (t *BroadcastTwoStepSimple) ToSign() (*BroadcastTwoStepSimpleToSign, error) {
	id, err := t.CalcID()
	if err != nil {
		return nil, err
	}
	return &BroadcastTwoStepSimpleToSign{
		ID:   id,
		Data: t.Data,
	}, nil
}

func (t *BroadcastTwoStepSimple) VerifySignature() error {
	id, err := t.CalcID()
	if err != nil {
		return err
	}
	return verifyBroadcastTwoStepSimpleSignature(t.Source, nil, id, t.Data, t.Signature)
}

func (t *BroadcastTwoStepSimple) Sign(key ed25519.PrivateKey) error {
	if err := checkBroadcastTwoStepSignKey(t.Source, key); err != nil {
		return err
	}

	id, err := t.CalcID()
	if err != nil {
		return err
	}
	t.Signature, err = signBroadcastTwoStepSimple(key, id, t.Data)
	return nil
}

func (t *BroadcastTwoStepFEC) CalcID() ([]byte, error) {
	if uint64(len(t.Part)) > math.MaxUint32 {
		return nil, fmt.Errorf("part is too large")
	}
	return calcBroadcastTwoStepID(t.Source, t.Flags, t.Date, t.SourceADNL, t.DataHash, t.DataSize, uint32(len(t.Part)), t.Extra)
}

// ToSign, VerifySignature and Sign work on the message alone, so they use the
// overlay-unbound overlay.broadcastTwostepFec.toSign object. An overlay with
// SetBroadcastTwoStepSignOverlayID signs BroadcastTwoStepFECToSignV2 instead.
func (t *BroadcastTwoStepFEC) ToSign() (*BroadcastTwoStepFECToSign, error) {
	id, err := t.CalcID()
	if err != nil {
		return nil, err
	}
	return &BroadcastTwoStepFECToSign{
		ID:    id,
		Seqno: t.Seqno,
		Part:  t.Part,
	}, nil
}

func (t *BroadcastTwoStepFEC) VerifySignature() error {
	id, err := t.CalcID()
	if err != nil {
		return err
	}
	return verifyBroadcastTwoStepFECSignature(t.Source, nil, id, t.Seqno, t.Part, t.Signature)
}

func (t *BroadcastTwoStepFEC) Sign(key ed25519.PrivateKey) error {
	if err := checkBroadcastTwoStepSignKey(t.Source, key); err != nil {
		return err
	}

	id, err := t.CalcID()
	if err != nil {
		return err
	}
	t.Signature, err = signBroadcastTwoStepFEC(key, id, t.Seqno, t.Part)
	return nil
}

// broadcastTwoStepPartFingerprint identifies one verified FEC part together
// with everything its signature covers. signedOverlayID is what the to-sign
// object binds beyond the broadcast id (nil for the original form), so a part
// verified under one form is never taken as verified under the other.
func broadcastTwoStepPartFingerprint(signedOverlayID, id, sourceKey []byte, seqno uint32, part, signature []byte) [32]byte {
	hash := sha256.New()
	hash.Write(signedOverlayID)
	hash.Write(id)
	hash.Write(sourceKey)
	var sequence [4]byte
	binary.LittleEndian.PutUint32(sequence[:], seqno)
	hash.Write(sequence[:])
	hash.Write(part)
	hash.Write(signature)
	var result [32]byte
	hash.Sum(result[:0])
	return result
}
