//go:build !purego && !race && !asan && !msan && !boringcrypto

package keys

import (
	"crypto/fips140"
	"crypto/subtle"

	"golang.org/x/sys/cpu"
)

// Keep the standard library path for FIPS mode and CPUs without the complete
// instruction set used by packetKeystream.
var packetAES = !fips140.Enabled() && cpu.X86.HasAES && cpu.X86.HasSSSE3 && cpu.X86.HasSSE41

// Round one MTU up to a whole batch of eight AES blocks. Larger streams use
// the standard library implementation.
const maxPacketStream = 12 * 128

// XORSharedStream applies the ADNL packet stream cipher to src and writes the
// result to dst. The slices may be identical or disjoint.
func XORSharedStream(dst, src, key, checksum []byte) error {
	if !packetAES || len(src) > maxPacketStream {
		return xorSharedStreamGeneric(dst, src, key, checksum)
	}

	var kiv [48]byte
	if err := deriveSharedKIV(&kiv, key, checksum); err != nil {
		return err
	}
	if len(src) == 0 {
		return nil
	}

	// Restrict the assembly to fixed-size local buffers. XORBytes handles
	// aliasing, length checks and the partial final block in Go.
	var stream [maxPacketStream]byte
	groups := (len(src) + 127) / 128
	packetKeystream(&stream, &kiv, groups)
	subtle.XORBytes(dst, src, stream[:len(src)])
	clear(stream[:groups*128])
	clear(kiv[:])
	return nil
}

// packetKeystream emits groups of eight AES-256 CTR blocks with the
// big-endian 128-bit counter in kiv[32:]. The caller passes 1..12 groups.
//
//go:noescape
func packetKeystream(stream *[maxPacketStream]byte, kiv *[48]byte, groups int)
