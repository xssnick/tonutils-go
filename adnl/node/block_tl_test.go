package node

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"testing"

	"github.com/xssnick/tonutils-go/tl"
	"github.com/xssnick/tonutils-go/ton"
)

func testBlockIDExt(seqno uint32) ton.BlockIDExt {
	return ton.BlockIDExt{
		Workchain: 0,
		Shard:     int64(-1 << 63),
		SeqNo:     seqno,
		RootHash:  bytes.Repeat([]byte{0x11}, 32),
		FileHash:  bytes.Repeat([]byte{0x22}, 32),
	}
}

func parseBoxedForTest(t *testing.T, obj tl.Serializable) any {
	t.Helper()

	raw, err := tl.Serialize(obj, true)
	if err != nil {
		t.Fatalf("serialize %T: %v", obj, err)
	}

	var parsed any
	if _, err = tl.Parse(&parsed, raw, true); err != nil {
		t.Fatalf("parse %T: %v", obj, err)
	}
	return parsed
}

func TestNodeAdditionalTLRoundTrip(t *testing.T) {
	block := testBlockIDExt(1)
	signature := BlockSignature{
		Who:       bytes.Repeat([]byte{0x33}, 32),
		Signature: []byte{0x44, 0x55},
	}
	signatureSet := SignatureSetOrdinary{
		CatchainSeqno:    7,
		ValidatorSetHash: 8,
		Signatures:       []BlockSignature{signature},
	}
	candidateHash := ton.ConsensusCandidateHashDataOrdinary{
		Block:            block,
		CollatedFileHash: bytes.Repeat([]byte{0x66}, 32),
		Parent:           ton.ConsensusCandidateWithoutParents{},
	}

	cases := []tl.Serializable{
		SessionID{Workchain: 0, Shard: int64(-1 << 63), CCSeqno: 7, OptsHash: bytes.Repeat([]byte{0x05}, 32)},
		ShardID{Workchain: 0, Shard: int64(-1 << 63)},
		PrivateBlockOverlayID{ZeroStateFileHash: bytes.Repeat([]byte{0x01}, 32), Nodes: [][]byte{bytes.Repeat([]byte{0x02}, 32)}},
		CustomOverlayID{ZeroStateFileHash: bytes.Repeat([]byte{0x01}, 32), Name: "test", Nodes: [][]byte{bytes.Repeat([]byte{0x02}, 32)}},
		FastSyncOverlayID{ZeroStateFileHash: bytes.Repeat([]byte{0x01}, 32), Shard: ShardID{Workchain: 0, Shard: int64(-1 << 63)}},
		ConsensusOverlayID{SessionID: bytes.Repeat([]byte{0x03}, 32), Nodes: [][]byte{bytes.Repeat([]byte{0x04}, 32)}},
		signatureSet,
		SignatureSetSimplex{
			Final:            true,
			CatchainSeqno:    7,
			ValidatorSetHash: 8,
			Signatures:       []BlockSignature{signature},
			SessionID:        bytes.Repeat([]byte{0x77}, 32),
			Slot:             9,
			Candidate:        candidateHash,
		},
		BlockBroadcastCompressed{ID: block, CatchainSeqno: 7, ValidatorSetHash: 8, Compressed: []byte{0x01}},
		BlockBroadcastCompressedData{Signatures: []BlockSignature{signature}, ProofData: []byte{0x02}},
		BlockBroadcastCompressedV2{
			ID:             block,
			SignatureSet:   signatureSet,
			Proof:          []byte{0x03},
			DataCompressed: []byte{0x04},
		},
		NewBlockCandidateBroadcast{ID: block, CatchainSeqno: 7, ValidatorSetHash: 8, CollatorSignature: signature, Data: []byte{0x05}},
		NewBlockCandidateBroadcastCompressed{ID: block, CatchainSeqno: 7, ValidatorSetHash: 8, CollatorSignature: signature, Compressed: []byte{0x06}},
		NewBlockCandidateBroadcastCompressedV2{ID: block, CatchainSeqno: 7, ValidatorSetHash: 8, CollatorSignature: signature, Compressed: []byte{0x07}},
	}

	for _, tc := range cases {
		if got := parseBoxedForTest(t, tc); got == nil {
			t.Fatalf("nil result for %T", tc)
		}
	}
}

