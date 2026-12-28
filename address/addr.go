package address

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/xssnick/tonutils-go/crc16"
	"strconv"
	"strings"
)

type AddrType int

const (
	NoneAddress AddrType = 0
	ExtAddress  AddrType = 1
	StdAddress  AddrType = 2
	VarAddress  AddrType = 3
)

const MasterchainID int32 = -1

type Address struct {
	flags     flags
	addrType  AddrType
	workchain int32
	bitsLen   uint
	data      []byte
	anycast   *Anycast
}

type Anycast struct {
	depth  uint
	prefix []byte
}

type flags struct {
	bounceable bool
	testnet    bool
}

func NewAddress(flags byte, workchain byte, data []byte) *Address {
	return &Address{
		flags:     parseFlags(flags),
		addrType:  StdAddress,
		workchain: int32(int8(workchain)),
		bitsLen:   256,
		data:      data,
	}
}

// addrWithStdData combines a standard address with its 32 data bytes in one
// size-classed allocation. A standard address is always exactly 256 bits, and
// nothing here grows a.data — the slice is capped to its length, so any append
// reallocates — which makes pointing it at the embedded array safe.
type addrWithStdData struct {
	a   Address
	buf [32]byte
}

// NewStdAddressBuffer allocates a standard address together with its data and
// returns the address plus the buffer the caller must fill with the 32 address
// bytes. Parsing an address otherwise costs two objects where one will do, and
// addresses are parsed once per message on the collation's hot path.
func NewStdAddressBuffer(flags byte, workchain byte) (*Address, []byte) {
	x := new(addrWithStdData)
	x.a = Address{
		flags:     parseFlags(flags),
		addrType:  StdAddress,
		workchain: int32(int8(workchain)),
		bitsLen:   256,
		data:      x.buf[:],
	}
	return &x.a, x.buf[:]
}

func NewAnycast(depth uint, prefix []byte) *Anycast {
	return &Anycast{
		depth:  depth,
		prefix: append([]byte{}, prefix...),
	}
}

func NewAddressVar(flags byte, workchain int32, bitsLen uint, data []byte) *Address {
	return &Address{
		flags:     parseFlags(flags),
		addrType:  VarAddress,
		workchain: workchain,
		bitsLen:   bitsLen,
		data:      data,
	}
}

func NewAddressExt(flags byte, bitsLen uint, data []byte) *Address {
	return &Address{
		flags:     parseFlags(flags),
		addrType:  ExtAddress,
		workchain: 0,
		bitsLen:   bitsLen,
		data:      data,
	}
}

func NewAddressNone() *Address {
	return &Address{
		addrType: NoneAddress,
	}
}

func (a *Address) IsAddrNone() bool {
	return a.addrType == NoneAddress
}

func (a *Address) Type() AddrType {
	return a.addrType
}

func (a *Address) BitsLen() uint {
	return a.bitsLen
}

func (a *Address) StringRaw() string {
	switch a.addrType {
	case NoneAddress:
		return "NONE"
	case StdAddress:
		var buf [69]byte // "-128:" plus a 256-bit account ID in hex
		dst := strconv.AppendInt(buf[:0], int64(a.workchain), 10)
		dst = append(dst, ':')
		return string(hex.AppendEncode(dst, a.data))
	default:
		return "NOT_SUPPORTED"
	}
}

func (a *Address) String() string {
	switch a.addrType {
	case NoneAddress:
		return "NONE"
	case StdAddress:
		var encoded [48]byte
		a.encodeStandard(encoded[:])
		return string(encoded[:])
	case ExtAddress:
		address := make([]byte, 1+4+len(a.data))

		address[0] = a.FlagsToByte()
		binary.BigEndian.PutUint32(address[1:], uint32(a.bitsLen))
		copy(address[5:], a.data)

		return fmt.Sprintf("EXT:%s", hex.EncodeToString(address))
	case VarAddress:
		address := make([]byte, 1+4+4+len(a.data))

		address[0] = a.FlagsToByte()
		binary.BigEndian.PutUint32(address[1:], uint32(a.workchain))
		binary.BigEndian.PutUint32(address[5:], uint32(a.bitsLen))
		copy(address[9:], a.data)

		return fmt.Sprintf("VAR:%s", hex.EncodeToString(address))
	default:
		return "NOT_SUPPORTED"
	}
}

