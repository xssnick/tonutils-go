//go:build gc && !purego

package cell

import "golang.org/x/sys/cpu"

// useSHA256Blocks selects the ARMv8 SHA-256 instructions once at start-up.
// Cores without them (rare, some Cortex-A53/A72 boards) hash through
// crypto/sha256, which produces the same digest; the choice is explicit, not a
// fallback on failure.
var useSHA256Blocks = cpu.ARM64.HasSHA2
