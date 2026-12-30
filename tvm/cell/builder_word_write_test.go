package cell

import (
	"math/big"
	"math/bits"
	"math/rand"
	"testing"
)

// Use a bit-by-bit oracle. Check the prefix, the unused bytes, the
// position and references after failures as well as successful stores.
func writeWordReference(x *Builder, v uint64, n uint, signed bool) error {
	if n > 257 || !signed && n > 256 {
		return ErrTooBigSize
	}
	if n == 0 {
		if v != 0 {
			return ErrTooBigValue
		}
		return nil
	}
	if n < 64 {
		if signed {
			limit := int64(1) << (n - 1)
			if int64(v) >= limit || int64(v) < -limit {
				return ErrTooBigValue
			}
		} else if v >= (uint64(1) << n) {
			return ErrTooBigValue
		}
	}
	if n > 1023-x.bitsSz {
		return ErrNotFit1023
	}
	for j := n; j > 0; j-- {
		bit := v >> (j - 1) & 1
		if signed && j > 64 {
			bit = v >> 63
		}
		x.data[x.bitsSz/8] |= byte(bit << (7 - x.bitsSz%8))
		x.bitsSz++
	}
	return nil
}

func wordTestPrefix(t *testing.T, leaf *Cell, k uint) Builder {
	t.Helper()
	var b Builder
	for j := uint(0); j < k; j++ {
		if (j*57+13)%17 < 10 {
			b.data[j/8] |= 1 << (7 - j%8)
		}
	}
	b.bitsSz = k
	b.MustStoreRef(leaf)
	return b
}

func TestBuilderWriteAllWidths(t *testing.T) {
	leaf := BeginCell().EndCell()
	rng := rand.New(rand.NewSource(47))
	for n := uint(0); n <= 258; n++ {
		signedHi := uint64(1) << max(int(n)-1, 0)
		top := uint64(1) << n
		values := []uint64{0, 1, ^uint64(0), 1 << 63, 1<<63 - 1, signedHi - 1, signedHi, 0 - signedHi, ^signedHi, top - 1, top, rng.Uint64(), rng.Uint64() >> uint(64-min(64, n))}
		positions := []uint{0, 1, 2, 3, 4, 5, 6, 7, 15, 937, 959, 960, 961, 1016, 1023}
		for i := uint(0); i <= 8; i++ {
			positions = append(positions, 1024-n-i)
		}
		for _, pos := range positions {
			if pos > 1023 {
				continue
			}
			seed := wordTestPrefix(t, leaf, pos)
			for _, v := range values {
				for _, signed := range []bool{false, true} {
					x, y := seed, seed
					want := writeWordReference(&y, v, n, signed)
					var err error
					if signed {
						err = x.StoreInt(int64(v), n)
					} else {
						err = x.StoreUInt(v, n)
					}
					if err != want || x != y {
						t.Fatalf("offset=%d n=%d value=%x signed=%t: %v vs %v, used=%d/%d", pos, n, v, signed, err, want, x.bitsSz, y.bitsSz)
					}
					x.truncateBits(pos)
					if x != seed {
						t.Fatal("truncation", pos, n, v, signed)
					}
				}
			}
		}
	}
	for _, n := range []uint{1023, 1024, 1 << 30, ^uint(0)} {
		var b Builder
		if b.StoreUInt(0, n) != ErrTooBigSize || b.StoreInt(-1, n) != ErrTooBigSize || b != (Builder{}) {
			t.Fatal("size", n)
		}
	}
}

func writeVarReference(x *Builder, v uint64, sz uint, signed bool) error {
	if sz == 0 {
		return ErrInvalidSize
	}
	var n uint
	if signed {
		n = varIntBytes(big.NewInt(int64(v)))
	} else {
		n = uint(len(new(big.Int).SetUint64(v).Bytes()))
	}
	if n >= sz {
		return ErrTooBigValue
	}
	h := uint(bits.Len64(uint64(sz - 1)))
	if h+n*8 > x.BitsLeft() {
		return ErrNotFit1023
	}
	if err := writeWordReference(x, uint64(n), h, false); err != nil {
		return err
	}
	return writeWordReference(x, v, n*8, signed)
}

func TestBuilderWriteVarWidths(t *testing.T) {
	leaf := BeginCell().EndCell()
	var values []uint64
	for i := 0; i <= 64; i++ {
		a := uint64(1) << i
		values = append(values, a-1, a, a+1, 0-a, ^a)
	}
	for _, sz := range []uint{0, 1, 2, 3, 4, 5, 8, 9, 15, 16, 17, 32, 64, 256, 1 << 30, ^uint(0)} {
		for _, off := range []uint{0, 1, 2, 3, 4, 5, 6, 7, 119, 887, 894, 895, 941, 954, 955, 956, 967, 985, 995, 1019, 1020, 1023} {
			seed := wordTestPrefix(t, leaf, off)
			for _, v := range values {
				for _, signed := range []bool{false, true} {
					x, y := seed, seed
					want := writeVarReference(&y, v, sz, signed)
					var err error
					if signed {
						err = x.StoreVarInt(int64(v), sz)
					} else {
						err = x.StoreVarUInt(v, sz)
					}
					if err != want || x != y {
						t.Fatalf("var offset=%d size=%d value=%x signed=%t: %v vs %v", off, sz, v, signed, err, want)
					}
					if !signed && sz == 16 {
						z := seed
						if err = z.StoreCoins(v); err != want || z != y {
							t.Fatal("coins", off, v, err, want)
						}
					}
				}
			}
		}
	}
}
