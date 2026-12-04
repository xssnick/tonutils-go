//go:build darwin || linux

package cell

import (
	"crypto/sha256"
	"math/rand"
	"syscall"
	"testing"
)

// TestSHA256PaddedStaysInsideBuffer places every padded message flush against
// an inaccessible page, so a read or write past sha256PaddedSize(n) bytes
// faults instead of passing silently.
func TestSHA256PaddedStaysInsideBuffer(t *testing.T) {
	page := syscall.Getpagesize()
	mem, err := syscall.Mmap(-1, 0, 2*page, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		t.Skipf("mmap: %v", err)
	}
	defer syscall.Munmap(mem)
	if err = syscall.Mprotect(mem[page:], syscall.PROT_NONE); err != nil {
		t.Skipf("mprotect: %v", err)
	}

	forEachSHA256Path(t, func(t *testing.T) {
		rnd := rand.New(rand.NewSource(4))
		for n := 0; n <= 400; n++ {
			buf := mem[page-sha256PaddedSize(n) : page]
			rnd.Read(buf)
			want := sha256.Sum256(buf[:n])
			var got Hash
			sumSHA256Padded(&got, buf, n)
			if got != want {
				t.Fatalf("length %d: got %x, want %x", n, got, want)
			}
		}
	})
}
