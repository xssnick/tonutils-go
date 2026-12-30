package cell

import "encoding/binary"

func (b *Builder) CanExtendBy(bits uint, refs uint) bool {
	if b.bitsSz >= 1024 {
		return false
	}
	refsLeft := 4 - int(b.refsNum)
	return refsLeft >= 0 && bits < 1024-b.bitsSz && refs <= uint(refsLeft)
}

func (b *Builder) Depth() uint16 {
	var depth uint16
	for i := uint8(0); i < b.refsNum; i++ {
		ref := b.refs[i]
		childDepth := ref.Depth() + 1
		if childDepth > depth {
			depth = childDepth
		}
	}
	return depth
}

func (b *Builder) EndCellSpecial(special bool) (*Cell, error) {
	if err := b.trace.NotifyCreate(); err != nil {
		return nil, err
	}
	cl, err := finalizeCellFromBuilder(b, special)
	if err != nil {
		return nil, err
	}
	return cl, nil
}

const (
	eightOnes     = "\xff\xff\xff\xff\xff\xff\xff\xff"
	thirtyTwoOnes = eightOnes + eightOnes + eightOnes + eightOnes
	oneBits       = thirtyTwoOnes + thirtyTwoOnes + thirtyTwoOnes + thirtyTwoOnes
)

func (b *Builder) StoreSameBit(bit bool, bits uint) error {
	if !b.CanExtendBy(bits, 0) {
		return ErrNotFit1023
	}
	if bits == 0 {
		return nil
	}
	if !bit {
		// Builder storage beyond bitsSz stays zero, including after truncation.
		b.bitsSz += bits
		return nil
	}
	pos := b.bitsSz
	end := pos + bits
	b.bitsSz = end
	first, to := pos/8, (end+7)/8

	if bits <= 64 {
		if end <= 64 {
			v := ^uint64(0) >> ((-bits) & 63)
			binary.BigEndian.PutUint64(b.data[:], binary.BigEndian.Uint64(b.data[:])|v<<((-end)&63))
			return nil
		}

		p := b.data[to-8:]
		v := ^uint64(0) >> ((-bits) & 63)
		pad := (-end) & 7
		binary.BigEndian.PutUint64(p, binary.BigEndian.Uint64(p)|v<<pad)
		if bits+pad > 64 {
			b.data[to-9] |= byte(v >> 1 >> (63 - pad))
		}
		return nil
	}
	// A run longer than 64 bits spans at least nine bytes. Preserve
	// the prefix of the first byte and zero the unused bits in the last.
	p := b.data[first+1 : to]
	nbytes := len(p)
	if nbytes >= 80 {
		b.data[first] |= byte(0xff >> (pos & 7))
		copy(p, oneBits)
		p[nbytes-1] = byte(0xff << ((-end) & 7))
		return nil
	}
	b.data[first] |= 0xff >> (pos & 7)
	binary.LittleEndian.PutUint64(p, ^uint64(0))
	binary.BigEndian.PutUint64(p[nbytes-8:], ^uint64(0)<<((-end)&7))
	for i := 8; i < nbytes-8; i += 8 {
		binary.LittleEndian.PutUint64(p[i:], ^uint64(0))
	}
	return nil
}
