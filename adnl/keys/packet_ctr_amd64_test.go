//go:build !purego && !race && !asan && !msan && !boringcrypto

package keys

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"testing"
)

func TestPacketAESMatchesStandardLibrary(t *testing.T) {
	if !packetAES {
		t.Skip("native AES-NI packet backend disabled")
	}
	rng := rand.New(rand.NewSource(51))
	var key, checksum [32]byte
	for n := 0; n <= maxPacketStream+1; n++ {
		rng.Read(key[:])
		rng.Read(checksum[:])
		src := make([]byte, n+1)
		rng.Read(src)
		src = src[1:] // exercise unaligned input

		// First try a fresh, random key and IV. Then make the low limb
		// carry within this packet, including across eight-block groups.
		for trial := range 3 {
			if trial != 0 {
				binary.BigEndian.PutUint64(key[24:], ^uint64(0)-uint64(rng.Intn(n/16+1)))
			}
			if trial == 2 {
				binary.BigEndian.PutUint32(checksum[:], ^uint32(0))
				binary.BigEndian.PutUint32(key[20:], ^uint32(0))
			}
			ctr, err := BuildSharedCipher(key[:], checksum[:])
			if err != nil {
				t.Fatal(err)
			}
			want := make([]byte, n)
			ctr.XORKeyStream(want, src)

			dst := bytes.Repeat([]byte{0x5a}, n+2)
			if err = XORSharedStream(dst[1:], src, key[:], checksum[:]); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(dst[1:1+n], want) || dst[0] != 0x5a || dst[n+1] != 0x5a {
				t.Fatalf("different output at size %d, trial %d", n, trial)
			}
			if err = XORSharedStream(dst[1:], dst[1:n+1], key[:], checksum[:]); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(dst[1:1+n], src) || dst[0] != 0x5a || dst[n+1] != 0x5a {
				t.Fatalf("in-place mismatch at size %d, trial %d", n, trial)
			}
		}
	}
}

func TestPacketAESAllocations(t *testing.T) {
	if !packetAES {
		t.Skip("native AES-NI packet backend disabled")
	}
	key, checksum := sharedStreamInputs(t)
	for _, n := range []int{64, 896, 1452} {
		src := make([]byte, n)
		allocs := testing.AllocsPerRun(500, func() {
			if err := XORSharedStream(src, src, key, checksum); err != nil {
				t.Fatal(err)
			}
		})
		if allocs != 0 {
			t.Fatalf("size %d allocated %v objects per packet", n, allocs)
		}
	}
}
