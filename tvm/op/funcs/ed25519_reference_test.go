package funcs

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha512"
	"encoding/binary"
	"testing"

	"filippo.io/edwards25519"
	"github.com/xssnick/tonutils-go/tvm/vm"
)

func tvmEd25519Verify(key, data, sig []byte) bool {
	return (&vm.State{}).CheckEd25519(key, data, sig)
}

// Independent oracle using the original TVM equation.
func referenceEd25519Verify(key, data, sig []byte) bool {
	if len(key) != 32 || len(sig) != 64 {
		return false
	}

	publicKey, err := new(edwards25519.Point).SetBytes(key)
	if err != nil {
		return false
	}
	signatureS, err := new(edwards25519.Scalar).SetCanonicalBytes(sig[32:])
	if err != nil {
		return false
	}

	hash := sha512.New()
	_, _ = hash.Write(sig[:32])
	_, _ = hash.Write(key)
	_, _ = hash.Write(data)
	challenge, err := new(edwards25519.Scalar).SetUniformBytes(hash.Sum(nil))
	if err != nil {
		return false
	}

	// s*B == R + k*A  <=>  s*B - k*A == R; a single vartime double-scalar
	// multiplication is much cheaper than two constant-time ones, and inputs
	// are public. Compare the canonical encoding with the original R bytes,
	// matching OpenSSL: another encoding of the same point is not valid.
	minusA := new(edwards25519.Point).Negate(publicKey)
	rCheck := new(edwards25519.Point).VarTimeDoubleScalarBaseMult(challenge, minusA, signatureS)
	return bytes.Equal(rCheck.Bytes(), sig[:32])
}

func TestPreparedEd25519Verification(t *testing.T) {
	for i := range 16 {
		seed := sha512.Sum512([]byte{byte(i)})
		priv := ed25519.NewKeyFromSeed(seed[:ed25519.SeedSize])
		pub := priv.Public().(ed25519.PublicKey)
		input := bytes.Clone(pub)
		key, err := vm.PrepareEd25519Key(input)
		if err != nil {
			t.Fatal(err)
		}
		clear(input)
		states := []*vm.State{{}, {Ed25519Key: key}, {Ed25519Key: &vm.PreparedEd25519Key{}}}
		check := func(pub, msg, sig []byte) {
			t.Helper()
			want := referenceEd25519Verify(pub, msg, sig)
			for path, state := range states {
				if got := state.CheckEd25519(pub, msg, sig); got != want {
					t.Fatalf("key %d path %d: verify=%v, want %v", i, path, got, want)
				}
			}
		}
		for j := range 32 {
			data := bytes.Repeat(binary.BigEndian.AppendUint32(nil, uint32(j)), j)
			signed := ed25519.Sign(priv, data)
			check(pub, data, signed)
			check(pub, append(bytes.Clone(data), 1), signed)
			bad := bytes.Clone(signed)
			bit := i*32 + j
			bad[bit/8] ^= 1 << (bit % 8)
			check(pub, data, bad)
			check(pub, data, signed[:63])
			check(pub[:31], data, signed)
			other := ed25519.NewKeyFromSeed(seed[32:])
			check(other.Public().(ed25519.PublicKey), data, ed25519.Sign(other, data))
		}
	}
	invalidPoint := [32]byte{2}
	for _, bad := range [][]byte{nil, make([]byte, 31), make([]byte, 33), invalidPoint[:]} {
		if _, err := vm.PrepareEd25519Key(bad); err == nil {
			t.Fatalf("accepted invalid key %x", bad)
		}
	}
}
