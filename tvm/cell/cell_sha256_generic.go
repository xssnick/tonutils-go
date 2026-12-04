//go:build !(amd64 || arm64) || !gc || purego

package cell

import "crypto/sha256"

// cellHashBufSize is just the longest preimage: crypto/sha256 pads in its own
// state, so the padding room the assembly platforms need would only be zeroed
// for nothing by callers that declare a fresh buffer per hash.
const cellHashBufSize = maxCellHashPreimage

// sumSHA256Padded writes SHA-256(buf[:n]) to dst. Platforms without the
// in-place assembly path (everything but amd64 and arm64, and purego builds)
// use crypto/sha256 directly. buf may be shorter than sha256PaddedSize(n)
// here, but callers size it by that contract (or use cellHashBuf), so the same
// code is correct on the assembly platforms.
func sumSHA256Padded(dst *Hash, buf []byte, n int) {
	*dst = sha256.Sum256(buf[:n])
}
