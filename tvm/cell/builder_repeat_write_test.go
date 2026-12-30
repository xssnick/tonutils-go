package cell

import "testing"

func TestRepeatedWordWrites(t *testing.T) {
	leaf := BeginCell().EndCell()
	for n := uint(0); n <= 1024; n++ {
		offsets := []uint{0, 1, 2, 3, 4, 5, 6, 7, 32, 63, 511, 1024 - n}
		if n <= 1023 {
			offsets = append(offsets, 1023-n)
		}
		for _, pos := range offsets {
			if pos > 1023 {
				continue
			}
			seed := wordTestPrefix(t, leaf, pos)
			for _, bit := range []bool{false, true} {
				b, want := seed, seed
				var wantErr error
				if pos+n >= 1024 {
					wantErr = ErrNotFit1023
				} else {
					if bit {
						for j := pos; j < pos+n; j++ {
							want.data[j/8] |= 0x80 >> (j & 7)
						}
					}
					want.bitsSz = pos + n
				}
				if err := b.StoreSameBit(bit, n); err != wantErr || b != want {
					t.Fatal(pos, n, bit, err, wantErr)
				}
				b.truncateBits(pos)
				if b != seed {
					t.Fatal("truncate", pos, n)
				}
				if pos < 1023 {
					if err := b.StoreBoolBit(!bit); err != nil {
						t.Fatal(err)
					}
					if err := b.StoreBoolBit(bit); pos < 1022 && err != nil {
						t.Fatal(err)
					}
					b.truncateBits(pos)
					if err := b.StoreSameBit(false, 1023-pos); err != nil || b.data != seed.data {
						t.Fatal("restore", pos)
					}
				}
			}
		}
	}
	// A wrapping sum can look like a short, valid append. On failure
	// both the cursor and the existing content must stay unchanged.
	for _, pos := range []uint{0, 1, 7, 64, 1022, 1023} {
		seed := wordTestPrefix(t, leaf, pos)
		for _, n := range []uint{^uint(0), ^uint(0) - 1, ^uint(0) - 7} {
			for _, bit := range []bool{false, true} {
				b := seed
				if err := b.StoreSameBit(bit, n); err != ErrNotFit1023 || b != seed {
					t.Fatalf("offset=%d length=%d bit=%t err=%v changed=%t", pos, n, bit, err, b != seed)
				}
			}
		}
	}
}
