//go:build gc && !purego

package cell

import "golang.org/x/sys/cpu"

// useSHA256Blocks selects the SHA-NI routine once at start-up, on exactly the
// CPU features crypto/sha256 requires for its own SHA-NI path (AVX, SHA,
// SSE4.1 and SSSE3, Go 1.26 crypto/internal/fips140/sha256/sha256block_amd64.go).
// Other CPUs hash through crypto/sha256, which produces the same digest; the
// choice is explicit, not a fallback on failure.
var useSHA256Blocks = cpu.X86.HasAVX && x86HasSHA() && cpu.X86.HasSSE41 && cpu.X86.HasSSSE3

// x86HasSHA reports the SHA extensions bit, CPUID.(EAX=7,ECX=0):EBX[29], the
// way internal/cpu reads it. golang.org/x/sys/cpu queries that leaf but does
// not export the bit.
func x86HasSHA() bool {
	maxID, _, _, _ := cpuid(0, 0)
	if maxID < 7 {
		return false
	}

	_, ebx7, _, _ := cpuid(7, 0)
	return ebx7&(1<<29) != 0
}

// cpuid executes CPUID with EAX=eaxArg and ECX=ecxArg.
func cpuid(eaxArg, ecxArg uint32) (eax, ebx, ecx, edx uint32)
