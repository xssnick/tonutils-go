package helpers

import (
	"encoding/binary"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

type BitPrefix struct {
	Bits uint
	Data []byte
}

type Prefixed struct {
	Prefixes []BitPrefix
}

func NewPrefixed(prefixes ...BitPrefix) Prefixed {
	cp := make([]BitPrefix, len(prefixes))
	copy(cp, prefixes)
	return Prefixed{Prefixes: cp}
}

func SinglePrefixed(prefix BitPrefix) Prefixed {
	return NewPrefixed(prefix)
}

func BytesPrefix(data ...byte) BitPrefix {
	return BitPrefix{
		Bits: uint(len(data) * 8),
		Data: append([]byte{}, data...),
	}
}

func SlicePrefix(bits uint, data []byte) BitPrefix {
	return BitPrefix{
		Bits: bits,
		Data: append([]byte{}, data...),
	}
}

func UIntPrefix(value uint64, bits uint) BitPrefix {
	// A prefix is just a left-aligned bit string. Construct the common
	// widths without allocating or hashing a temporary cell.
	if bits <= 64 && value>>bits == 0 {
		var raw [8]byte
		binary.BigEndian.PutUint64(raw[:], value<<(64-bits))
		n := (bits + 7) / 8
		return BitPrefix{Bits: bits, Data: raw[:n:n]}
	}
	s := cell.BeginCell().MustStoreUInt(value, bits).ToSlice()

	return BitPrefix{
		Bits: bits,
		Data: s.MustPreloadSlice(bits),
	}
}

func PrefixSlices(prefixes ...BitPrefix) []*cell.Slice {
	res := make([]*cell.Slice, len(prefixes))
	for i, prefix := range prefixes {
		res[i] = prefix.ToSlice()
	}
	return res
}

func (p Prefixed) GetPrefixes() []*cell.Slice {
	return PrefixSlices(p.Prefixes...)
}

func (p BitPrefix) ToSlice() *cell.Slice {
	return cell.BeginCell().MustStoreSlice(p.Data, p.Bits).ToSlice()
}