func (a *Address) encodeStandard(dst []byte) {
	var raw [36]byte
	copy(raw[:34], a.prepareChecksumData())
	binary.BigEndian.PutUint16(raw[34:], crc16.ChecksumXMODEM(raw[:34]))
	base64.RawURLEncoding.Encode(dst, raw[:])
}

func (a *Address) MarshalJSON() ([]byte, error) {
	// Standard addresses always encode to 48 URL-safe base64 characters.
	if a.addrType == StdAddress {
		out := make([]byte, 50)
		out[0], out[49] = '"', '"'
		a.encodeStandard(out[1:49])
		return out, nil
	}
	return strconv.AppendQuote(nil, a.String()), nil
}

func (a *Address) UnmarshalJSON(data []byte) error {
	if len(data) < 2 || data[0] != '"' || data[len(data)-1] != '"' {
		return fmt.Errorf("invalid data")
	}

	data = data[1 : len(data)-1]
	strData := string(data)

	var (
		addr *Address
		err  error
	)

	if strData == "NONE" {
		addr = NewAddressNone()
	} else if strData == "NOT_SUPPORTED" {
		return fmt.Errorf("not supported address")
	} else if len(strData) >= 9 && strData[:4] == "EXT:" {
		strData = strData[4:]

		b, err := hex.DecodeString(strData)
		if err != nil {
			return err
		}

		if len(b) < 5 {
			return fmt.Errorf("invalid ext address")
		}

		addr = NewAddressExt(
			b[0],
			uint(binary.BigEndian.Uint32(b[1:5])),
			b[5:],
		)

	} else if len(strData) >= 13 && strData[:4] == "VAR:" {
		strData = strData[4:]

		b, err := hex.DecodeString(strData)
		if err != nil {
			return err
		}

		if len(b) < 9 {
			return fmt.Errorf("invalid var address")
		}

		addr = NewAddressVar(
			b[0],
			int32(binary.BigEndian.Uint32(b[1:5])),
			uint(binary.BigEndian.Uint32(b[5:9])),
			b[9:],
		)
	} else {
		addr, err = ParseAddr(strData)
		if err != nil {
			return err
		}
	}

	*a = *addr

	return nil
}

func MustParseAddr(addr string) *Address {
	a, err := ParseAddr(addr)
	if err != nil {
		panic(err)
	}
	return a
}

func MustParseRawAddr(addr string) *Address {
	a, err := ParseRawAddr(addr)
	if err != nil {
		panic(err)
	}
	return a
}

func (a *Address) FlagsToByte() (flags byte) {
	// TODO check this magic...
	flags = 0b00010001
	if !a.flags.bounceable {
		setBit(&flags, 6)
	}
	if a.flags.testnet {
		setBit(&flags, 7)
	}
	return flags
}

func parseFlags(data byte) flags {
	return flags{
		bounceable: !hasBit(data, 6),
		testnet:    hasBit(data, 7),
	}
}

func ParseAddr(addr string) (*Address, error) {
	data, err := base64.RawURLEncoding.DecodeString(addr)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(addr)
		if err != nil {
			return nil, err
		}
	}

	if len(data) != 36 {
		return nil, errors.New("incorrect address data " + addr)
	}

	checksum := data[len(data)-2:]
	if crc16.ChecksumXMODEM(data[:len(data)-2]) != binary.BigEndian.Uint16(checksum) {
		return nil, errors.New("invalid address")
	}

	// user-friendly address tag is 0x11 (bounceable) or 0x51 (non-bounceable),
	// optionally with the 0x80 testnet-only bit set
	if tag := data[0] &^ 0x80; tag != 0x11 && tag != 0x51 {
		return nil, errors.New("unknown address tag " + addr)
	}

	a := NewAddress(data[0], data[1], data[2:len(data)-2])
	return a, nil
}

