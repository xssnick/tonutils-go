package cell

import (
	"math/big"
	"math/bits"
	"math/rand"
	"testing"
)

// A reference encoder that does not read the generated field back using
// another optimized method. Include the unused suffix in every comparison.
func checkBigWriteRef(b *Builder, v *big.Int, n uint, signed bool) error {
	if v == nil {
		return ErrNilBigInt
	}
	if !signed && v.Sign() < 0 {
		return ErrNegative
	}
	if n > 257 || !signed && n > 256 {
		return ErrTooBigSize
	}
	if n == 0 {
		if v.Sign() != 0 {
			return ErrTooBigValue
		}
		return nil
	}
	q := new(big.Int).Lsh(big.NewInt(1), n)
	x := new(big.Int).Mod(v, q)
	y := new(big.Int).Set(x)
	if signed && x.Bit(int(n-1)) != 0 {
		y.Sub(y, q)
	}
	if y.Cmp(v) != 0 {
		return ErrTooBigValue
	}
	if n > 1023-b.bitsSz {
		return ErrNotFit1023
	}
	for j := int(n) - 1; j >= 0; j-- {
		b.data[b.bitsSz/8] |= byte(x.Bit(j) << (7 - b.bitsSz%8))
		b.bitsSz++
	}
	return nil
}

func checkBigVarRef(b *Builder, v *big.Int, sz uint, signed bool) error {
	if v == nil {
		return ErrNilBigInt
	}
	if sz == 0 {
		return ErrInvalidSize
	}
	if !signed && v.Sign() < 0 {
		return ErrNegative
	}
	n := uint(len(v.Bytes()))
	if signed && v.Sign() != 0 {
		// One sign position and the value other than its sign extension.
		t := v
		if v.Sign() < 0 {
			t = new(big.Int).Not(v)
		}
		n = uint(t.BitLen()+8) / 8
	}
	if n >= sz {
		return ErrTooBigValue
	}
	if signed && n > 32 {
		return ErrTooBigSize
	}
	header := uint(bits.Len(sz - 1))
	if header+8*n > 1023-b.bitsSz {
		return ErrNotFit1023
	}
	// StoreBigVarUInt writes the length before reporting
	// a magnitude above 256 bits. Preserve the builder state on errors too.
	if err := checkBigWriteRef(b, new(big.Int).SetUint64(uint64(n)), header, false); err != nil {
		return err
	}
	return checkBigWriteRef(b, v, n*8, signed)
}

func TestBuilderBigFieldWrite(t *testing.T) {
	leaf := BeginCell().EndCell()
	rng := rand.New(rand.NewSource(675))
	one := big.NewInt(1)
	for n := uint(0); n <= 258; n++ {
		top := new(big.Int).Lsh(one, n)
		sign := new(big.Int).Rsh(top, 1)
		random := new(big.Int).Rand(rng, top)
		values := []*big.Int{nil, {}, one, big.NewInt(-1), top, sign, new(big.Int).Sub(top, one), new(big.Int).Sub(sign, one), new(big.Int).Neg(sign), new(big.Int).Sub(new(big.Int).Neg(sign), one), random, new(big.Int).Neg(random)}
		// Wide fields also carry shorter magnitudes. Exercise both sides
		// of each 64-bit limb boundary with nonzero low words.
		if n == 256 || n == 257 {
			for _, bit := range []uint{31, 62, 63, 64, 65, 119, 126, 127, 128, 129, 190, 191, 192, 193, 254, 255} {
				v := new(big.Int).Rand(rng, new(big.Int).Lsh(one, bit))
				v.SetBit(v, int(bit), 1)
				v.SetBit(v, 0, 1)
				values = append(values, v, new(big.Int).Neg(v))
			}
		}
		if n >= 65 {
			borrow := new(big.Int).Rsh(sign, 1)
			values = append(values, new(big.Int).Neg(borrow), new(big.Int).Neg(new(big.Int).Lsh(one, 64)), new(big.Int).Neg(new(big.Int).Lsh(one, 128)))
		}
		starts := []uint{0, 1, 2, 3, 4, 5, 6, 7, 15, 1024 - n}
		for i := uint(0); i < 8; i++ {
			starts = append(starts, 1023-n-i)
		}
		for _, pos := range starts {
			if pos > 1023 {
				continue
			}
			seed := wordTestPrefix(t, leaf, pos)
			for _, v := range values {
				var original big.Int
				if v != nil {
					original.Set(v)
				}
				for _, signed := range []bool{false, true} {
					x, y := seed, seed
					want := checkBigWriteRef(&y, v, n, signed)
					var err error
					if signed {
						err = x.StoreBigInt(v, n)
					} else {
						err = x.StoreBigUInt(v, n)
					}
					if want != err || x != y {
						t.Fatalf("offset=%d n=%d signed=%t v=%v: %v vs %v, used=%d/%d", pos, n, signed, v, err, want, x.bitsSz, y.bitsSz)
					}
					if v != nil && v.Cmp(&original) != 0 {
						t.Fatal("modified integer")
					}
					x.truncateBits(pos)
					if x != seed {
						t.Fatal("rollback", n, pos, v)
					}
				}
			}
		}
	}
}

func TestBuilderBigVarWrite(t *testing.T) {
	one := big.NewInt(1)
	leaf := BeginCell().EndCell()
	for n := uint(0); n <= 264; n++ {
		if n > 0 && n&7 != 0 && n&7 != 7 {
			continue
		}
		v := new(big.Int).Lsh(one, n)
		posValues := []*big.Int{nil, {}, v, new(big.Int).Sub(v, one), new(big.Int).Add(v, one)}
		neg := new(big.Int).Neg(v)
		for _, x := range append(posValues, neg, new(big.Int).Sub(neg, one), new(big.Int).Add(neg, one)) {
			for _, sz := range []uint{0, 1, 2, 8, 9, 16, 17, 32, 33, 34, 40, 256, ^uint(0)} {
				for _, at := range []uint{0, 1, 2, 3, 4, 5, 6, 7, 753, 754, 765, 895, 956, 1019, 1023} {
					for _, signed := range []bool{false, true} {
						b := wordTestPrefix(t, leaf, at)
						expected := b
						want := checkBigVarRef(&expected, x, sz, signed)
						var got error
						if signed {
							got = b.StoreBigVarInt(x, sz)
						} else {
							got = b.StoreBigVarUInt(x, sz)
						}
						if want != got || b != expected {
							t.Fatalf("offset=%d sz=%d signed=%t v=%v: %v vs %v, used=%d/%d", at, sz, signed, x, got, want, b.bitsSz, expected.bitsSz)
						}
					}
				}
			}
		}
	}
}
