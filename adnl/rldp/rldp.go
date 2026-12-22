package rldp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/xssnick/tonutils-go/tl"
)

var answerID, messagePartV2ID uint32

func init() {
	tl.Register(Query{}, "rldp.query query_id:int256 max_answer_size:long timeout:int data:bytes = rldp.Message")
	answerID = tl.Register(Answer{}, "rldp.answer query_id:int256 data:bytes = rldp.Message")
	tl.Register(Message{}, "rldp.message id:int256 data:bytes = rldp.Message")
	tl.Register(Confirm{}, "rldp.confirm transfer_id:int256 part:int seqno:int = rldp.MessagePart")
	tl.Register(ConfirmV2{}, "rldp2.confirm transfer_id:int256 part:int max_seqno:int received_mask:int received_count:int = rldp2.MessagePart")
	tl.Register(Complete{}, "rldp.complete transfer_id:int256 part:int = rldp.MessagePart")
	tl.Register(CompleteV2{}, "rldp2.complete transfer_id:int256 part:int = rldp2.MessagePart")
	tl.Register(MessagePart{}, "rldp.messagePart transfer_id:int256 fec_type:fec.Type part:int total_size:long seqno:int data:bytes = rldp.MessagePart")
	messagePartV2ID = tl.Register(MessagePartV2{}, "rldp2.messagePart transfer_id:int256 fec_type:fec.Type part:int total_size:long seqno:int data:bytes = rldp2.MessagePart")
}

type Query struct {
	ID            []byte `tl:"int256"`
	MaxAnswerSize uint64 `tl:"long"`
	Timeout       uint32 `tl:"int"`
	Data          any    `tl:"bytes struct boxed"`
}

type Answer struct {
	ID   []byte `tl:"int256"`
	Data []byte `tl:"bytes"`
}

// Reserve the usual four-byte TL length before appending the boxed payload.
// RemapSliceAsTLBytes also handles short and extended length fields.
func serializeAnswer(queryID []byte, answer tl.Serializable) ([]byte, error) {
	if len(queryID) != 32 && len(queryID) != 0 {
		return nil, fmt.Errorf("invalid int256 size %d for query ID", len(queryID))
	}

	const header = 4 + 32
	data := make([]byte, header+4, 128)
	binary.LittleEndian.PutUint32(data, answerID)
	copy(data[4:header], queryID)
	data, err := tl.Append(data, answer, true)
	if err != nil {
		return nil, err
	}
	if uint64(len(data)-header-4) >= 1<<32 {
		return nil, errors.New("answer exceeds TL bytes length limit")
	}
	return tl.RemapSliceAsTLBytes(data, header), nil
}

type Message struct {
	ID   []byte `tl:"int256"`
	Data []byte `tl:"bytes"`
}

type Confirm struct {
	TransferID []byte `tl:"int256"`
	Part       uint32 `tl:"int"`
	Seqno      uint32 `tl:"int"`
}

type ConfirmV2 struct {
	TransferID    []byte `tl:"int256"`
	Part          uint32 `tl:"int"`
	MaxSeqno      uint32 `tl:"int"`
	ReceivedMask  uint32 `tl:"int"`
	ReceivedCount uint32 `tl:"int"`
}

type Complete struct {
	TransferID []byte `tl:"int256"`
	Part       uint32 `tl:"int"`
}

type CompleteV2 struct {
	TransferID []byte `tl:"int256"`
	Part       uint32 `tl:"int"`
}

type MessagePart struct {
	TransferID []byte // `tl:"int256"`
	FecType    FEC    // `tl:"struct boxed [fec.roundRobin,fec.raptorQ,fec.online]"`
	Part       uint32 // `tl:"int"`
	TotalSize  uint64 // `tl:"long"`
	Seqno      uint32 // `tl:"int"`
	Data       []byte // `tl:"bytes"`
}

type parsedMessagePart struct {
	transferID []byte
	fecType    FEC
	part       uint32
	totalSize  uint64
	seqno      uint32
	data       []byte
}

func parseMessagePartNoCopy(data []byte) (parsedMessagePart, []byte, error) {
	if len(data) < 56 {
		return parsedMessagePart{}, nil, errors.New("message part is too short")
	}

	transferID := data[:32:32]

	fec, data, err := parseFEC(data[32:])
	if err != nil {
		return parsedMessagePart{}, nil, err
	}

	if len(data) < 20 {
		return parsedMessagePart{}, nil, errors.New("message part is too short")
	}

	part := binary.LittleEndian.Uint32(data)
	size := binary.LittleEndian.Uint64(data[4:])
	seq := binary.LittleEndian.Uint32(data[12:])

	payload, data, err := tl.FromBytesNoCopy(data[16:])
	if err != nil {
		return parsedMessagePart{}, nil, fmt.Errorf("tl.FromBytesNoCopy: %w", err)
	}

	return parsedMessagePart{
		transferID: transferID,
		fecType:    fec,
		part:       part,
		totalSize:  size,
		seqno:      seq,
		data:       payload,
	}, data, nil
}

