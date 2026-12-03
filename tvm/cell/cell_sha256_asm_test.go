//go:build (amd64 || arm64) && gc && !purego

package cell

import "testing"

// forEachSHA256Path runs test on every path sumSHA256Padded can take here:
// the assembly path when this CPU has the SHA-256 instructions, and
// crypto/sha256, which CPUs without them use.
func forEachSHA256Path(t *testing.T, test func(t *testing.T)) {
	if useSHA256Blocks {
		t.Run("asm", test)
	}

	old := useSHA256Blocks
	useSHA256Blocks = false
	defer func() { useSHA256Blocks = old }()
	t.Run("crypto", test)
}

func TestCellHashBufFitsPaddedPreimage(t *testing.T) {
	if sha256PaddedSize(maxCellHashPreimage) != cellHashBufSize || cellHashBufSize != 320 {
		t.Fatalf("cell hash buffer is %d bytes, padded preimage needs %d", cellHashBufSize, sha256PaddedSize(maxCellHashPreimage))
	}
}
