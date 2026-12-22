package tvm

import (
	"math/big"
	"math/bits"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

// transactionVarUIntCanonicalReference is the canonicality rule spelled out on
// the number itself: a VarUInteger is canonical when its length is the
// shortest that holds the value, so a zero value has length zero and any other
// has no leading zero byte.
func transactionVarUIntCanonicalReference(sl *cell.Slice, size uint, positive bool) (bool, error) {
	ln, err := sl.LoadUInt(uint(bits.Len64(uint64(size - 1))))
	if err != nil {
		return false, err
	}
	if ln >= uint64(size) {
		return false, cell.ErrTooBigValue
	}
	if ln == 0 {
		return !positive, nil
	}
	val, err := sl.LoadBigUInt(uint(ln * 8))
	if err != nil {
		return false, err
	}
	return val.Sign() != 0 && val.BitLen() > int((ln-1)*8), nil
}

// The check reads only the first byte of the value. It has to agree with the
// rule on the whole number for every length, for values that are zero, that
// start with a zero byte, and that are cut short, and it has to leave the
// slice at the same place.
func TestTransactionLoadRelaxedVarUIntCanonicalMatchesNumber(t *testing.T) {
	patterns := []struct {
		name string
		fill func(value []byte)
	}{
		{"zero", func(value []byte) {}},
		{"one", func(value []byte) { value[len(value)-1] = 1 }},
		{"leading zero byte", func(value []byte) {
			for i := 1; i < len(value); i++ {
				value[i] = 0xFF
			}
		}},
		{"low bit of the first byte", func(value []byte) { value[0] = 1 }},
		{"high bit of the first byte", func(value []byte) { value[0] = 0x80 }},
		{"all ones", func(value []byte) {
			for i := range value {
				value[i] = 0xFF
			}
		}},
	}

	for _, size := range []uint{16, 32} {
		lenBits := uint(bits.Len64(uint64(size - 1)))
		for ln := uint(0); ln < size; ln++ {
			for _, pattern := range patterns {
				value := make([]byte, ln)
				if ln > 0 {
					pattern.fill(value)
				}
				// missing counts the bits cut off the end of the value
				for _, missing := range []uint{0, 1, 8} {
					if missing > ln*8 {
						continue
					}
					for _, positive := range []bool{false, true} {
						build := func() *cell.Slice {
							return cell.BeginCell().
								MustStoreUInt(uint64(ln), lenBits).
								MustStoreSlice(value, ln*8-missing).
								MustStoreUInt(0b101, 3).
								EndCell().MustBeginParse()
						}
						got, want := build(), build()
						if missing > 0 {
							// nothing may follow a value that is cut short
							got = cell.BeginCell().MustStoreUInt(uint64(ln), lenBits).MustStoreSlice(value, ln*8-missing).EndCell().MustBeginParse()
							want = got.Copy()
						}

						gotCanonical, gotErr := transactionLoadRelaxedVarUIntCanonical(got, size, positive)
						wantCanonical, wantErr := transactionVarUIntCanonicalReference(want, size, positive)
						if (gotErr != nil) != (wantErr != nil) || gotCanonical != wantCanonical {
							t.Fatalf("size %d, length %d, %s, %d bits missing, positive=%v: got (%v, %v), want (%v, %v)",
								size, ln, pattern.name, missing, positive, gotCanonical, gotErr, wantCanonical, wantErr)
						}
						if gotErr == nil && got.BitsLeft() != want.BitsLeft() {
							t.Fatalf("size %d, length %d, %s: %d bits left, want %d", size, ln, pattern.name, got.BitsLeft(), want.BitsLeft())
						}
					}
				}
			}
		}
	}
}

func BenchmarkTransactionLoadRelaxedVarUIntCanonical(b *testing.B) {
	source := cell.BeginCell().MustStoreBigCoins(new(big.Int).SetUint64(1_000_000_000)).EndCell()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var sl cell.Slice
		if err := source.BeginParseInto(&sl); err != nil {
			b.Fatal(err)
		}
		if canonical, err := transactionLoadRelaxedVarUIntCanonical(&sl, 16, false); err != nil || !canonical {
			b.Fatal(canonical, err)
		}
	}
}