type ProtectedOverlayIDTestFields struct {
	Current any `tl:"struct boxed [tonNode.protectedOverlayId]"`
	Legacy  any `tl:"struct boxed [tonNode.fastSyncOverlayId]"`
}

func init() {
	tl.Register(ProtectedOverlayIDTestFields{}, "")
}

func TestProtectedOverlayIDConstructorNames(t *testing.T) {
	id := FastSyncOverlayID{ZeroStateFileHash: bytes.Repeat([]byte{0xa5}, 32), Shard: ShardID{Workchain: -1, Shard: -1 << 63}}
	raw, err := tl.Serialize(ProtectedOverlayIDTestFields{Current: id, Legacy: id}, false)
	if err != nil {
		t.Fatal(err)
	}
	const size = 4 + 32 + 4 + 8
	if len(raw) != 2*size || binary.LittleEndian.Uint32(raw) != 0x1af10554 || !bytes.Equal(raw[:size], raw[size:]) {
		t.Fatalf("protected overlay wire IDs differ: %x", raw)
	}
	var decoded ProtectedOverlayIDTestFields
	rest, err := tl.Parse(&decoded, raw, false)
	if err != nil || len(rest) != 0 {
		t.Fatalf("decode both constructor names: %v, remaining %d", err, len(rest))
	}
	for _, value := range []any{decoded.Current, decoded.Legacy} {
		got, ok := value.(FastSyncOverlayID)
		if !ok || got.Shard != id.Shard || !bytes.Equal(got.ZeroStateFileHash, id.ZeroStateFileHash) {
			t.Fatalf("decoded overlay ID: %#v", value)
		}
	}
}

func TestBlockDownloadWireConstructors(t *testing.T) {
	id := testBlockIDExt(45)
	raw := DataFull{ID: id, Proof: []byte{0x11}, Block: []byte{0xbc}, IsLink: true}
	compressed := DataFullCompressed{ID: id, Compressed: []byte{0xaa}, IsLink: true}
	improved := DataFullCompressedV2{ID: id, Proof: []byte{0x21, 0x22}, BlockCompressed: []byte{0x01, 0x23}, IsLink: true}
	// Constructor IDs are the published ton_api.tl CRCs. The batch carries
	// a boxed DataFull union per element, including legacy and empty replies.
	for _, tc := range []struct {
		constructor uint32
		value       any
	}{
		{0x6a27c49d, DownloadBlockFull{Block: id}},
		{0x6ea0374a, DownloadNextBlockFull{PrevBlock: id}},
		{0xc4bcf88f, DownloadNextBlocksFull{PrevBlock: id, MaxBlocks: 3}},
		{0xbe589f93, raw},
		{0x463d2ca5, compressed},
		{0xb49b7854, improved},
		{0x576e85ca, DataFullEmpty{}},
		{0x476cdac5, NextBlocksFull{Blocks: []any{improved, raw, compressed, DataFullEmpty{}}}},
	} {
		data, err := tl.Serialize(tc.value, true)
		if err != nil {
			t.Fatalf("encode %T: %v", tc.value, err)
		}
		if got := binary.LittleEndian.Uint32(data); got != tc.constructor {
			t.Fatalf("%T id %08x want %08x", tc.value, got, tc.constructor)
		}
		if tc.constructor == 0xb49b7854 {
			// After the bare 80-byte blockIdExt: flags, two separately
			// padded TL byte strings and BoolTrue.
			wantTail := []byte{0, 0, 0, 0, 2, 0x21, 0x22, 0, 2, 1, 0x23, 0, 0xb5, 0x75, 0x72, 0x99}
			if !bytes.Equal(data[84:], wantTail) {
				t.Fatalf("dataFullCompressedV2 fields = %x", data[84:])
			}
		}
		var got any
		rest, err := tl.Parse(&got, data, true)
		if err != nil || len(rest) != 0 || !reflect.DeepEqual(got, tc.value) {
			t.Fatalf("decode %T: got %#v, remaining %d, err %v", tc.value, got, len(rest), err)
		}
	}
}
