package cell

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"math/rand"
	"strconv"
	"strings"
	"testing"
)

// sumSHA256PaddedExact hashes msg through sumSHA256Padded in a buffer that is
// exactly sha256PaddedSize(len(msg)) bytes long and pre-filled with garbage,
// so the padding must be written in full and nothing past it is available.
func sumSHA256PaddedExact(msg []byte, garbage byte) Hash {
	buf := bytes.Repeat([]byte{garbage}, sha256PaddedSize(len(msg)))
	copy(buf, msg)
	var out Hash
	sumSHA256Padded(&out, buf[:len(buf):len(buf)], len(msg))
	return out
}

func TestSHA256PaddedKnownVectors(t *testing.T) {
	forEachSHA256Path(t, func(t *testing.T) {
		vectors := []struct {
			msg  string
			want string
		}{
			{"", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
			{"abc", "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"},
			{"abcdbcdecdefdefgefghfghighijhijkijkljklmklmnlmnomnopnopq", "248d6a61d20638b8e5c026930c3e6039a33ce45964ff2167f6ecedd419db06c1"},
			{"abcdefghbcdefghicdefghijdefghijkefghijklfghijklmghijklmnhijklmnoijklmnopjklmnopqklmnopqrlmnopqrsmnopqrstnopqrstu", "cf5b16a778af8380036ce59e7b0492370b249b11e8f07a51afac45037afee9d1"},
			{strings.Repeat("a", 1_000_000), "cdc76e5c9914fb9281a1c7e284d73e67f1809a48a497200e046d39ccc7112cd0"},
		}
		for _, v := range vectors {
			got := sumSHA256PaddedExact([]byte(v.msg), 0xA5)
			if hex.EncodeToString(got[:]) != v.want {
				t.Fatalf("sha256 of %d bytes = %x, want %s", len(v.msg), got, v.want)
			}
		}
	})
}

// TestSHA256PaddedMatchesCryptoSHA256 compares every length up to 400 bytes,
// which covers all cell preimages and every padding layout of up to seven
// blocks, with random content and garbage-filled scratch.
func TestSHA256PaddedMatchesCryptoSHA256(t *testing.T) {
	forEachSHA256Path(t, func(t *testing.T) {
		rnd := rand.New(rand.NewSource(1))
		msg := make([]byte, 400)
		for n := 0; n <= 400; n++ {
			for round := 0; round < 8; round++ {
				rnd.Read(msg[:n])
				want := sha256.Sum256(msg[:n])
				if got := sumSHA256PaddedExact(msg[:n], byte(rnd.Intn(256))); got != want {
					t.Fatalf("length %d round %d: got %x, want %x", n, round, got, want)
				}
			}
		}
	})
}

// TestSHA256PaddedBlockBoundaries checks every length whose padding changes
// the block count (55/56 bytes inside a block) and whole-block lengths, with
// a buffer larger than needed, as cell hashing uses it.
func TestSHA256PaddedBlockBoundaries(t *testing.T) {
	forEachSHA256Path(t, func(t *testing.T) {
		rnd := rand.New(rand.NewSource(2))
		var buf [512]byte
		for blocks := 0; blocks < 7; blocks++ {
			for _, delta := range []int{-1, 0, 1, 54, 55, 56, 57, 63} {
				n := blocks*64 + delta
				if n < 0 || sha256PaddedSize(n) > len(buf) {
					continue
				}
				rnd.Read(buf[:])
				want := sha256.Sum256(buf[:n])
				var got Hash
				sumSHA256Padded(&got, buf[:], n)
				if got != want {
					t.Fatalf("length %d: got %x, want %x", n, got, want)
				}
			}
		}
	})
}

func TestCellHashBufFitsLongestPreimage(t *testing.T) {
	if maxCellHashPreimage != 266 {
		t.Fatalf("longest cell preimage is %d bytes, want 266", maxCellHashPreimage)
	}
	if cellHashBufSize < maxCellHashPreimage {
		t.Fatalf("cell hash buffer is %d bytes, longest preimage is %d", cellHashBufSize, maxCellHashPreimage)
	}

	forEachSHA256Path(t, func(t *testing.T) {
		rnd := rand.New(rand.NewSource(3))
		var buf cellHashBuf
		for n := 0; n <= maxCellHashPreimage; n++ {
			rnd.Read(buf[:])
			want := sha256.Sum256(buf[:n])
			var got Hash
			sumSHA256Padded(&got, buf[:], n)
			if got != want {
				t.Fatalf("length %d: got %x, want %x", n, got, want)
			}
		}
	})
}

func FuzzSHA256Padded(f *testing.F) {
	f.Add([]byte{}, byte(0))
	f.Add([]byte("abc"), byte(0xFF))
	f.Add(bytes.Repeat([]byte{0x80}, 55), byte(0x80))
	f.Add(bytes.Repeat([]byte{0x01}, 266), byte(0x5A))
	f.Fuzz(func(t *testing.T, msg []byte, garbage byte) {
		if len(msg) > 4096 {
			msg = msg[:4096]
		}
		want := sha256.Sum256(msg)
		if got := sumSHA256PaddedExact(msg, garbage); got != want {
			t.Fatalf("length %d: got %x, want %x", len(msg), got, want)
		}
	})
}

func BenchmarkSHA256CellPreimage(b *testing.B) {
	// 42: a small command cell, 68/70: one-ref and two-ref nodes, 130: a full
	// data leaf, 198: full data and two refs, 266: the longest preimage (full
	// data and four refs).
	for _, n := range []int{42, 68, 70, 130, 198, 266} {
		var buf cellHashBuf
		for i := range buf[:n] {
			buf[i] = byte(i * 7)
		}
		b.Run("crypto/n="+strconv.Itoa(n), func(b *testing.B) {
			var sink Hash
			for b.Loop() {
				sink = sha256.Sum256(buf[:n])
			}
			_ = sink
		})
		b.Run("padded/n="+strconv.Itoa(n), func(b *testing.B) {
			var sink Hash
			for b.Loop() {
				sumSHA256Padded(&sink, buf[:], n)
			}
		})
	}
}
