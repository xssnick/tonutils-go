package secp256k1

import (
	"math/big"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

var (
	curveP = secp256k1.Params().P
	curveN = secp256k1.Params().N
)

// liftX sets p to the curve point with the given x coordinate and y parity.
// It returns false when no such point exists.
func liftX(x *secp256k1.FieldVal, odd bool, p *secp256k1.JacobianPoint) bool {
	p.X.Set(x)
	if !secp256k1.DecompressY(&p.X, odd, &p.Y) {
		return false
	}

	p.Y.Normalize()
	p.Z.SetInt(1)
	return true
}

// serializeUncompressed returns false for the point at infinity.
func serializeUncompressed(p *secp256k1.JacobianPoint) ([]byte, bool) {
	if (p.X.IsZero() && p.Y.IsZero()) || p.Z.IsZero() {
		return nil, false
	}
	p.ToAffine()

	out := make([]byte, 65)
	out[0] = 0x04
	p.X.PutBytesUnchecked(out[1:33])
	p.Y.PutBytesUnchecked(out[33:65])
	return out, true
}

func XOnlyPubkeyTweakAddUncompressed(xonlyPubkeyBytes, tweakBytes []byte) ([]byte, bool) {
	if len(xonlyPubkeyBytes) != 32 || len(tweakBytes) != 32 {
		return nil, false
	}

	var x secp256k1.FieldVal
	var tweak secp256k1.ModNScalar
	if x.SetByteSlice(xonlyPubkeyBytes) || tweak.SetByteSlice(tweakBytes) {
		return nil, false
	}

	var p, tweakG, sum secp256k1.JacobianPoint
	if !liftX(&x, false, &p) {
		return nil, false
	}
	secp256k1.ScalarBaseMultNonConst(&tweak, &tweakG)
	secp256k1.AddNonConst(&p, &tweakG, &sum)
	return serializeUncompressed(&sum)
}

func RecoverUncompressed(hash []byte, r, s *big.Int, v byte) ([]byte, bool) {
	if v > 3 {
		return nil, false
	}
	if r.Sign() <= 0 || s.Sign() <= 0 || r.Cmp(curveN) >= 0 || s.Cmp(curveN) >= 0 {
		return nil, false
	}

	x := r
	if v&2 != 0 {
		x = new(big.Int).Add(r, curveN)
		if x.Cmp(curveP) >= 0 {
			return nil, false
		}
	}

	var buf [32]byte
	var fieldX secp256k1.FieldVal
	fieldX.SetByteSlice(x.FillBytes(buf[:]))

	var rPoint secp256k1.JacobianPoint
	if !liftX(&fieldX, v&1 != 0, &rPoint) {
		return nil, false
	}

	var e, rInv, u1, u2 secp256k1.ModNScalar
	e.SetByteSlice(hash) // reduced modulo n, as the reference does
	rInv.SetByteSlice(r.FillBytes(buf[:]))
	rInv.InverseNonConst()

	// Q = r^-1 * (s*R - e*G)
	u1.Mul2(&e, &rInv).Negate()
	u2.SetByteSlice(s.FillBytes(buf[:]))
	u2.Mul(&rInv)

	var u1G, u2R, pub secp256k1.JacobianPoint
	secp256k1.ScalarBaseMultNonConst(&u1, &u1G)
	secp256k1.ScalarMultNonConst(&u2, &rPoint, &u2R)
	secp256k1.AddNonConst(&u1G, &u2R, &pub)
	return serializeUncompressed(&pub)
}