func (m *MessagePart) Parse(data []byte) ([]byte, error) {
	if len(data) < 56 {
		return nil, errors.New("message part is too short")
	}

	transfer := make([]byte, 32)
	copy(transfer, data)

	fec, data, err := parseFEC(data[32:])
	if err != nil {
		return nil, err
	}

	if len(data) < 20 {
		return nil, errors.New("message part is too short")
	}

	part := binary.LittleEndian.Uint32(data)
	size := binary.LittleEndian.Uint64(data[4:])
	seq := binary.LittleEndian.Uint32(data[12:])

	slc, data, err := tl.FromBytes(data[16:])
	if err != nil {
		return nil, fmt.Errorf("tl.FromBytes: %v", err)
	}

	m.TransferID = transfer
	m.FecType = fec
	m.Part = part
	m.TotalSize = size
	m.Seqno = seq
	m.Data = slc

	return data, nil
}

func (m *MessagePart) ParseNoCopy(data []byte) ([]byte, error) {
	parsed, data, err := parseMessagePartNoCopy(data)
	if err != nil {
		return nil, err
	}

	m.TransferID = parsed.transferID
	m.FecType = parsed.fecType
	m.Part = parsed.part
	m.TotalSize = parsed.totalSize
	m.Seqno = parsed.seqno
	m.Data = parsed.data

	return data, nil
}

func (m *MessagePart) Serialize(buf *bytes.Buffer) error {
	// Both supported FEC constructors are fixed-size TL leaves. Encode the
	// boxed header directly instead of invoking TL reflection per symbol.
	var header [16]byte
	switch m.FecType.(type) {
	case FECRaptorQ:
		binary.LittleEndian.PutUint32(header[:], idFECRaptorQ)
	case FECRoundRobin:
		binary.LittleEndian.PutUint32(header[:], idFECRoundRobin)
	default:
		return errors.New("invalid fec type")
	}

	if len(m.TransferID) == 0 {
		buf.Write(make([]byte, 32))
	} else if len(m.TransferID) != 32 {
		return errors.New("invalid transfer id")
	} else {
		buf.Write(m.TransferID)
	}

	binary.LittleEndian.PutUint32(header[4:], m.FecType.GetDataSize())
	binary.LittleEndian.PutUint32(header[8:], m.FecType.GetSymbolSize())
	binary.LittleEndian.PutUint32(header[12:], m.FecType.GetSymbolsCount())
	buf.Write(header[:])

	tmp := make([]byte, 16)
	binary.LittleEndian.PutUint32(tmp, m.Part)
	binary.LittleEndian.PutUint64(tmp[4:], m.TotalSize)
	binary.LittleEndian.PutUint32(tmp[12:], m.Seqno)
	buf.Write(tmp)

	return tl.ToBytesToBuffer(buf, m.Data)
}

type MessagePartV2 struct {
	TransferID []byte `tl:"int256"`
	FecType    FEC    `tl:"struct boxed [fec.roundRobin,fec.raptorQ,fec.online]"`
	Part       uint32 `tl:"int"`
	TotalSize  uint64 `tl:"long"`
	Seqno      uint32 `tl:"int"`
	Data       []byte `tl:"bytes"`
}

func (m *MessagePartV2) Parse(data []byte) ([]byte, error) {
	if len(data) < 56 {
		return nil, errors.New("message part is too short")
	}

	transfer := make([]byte, 32)
	copy(transfer, data)

	fec, data, err := parseFEC(data[32:])
	if err != nil {
		return nil, err
	}

	if len(data) < 20 {
		return nil, errors.New("message part is too short")
	}

	part := binary.LittleEndian.Uint32(data)
	size := binary.LittleEndian.Uint64(data[4:])
	seq := binary.LittleEndian.Uint32(data[12:])

	slc, data, err := tl.FromBytes(data[16:])
	if err != nil {
		return nil, fmt.Errorf("tl.FromBytes: %v", err)
	}

	m.TransferID = transfer
	m.FecType = fec
	m.Part = part
	m.TotalSize = size
	m.Seqno = seq
	m.Data = slc

	return data, nil
}

func (m *MessagePartV2) ParseNoCopy(data []byte) ([]byte, error) {
	parsed, data, err := parseMessagePartNoCopy(data)
	if err != nil {
		return nil, err
	}

	m.TransferID = parsed.transferID
	m.FecType = parsed.fecType
	m.Part = parsed.part
	m.TotalSize = parsed.totalSize
	m.Seqno = parsed.seqno
	m.Data = parsed.data

	return data, nil
}

func (m *MessagePartV2) Serialize(buf *bytes.Buffer) error {
	// The boxed constructor differs, but the body is identical to v1.
	return (*MessagePart)(m).Serialize(buf)
}
