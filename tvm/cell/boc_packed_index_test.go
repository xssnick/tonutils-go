package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func TestBOCViewPackedIndex(t *testing.T) {
	for _, width := range []int{2, 3} {
		for _, cache := range []bool{false, true} {
			for n := 1; n <= 41; n++ {
				data := make([]byte, n*width)
				set := func(i int, end uint32) {
					raw := end
					if cache {
						// With equal offsets a set cache bit may precede a clear bit.
						// Only the decoded offsets must be monotone.
						raw = end<<1 | uint32((i+1)&1)
					}
					p := data[i*width:]
					if width == 3 {
						p[0] = byte(raw >> 16)
					}
					binary.BigEndian.PutUint16(p[width-2:], uint16(raw))
				}
				high := uint32(1<<(width*8) - 1)
				if cache {
					high >>= 1
				}
				for i := 0; i < n; i++ {
					set(i, uint32(i/2))
				}
				set(n-1, high)
				read := func(limit uint32, valid bool) {
					t.Helper()
					v := BOCView{r: bytes.NewReader(data), size: int64(len(data)), cells: uint32(n), offsetSize: uint8(width), payloadSize: uint64(limit)}
					v.flags.hasCacheBits = cache
					err := v.loadIndex(0)
					if valid != (err == nil) || err != nil && err.Error() != "invalid cell index" {
						t.Fatalf("width %d cache %v entries %d limit %d: %v", width, cache, n, limit, err)
					}
					if valid {
						for i, got := range v.offsets32 {
							want := uint32(i / 2)
							if i == n-1 {
								want = high
							}
							if got != want {
								t.Fatalf("offset %d: got %d want %d", i, got, want)
							}
						}
					}
				}
				read(high, true)
				read(high-1, false)
				for j := 0; j+2 < n; j++ {
					set(j, high)
					read(high, false)
					set(j, uint32(j/2))
				}
			}
		}
	}
}

func TestBOCViewPackedIndexSpansReads(t *testing.T) {
	if testing.Short() {
		t.Skip("uses a multi-chunk index")
	}
	// End the first chunk at offset 2. A decrease at the boundary
	// must be seen even when all other offsets in each chunk agree.
	for _, width := range []int{2, 3} {
		split := (4 << 20) / width
		data := make([]byte, (split+2)*width)
		data[split*width-1] = 2
		data[(split+1)*width-1] = 1
		data[(split+2)*width-1] = 3
		v := BOCView{r: bytes.NewReader(data), size: int64(len(data)), cells: uint32(split + 2), offsetSize: uint8(width), payloadSize: 3}
		if err := v.loadIndex(0); err == nil || err.Error() != "invalid cell index" {
			t.Fatalf("width %d: %v", width, err)
		}
		data[(split+1)*width-1] = 2
		if err := v.loadIndex(0); err != nil {
			t.Fatal(err)
		}
		// The first chunk is unordered, but the second one is absent.
		// Match the read error that precedes validation of a complete index.
		data[0] = 1
		v.r = bytes.NewReader(data[:split*width])
		if err := v.loadIndex(0); !errors.Is(err, io.EOF) {
			t.Fatalf("width %d: %v", width, err)
		}
	}
}
