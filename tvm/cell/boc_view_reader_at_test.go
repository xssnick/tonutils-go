package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"testing"
)

type viewPhaseReaderAt struct {
	t        *testing.T
	raw      []byte
	header   bocViewHeader
	fail     string
	shortErr error
	hits     int
	crcRead  bool
	repeats  int
}

func (r *viewPhaseReaderAt) ReadAt(p []byte, off int64) (int, error) {
	h := r.header
	start, size := uint64(off), uint64(len(p))
	if off < 0 || start > uint64(len(r.raw)) || size > uint64(len(r.raw))-start {
		r.t.Fatalf("out-of-file read at %d for %d", off, size)
	}
	phase := "header"
	switch {
	case start+size <= h.indexOffset:
	case start == h.indexOffset && start+size == h.payloadStart:
		phase = "index"
	case start == h.crcOffset && size == 4:
		phase = "trailer"
	case start == 0 && size == h.crcOffset:
		phase = "crc"
		r.crcRead = true
	case start == 0 && size == uint64(len(r.raw)):
		phase = "window"
		if r.crcRead {
			r.repeats++
		}
	default:
		r.t.Fatalf("unexpected range at %d for %d", off, size)
	}
	if phase == r.fail {
		r.hits++
		n := len(p) / 2
		copy(p[:n], r.raw[start:])
		// ReaderAt may use all of p as scratch, including p[n:].
		for i := n; i < len(p); i++ {
			p[i] = 0xa5
		}
		return n, r.shortErr
	}
	// A complete read fills the requested range even if the reader signals an error.
	return copy(p, r.raw[start:]), io.ErrClosedPipe
}

func TestBOCViewReaderAtPhases(t *testing.T) {
	// testFlatBOC emits 129 bytes per record. These sizes force two-byte
	// references, both packed index widths and a partial final group.
	for _, count := range []int{257, 514} {
		for _, indexed := range []bool{false, true} {
			t.Run(fmt.Sprintf("cells%d/indexed%t", count, indexed), func(t *testing.T) {
				raw := testFlatBOC(t, count, indexed)
				raw[4] |= 1 << 6
				raw[len(raw)-1] = 0xd6
				raw = binary.LittleEndian.AppendUint32(raw, crc32.Checksum(raw, castTable))
				size := int64(len(raw))
				h, err := readBOCViewHeader(bytes.NewReader(raw), size)
				if err != nil {
					t.Fatal(err)
				}
				opts := BOCViewOptions{BuildIndex: !indexed, RequireIndex: indexed}
				for _, phase := range []string{"index", "window", "trailer", "crc"} {
					if phase == "index" && !indexed {
						continue
					}
					opts.ValidateCRC = phase != "window"
					for _, fail := range []error{nil, io.ErrNoProgress} {
						r := &viewPhaseReaderAt{t: t, raw: raw, header: h, fail: phase, shortErr: fail}
						view, err := OpenBOCView(r, size, opts)
						want := fail
						if want == nil {
							want = io.ErrUnexpectedEOF
						}
						if r.hits != 1 || view != nil || !errors.Is(err, want) {
							t.Fatalf("%s short read, calls=%d err=%v want=%v", phase, r.hits, err, want)
						}
					}
				}
				opts.ValidateCRC = true
				r := &viewPhaseReaderAt{t: t, raw: raw, header: h}
				view, err := OpenBOCView(r, size, opts)
				if err != nil || !r.crcRead || view.Cells() != uint32(count) {
					t.Fatalf("complete reads with error, crc=%v err=%v", r.crcRead, err)
				}
				// Report any extra read without requiring a particular cache policy.
				t.Logf("full-window reads after CRC during open: %d", r.repeats)
				reader := view.NewReader()
				last := uint32(count - 1)
				r.fail, r.shortErr = "window", io.ErrNoProgress
				if c, err := reader.ReadCell(last); !errors.Is(err, r.shortErr) || c.Body != nil || r.hits != 1 {
					t.Fatalf("private window, calls=%d err=%v", r.hits, err)
				}
				r.fail = ""
				c, err := reader.ReadCell(last)
				if err != nil || c.Index != last || !bytes.Equal(c.Body, raw[h.crcOffset-127:h.crcOffset]) {
					t.Fatalf("retry after short read, body=%x err=%v", c.Body, err)
				}
			})
		}
	}
}