func ParseRawAddr(addr string) (*Address, error) {
	chain, account, ok := strings.Cut(addr, ":")
	if !ok {
		return nil, fmt.Errorf("invalid address format")
	}

	if len(account) != 64 {
		// Preserve the original precedence of malformed hex and length errors.
		if _, err := hex.DecodeString(account); err != nil {
			return nil, err
		}
		return nil, errors.New("incorrect address data length")
	}

	a, data := NewStdAddressBuffer(0, 0)
	if _, err := hex.Decode(data, []byte(account)); err != nil {
		return nil, err
	}

	wc, err := strconv.ParseInt(chain, 10, 8)
	if err != nil {
		return nil, err
	}
	a.workchain = int32(wc)
	return a, nil
}

func (a *Address) Checksum() uint16 {
	return crc16.ChecksumXMODEM(a.prepareChecksumData())
}

func (a *Address) prepareChecksumData() []byte {
	var data [34]byte
	data[0] = a.FlagsToByte()
	data[1] = byte(a.workchain)
	copy(data[2:34], a.data)
	return data[:]
}

func (a *Address) Dump() string {
	return fmt.Sprintf("human-readable address: %s isBounceable: %t, isTestnetOnly: %t, data.len: %d", a, a.IsBounceable(), a.IsTestnetOnly(), len(a.data))
}

func (a *Address) SetBounce(bouncable bool) {
	a.flags.bounceable = bouncable
}

func (a *Address) Bounce(bounce bool) *Address {
	x := a.Copy()
	x.flags.bounceable = bounce
	return x
}

func (a *Address) Testnet(testnet bool) *Address {
	x := a.Copy()
	x.flags.testnet = testnet
	return x
}

func (a *Address) IsBounceable() bool {
	return a.flags.bounceable
}

func (a *Address) Copy() *Address {
	cp := &Address{
		flags:     a.flags,
		addrType:  a.addrType,
		workchain: a.workchain,
		bitsLen:   a.bitsLen,
		data:      append(make([]byte, 0, len(a.data)), a.data...),
	}
	if a.anycast != nil {
		cp.anycast = a.anycast.Copy()
	}
	return cp
}

func (a *Address) SetTestnetOnly(testnetOnly bool) {
	a.flags.testnet = testnetOnly
}

func (a *Address) IsTestnetOnly() bool {
	return a.flags.testnet
}

func (a *Address) Workchain() int32 {
	return a.workchain
}

func (a *Address) Data() []byte {
	return a.data
}

func (a *Address) Anycast() *Anycast {
	if a == nil || a.anycast == nil {
		return nil
	}
	return a.anycast.Copy()
}

func (a *Address) SetAnycast(anycast *Anycast) {
	if anycast == nil {
		a.anycast = nil
		return
	}
	a.anycast = anycast.Copy()
}

func (a *Address) WithAnycast(anycast *Anycast) *Address {
	cp := a.Copy()
	cp.SetAnycast(anycast)
	return cp
}

func (a *Anycast) Copy() *Anycast {
	if a == nil {
		return nil
	}
	return &Anycast{
		depth:  a.depth,
		prefix: append([]byte{}, a.prefix...),
	}
}

func (a *Anycast) Depth() uint {
	if a == nil {
		return 0
	}
	return a.depth
}

func (a *Anycast) Prefix() []byte {
	if a == nil {
		return nil
	}
	return append([]byte{}, a.prefix...)
}

func anycastEqual(a, b *Anycast) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	default:
		return a.depth == b.depth && bytes.Equal(a.prefix, b.prefix)
	}
}

func (a *Address) Equals(b *Address) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.addrType == b.addrType && a.bitsLen == b.bitsLen && a.workchain == b.workchain && bytes.Equal(a.data, b.data) && anycastEqual(a.anycast, b.anycast)
}
