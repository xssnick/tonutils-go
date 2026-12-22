package vm

import (
	"bytes"
	"crypto/sha512"
	"sync"

	"filippo.io/edwards25519"
)

// PreparedEd25519Key contains public point multiples for repeated signature
// checks with one key. No message, signature or verification result is stored.
// The table is read-only and can be shared by independent states.
type PreparedEd25519Key struct {
	encoded [32]byte
	minusA  *publicComb
	base    *publicComb
}

// PrepareEd25519Key prepares a public key for the TVM's CHKSIGN instructions.
// Parsing a point here does not replace the version-specific opcode checks.
func PrepareEd25519Key(key []byte) (*PreparedEd25519Key, error) {
	a, err := new(edwards25519.Point).SetBytes(key)
	if err != nil {
		return nil, err
	}
	return &PreparedEd25519Key{
		encoded: [32]byte(key),
		minusA:  newPublicComb(a.Negate(a)),
		base:    ed25519BaseComb(),
	}, nil
}

// CheckEd25519 verifies the exact public key and signature supplied by the
// instruction. Use the ordinary verification path when the key is not the
// prepared one, including different encodings of the same point.
func (s *State) CheckEd25519(key, data, sig []byte) bool {
	if len(key) != 32 || len(sig) != 64 {
		return false
	}
	prepared := s.Ed25519Key
	var a *edwards25519.Point
	if prepared == nil || prepared.minusA == nil || prepared.encoded != [32]byte(key) {
		var err error
		a, err = new(edwards25519.Point).SetBytes(key)
		if err != nil {
			return false
		}
	}
	scalar, err := new(edwards25519.Scalar).SetCanonicalBytes(sig[32:])
	if err != nil {
		return false
	}
	hash := sha512.New()
	_, _ = hash.Write(sig[:32])
	_, _ = hash.Write(key)
	_, _ = hash.Write(data)
	var digest [sha512.Size]byte
	challenge, err := new(edwards25519.Scalar).SetUniformBytes(hash.Sum(digest[:0]))
	if err != nil {
		return false
	}

	// s*B - k*A == R. Compare the canonical encoding to the original R
	// bytes, just as on the ordinary path. The scalars are public.
	var r edwards25519.Point
	if a != nil {
		r.VarTimeDoubleScalarBaseMult(challenge, a.Negate(a), scalar)
	} else {
		prepared.doubleScalar(&r, challenge, scalar)
	}
	return bytes.Equal(r.Bytes(), sig[:32])
}

// Split each of the eight 32-bit words of a scalar into four byte
// positions. Each table row represents one byte position across all words.
// For that row, index bit j selects the term 2^(32*j+8*row) * point.
// This is variable-time fixed-base multiplication for PUBLIC inputs only.
type publicComb [4][256]edwards25519.Point

var ed25519BaseComb = sync.OnceValue(func() *publicComb {
	return newPublicComb(edwards25519.NewGeneratorPoint())
})

func newPublicComb(point *edwards25519.Point) *publicComb {
	table := new(publicComb)
	for i := range table {
		table[i][0].Set(edwards25519.NewIdentityPoint())
	}
	x := new(edwards25519.Point).Set(point)
	for col := range 8 {
		offset := 1 << col
		for row := range table {
			for j := range offset {
				table[row][offset+j].Add(&table[row][j], x)
			}
			for range 8 {
				x.Double(x)
			}
		}
	}
	return table
}

// Select a bit from each word of a little-endian scalar.
func combIndex(s []byte, row, bit uint) byte {
	return (s[row] >> bit & 1) | (s[row+4]>>bit&1)<<1 | (s[row+8]>>bit&1)<<2 | (s[row+12]>>bit&1)<<3 |
		(s[row+16]>>bit&1)<<4 | (s[row+20]>>bit&1)<<5 | (s[row+24]>>bit&1)<<6 | (s[row+28]>>bit&1)<<7
}

func (p *PreparedEd25519Key) doubleScalar(r *edwards25519.Point, challenge, scalar *edwards25519.Scalar) *edwards25519.Point {
	k, s := challenge.Bytes(), scalar.Bytes()
	r.Set(edwards25519.NewIdentityPoint())
	for bit := 7; bit >= 0; bit-- {
		if bit != 7 {
			r.Double(r)
		}
		for row := uint(0); row < 4; row++ {
			r.Add(r, &p.minusA[row][combIndex(k, row, uint(bit))])
			r.Add(r, &p.base[row][combIndex(s, row, uint(bit))])
		}
	}
	return r
}
