//go:build gc && !purego

package cell

import (
	"runtime"
	"testing"
)

func TestSHA256BlocksSelection(t *testing.T) {
	// every Apple Silicon core has the SHA-256 instructions, so on darwin the
	// sumSHA256Padded tests must run the assembly path
	if runtime.GOOS == "darwin" && !useSHA256Blocks {
		t.Fatal("SHA-256 instructions not selected on darwin/arm64")
	}
}
