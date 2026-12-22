//go:build !amd64 || purego || race || asan || msan || boringcrypto

package keys

// XORSharedStream applies the ADNL packet stream cipher to src and writes the
// result to dst. The slices may be identical or disjoint.
func XORSharedStream(dst, src, key, checksum []byte) error {
	return xorSharedStreamGeneric(dst, src, key, checksum)
}
