//go:build !(amd64 || arm64) || !gc || purego

package cell

import "testing"

// forEachSHA256Path runs test once: this platform always hashes through
// crypto/sha256.
func forEachSHA256Path(t *testing.T, test func(t *testing.T)) {
	test(t)
}
