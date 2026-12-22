package vm

import (
	"crypto/sha512"
	"sync"
	"testing"

	"filippo.io/edwards25519"
)

func TestPreparedEd25519DoubleScalar(t *testing.T) {
	// Exercise every column and bit, including the partially populated
	// high word and arbitrary points outside the generator subgroup.
	for _, a := range []*edwards25519.Point{
		edwards25519.NewGeneratorPoint(),
		edwards25519.NewIdentityPoint(),
		new(edwards25519.Point).Add(edwards25519.NewGeneratorPoint(), mustOrderFourPoint(t)),
	} {
		k, err := PrepareEd25519Key(a.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		minusA := new(edwards25519.Point).Negate(a)
		for i := range 253 {
			var word [32]byte
			word[i/8] = 1 << (i % 8)
			one, err := new(edwards25519.Scalar).SetCanonicalBytes(word[:])
			if err != nil {
				t.Fatal(err)
			}
			seed := sha512.Sum512(word[:])
			many, err := new(edwards25519.Scalar).SetUniformBytes(seed[:])
			if err != nil {
				t.Fatal(err)
			}
			for _, x := range [][2]*edwards25519.Scalar{{one, many}, {many, one}} {
				want := new(edwards25519.Point).VarTimeDoubleScalarBaseMult(x[0], minusA, x[1])
				got := k.doubleScalar(new(edwards25519.Point), x[0], x[1])
				if got.Equal(want) != 1 {
					t.Fatalf("point %x bit %d: %x != %x", a.Bytes(), i, got.Bytes(), want.Bytes())
				}
			}
		}
	}
}

func mustOrderFourPoint(t *testing.T) *edwards25519.Point {
	p, err := new(edwards25519.Point).SetBytes(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPreparedEd25519ConcurrentReads(t *testing.T) {
	key, err := PrepareEd25519Key(edwards25519.NewGeneratorPoint().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			hash := sha512.Sum512([]byte{byte(i)})
			scalar, err := new(edwards25519.Scalar).SetUniformBytes(hash[:])
			if err != nil {
				t.Error(err)
				return
			}
			for range 64 {
				if key.doubleScalar(new(edwards25519.Point), scalar, scalar).Equal(edwards25519.NewIdentityPoint()) != 1 {
					t.Error("unexpected point")
					return
				}
			}
		})
	}
	wg.Wait()
}
