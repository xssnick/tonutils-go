package funcs

import (
	"math/big"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// signSecp256k1Recoverable signs hash with a chosen nonce, so that a fixture
// stays the same between runs. It returns the recovery id, r, s and the
// uncompressed public key.
func signSecp256k1Recoverable(privBytes, nonceBytes, hash []byte) (byte, *big.Int, *big.Int, []byte) {
	priv := secp256k1.PrivKeyFromBytes(privBytes)

	var k, r, e, s secp256k1.ModNScalar
	k.SetByteSlice(nonceBytes)
	e.SetByteSlice(hash)

	var rPoint secp256k1.JacobianPoint
	secp256k1.ScalarBaseMultNonConst(&k, &rPoint)
	rPoint.ToAffine()

	var v byte
	if rPoint.Y.IsOdd() {
		v |= 1
	}
	if r.SetByteSlice(rPoint.X.Bytes()[:]) {
		v |= 2
	}

	// s = k^-1 * (e + r*d)
	s.Mul2(&r, &priv.Key).Add(&e).Mul(k.InverseNonConst())

	rBytes, sBytes := r.Bytes(), s.Bytes()
	return v, new(big.Int).SetBytes(rBytes[:]), new(big.Int).SetBytes(sBytes[:]), priv.PubKey().SerializeUncompressed()
}
