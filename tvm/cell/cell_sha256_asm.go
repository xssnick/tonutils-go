//go:build (amd64 || arm64) && gc && !purego

package cell

import (
	"crypto/sha256"
	"encoding/binary"
)

// cellHashBufSize fits the longest preimage plus the SHA-256 padding that
// sumSHA256Padded writes in place (the 0x80 marker and the 64-bit message
// length), rounded up to whole 64-byte blocks.
const cellHashBufSize = (maxCellHashPreimage + 9 + 63) &^ 63

// sha256IV is the SHA-256 initial hash value (FIPS 180-4, 5.3.3).
var sha256IV = [8]uint32{
	0x6a09e667, 0xbb67ae85, 0x3c6ef372, 0xa54ff53a,
	0x510e527f, 0x9b05688c, 0x1f83d9ab, 0x5be0cd19,
}

// sha256K holds the SHA-256 round constants (FIPS 180-4, 4.2.2). The amd64
// routine adds them straight from memory with PADDD, which needs 16-byte
// alignment: the linker aligns data symbols of 32 bytes and more to 32 bytes,
// as it does for the constant tables of crypto/sha256's own assembly.
var sha256K = [64]uint32{
	0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
	0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
	0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
	0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
	0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
	0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
	0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
	0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
}

// sha256Blocks hashes p, a padded message of whole 64-byte blocks (len(p) > 0
// and a multiple of 64), starting from sha256IV, and stores the big-endian
// digest in dst. It reads exactly len(p) bytes of p. It runs the SHA-256
// instructions (ARMv8 SHA2 on arm64, SHA-NI on amd64) and may only be called
// when useSHA256Blocks is set.
//
//go:noescape
func sha256Blocks(dst *Hash, p []byte)

// sumSHA256Padded writes SHA-256(buf[:n]) to dst without a hash.Hash: the
// padding is written into buf right after the message and the compression
// function runs on the IV directly. buf must hold at least
// sha256PaddedSize(n) bytes; its content past n is overwritten.
func sumSHA256Padded(dst *Hash, buf []byte, n int) {
	if !useSHA256Blocks {
		*dst = sha256.Sum256(buf[:n])
		return
	}

	end := sha256PaddedSize(n)
	p := buf[:end]
	p[n] = 0x80
	clear(p[n+1 : end-8])
	binary.BigEndian.PutUint64(p[end-8:], uint64(n)<<3)

	// The digest goes to a local and is then stored by Go code: assembly
	// stores are not instrumented, and dst is usually a cell's hash0, whose
	// writes the race detector must see when it checks the parallel
	// finalization waves.
	var h Hash
	sha256Blocks(&h, p)
	*dst = h
}
