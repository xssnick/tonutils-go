//go:build gc && !purego

package cell

import (
	"bufio"
	"os"
	"slices"
	"strings"
	"testing"
	"unsafe"
)

// TestSHA256BlocksSelection checks the CPUID reading against the flags the
// Linux kernel reports for the same CPU, so a wrong leaf or bit cannot
// silently keep the SHA-NI routine off (or on where it faults).
func TestSHA256BlocksSelection(t *testing.T) {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		t.Skipf("no /proc/cpuinfo: %v", err)
	}
	defer f.Close()

	var flags []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, value, ok := strings.Cut(sc.Text(), ":")
		if ok && strings.TrimSpace(name) == "flags" {
			flags = strings.Fields(value)
			break
		}
	}
	if err = sc.Err(); err != nil {
		t.Fatal(err)
	}
	if flags == nil {
		t.Skip("no flags line in /proc/cpuinfo")
	}

	has := func(flag string) bool { return slices.Contains(flags, flag) }
	if x86HasSHA() != has("sha_ni") {
		t.Fatalf("CPUID SHA bit is %v, /proc/cpuinfo sha_ni is %v", x86HasSHA(), has("sha_ni"))
	}

	// GODEBUG cpu.* options turn AVX, SSE4.1 or SSSE3 off in
	// golang.org/x/sys/cpu but not in /proc/cpuinfo, so the kernel flags
	// determine the selection only without such options.
	if strings.Contains(os.Getenv("GODEBUG"), "cpu.") {
		t.Skip("GODEBUG cpu.* options override the CPU features")
	}

	want := has("sha_ni") && has("avx") && has("sse4_1") && has("ssse3")
	if useSHA256Blocks != want {
		t.Fatalf("SHA-NI routine selected: %v, /proc/cpuinfo flags imply %v", useSHA256Blocks, want)
	}
}

// TestSHA256TablesAligned guards the PADDD memory operands of the SHA-NI
// routine, which fault on round constants that are not 16-byte aligned.
func TestSHA256TablesAligned(t *testing.T) {
	if addr := uintptr(unsafe.Pointer(&sha256K)); addr%16 != 0 {
		t.Fatalf("sha256K at %#x is not 16-byte aligned", addr)
	}
}
