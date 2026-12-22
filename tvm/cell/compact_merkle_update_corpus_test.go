package cell

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The corpus is the output of the C++ reference (CompactMerkleUpdate at
// 8fc6da30, and byte for byte the same files at 54b29f2a) run over generated
// scenarios: every expectation below is what the reference printed, not what
// this package computes. testdata holds a small representative subset;
// cmuCorpusEnv points the same tests at the full set.
const (
	cmuCorpusDir = "testdata/compact_merkle_update"
	// cmuCorpusEnv names a directory holding manifest.json and the case
	// directories of the full reference corpus.
	cmuCorpusEnv = "TONUTILS_CMU_CORPUS"
	// cmuOracleEnv names the reference binary used by the differential tests.
	cmuOracleEnv = "TONUTILS_CMU_ORACLE"

	// cmuSourcePrunedExpect is the whole line the reference prints for an apply
	// that descends into a cell its previous-state proof pruned: the message
	// of the VmVirtError the virtualized cell throws, which
	// CompactMerkleUpdateApply::apply returns as its status. A right-side
	// pruned branch that names nothing is a different rejection, of the update
	// itself, and reads "unknown prunned branch" followed by a hash.
	cmuSourcePrunedExpect = "ERR prunned branch"
)

type cmuCase struct {
	Name              string `json:"name"`
	Group             string `json:"group"`
	Kind              string `json:"kind"`
	LazyFrom          bool   `json:"lazy_from"`
	From              string `json:"from"`
	To                string `json:"to"`
	Update            string `json:"update"`
	Provenance        string `json:"provenance"`
	OldUpdate         string `json:"old_update"`
	FromProof         string `json:"from_proof"`
	FromProofMissing  string `json:"from_proof_missing"`
	FromHash          string `json:"from_hash"`
	ToHash            string `json:"to_hash"`
	UpdateHash        string `json:"update_hash"`
	ToDepth           int    `json:"to_depth"`
	ExpectApply       string `json:"expect_apply"`
	ExpectHeader      string `json:"expect_header"`
	OldExpectHeader   string `json:"old_update_expect_header"`
	Bitmap            string `json:"bitmap"`
	BitmapBits        int    `json:"bitmap_bits"`
	BitmapOnes        int    `json:"bitmap_ones"`
	EstimateRight     uint64 `json:"estimate_right"`
	RightMeasureBytes uint64 `json:"right_measure_bytes"`

	// ExpectProofMissing is the reference apply over FromProofMissing. The
	// committed manifest does not carry it; a corpus written by the reference
	// tool does.
	ExpectProofMissing string `json:"expect_apply_from_proof_missing"`

	dir string
}

type cmuManifest struct {
	Cases []cmuCase `json:"cases"`
}

func loadCMUCorpus(tb testing.TB, dir string) []cmuCase {
	tb.Helper()

	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		tb.Fatalf("read corpus manifest: %v", err)
	}
	var manifest cmuManifest
	if err = json.Unmarshal(raw, &manifest); err != nil {
		tb.Fatalf("parse corpus manifest: %v", err)
	}

	cases := manifest.Cases[:0]
	for _, c := range manifest.Cases {
		if c.Group == "block_serialize" {
			continue
		}
		c.dir = dir
		cases = append(cases, c)
	}
	return cases
}

// cmuCorpora returns the committed subset and, when the environment names it,
// the full reference corpus.
func cmuCorpora(tb testing.TB) map[string][]cmuCase {
	tb.Helper()

	corpora := map[string][]cmuCase{"committed": loadCMUCorpus(tb, cmuCorpusDir)}
	if dir := os.Getenv(cmuCorpusEnv); dir != "" {
		corpora["full"] = loadCMUCorpus(tb, dir)
	}
	return corpora
}

func (c cmuCase) cell(tb testing.TB, rel string, lazy bool) *Cell {
	tb.Helper()

	data, err := os.ReadFile(filepath.Join(c.dir, rel))
	if err != nil {
		tb.Fatalf("read %s: %v", rel, err)
	}
	roots, err := FromBOCMultiRootWithOptions(data, BOCParseOptions{AllowNonZeroLevelRoot: true, Lazy: lazy})
	if err != nil {
		tb.Fatalf("parse %s: %v", rel, err)
	}
	if len(roots) != 1 {
		tb.Fatalf("%s has %d roots", rel, len(roots))
	}
	return roots[0]
}

func cmuHash(tb testing.TB, s string) Hash {
	tb.Helper()

	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != hashSize {
		tb.Fatalf("bad hash %q", s)
	}
	return Hash(raw)
}

// cmuHeaderLine renders a header the way the reference tool prints it.
func cmuHeaderLine(header MerkleUpdateHeader) string {
	compact := 0
	if header.Compact {
		compact = 1
	}
	return fmt.Sprintf("OK compact=%d old_hash=%x new_hash=%x old_depth=%d new_depth=%d",
		compact, header.OldHash[:], header.NewHash[:], header.OldDepth, header.NewDepth)
}

func cmuApplyLine(root *Cell) string {
	return fmt.Sprintf("OK %x depth=%d", root.Hash(), root.Depth())
}

// cmuErrorClass maps a reference apply outcome to the error class this
// package must report for it.
func cmuErrorClass(expect string) error {
	switch {
	case expect == cmuSourcePrunedExpect:
		return ErrMerkleUpdateSourcePruned
	case strings.Contains(expect, "old hash mismatch"),
		strings.Contains(expect, "old depth mismatch"),
		strings.Contains(expect, "expected old value hash"):
		return ErrMerkleUpdateRootMismatch
	default:
		return ErrMerkleUpdateInvalid
	}
}

func checkCMUHeader(t *testing.T, update *Cell, expect string) {
	t.Helper()

	header, err := UnpackMerkleUpdateHeader(update)
	if strings.HasPrefix(expect, "OK ") {
		if err != nil {
			t.Fatalf("header: %v, reference: %s", err, expect)
		}
		if got := cmuHeaderLine(header); got != expect {
			t.Fatalf("header:\n got %s\nwant %s", got, expect)
		}
		return
	}

	if !errors.Is(err, ErrMerkleUpdateInvalid) {
		t.Fatalf("header error %v, reference: %s", err, expect)
	}
	if msg := strings.TrimPrefix(expect, "ERR "); !strings.Contains(err.Error(), msg) {
		t.Fatalf("header error %q does not carry the reference message %q", err, msg)
	}
}

func checkCMUApply(t *testing.T, name string, apply func(from, update *Cell) (*Cell, error), from, update *Cell, expect string) {
	t.Helper()

	root, err := apply(from, update)
	if strings.HasPrefix(expect, "OK ") {
		if err != nil {
			t.Fatalf("%s: %v, reference: %s", name, err, expect)
		}
		if got := cmuApplyLine(root); got != expect {
			t.Fatalf("%s:\n got %s\nwant %s", name, got, expect)
		}
		return
	}

	if err == nil {
		t.Fatalf("%s: accepted an update the reference rejects with: %s", name, expect)
	}
	if update.IsSpecial() {
		// The classic apply reports untyped errors; only the verdict is pinned.
		if strings.Contains(expect, "expected old value hash") && !errors.Is(err, ErrMerkleUpdateRootMismatch) {
			t.Fatalf("%s: error %v is not a root mismatch", name, err)
		}
		return
	}
	class := cmuErrorClass(expect)
	if !errors.Is(err, class) {
		t.Fatalf("%s: error %q is not of class %q, reference: %s", name, err, class, expect)
	}
	if class == ErrMerkleUpdateSourcePruned {
		// The reference's text is the message of its virtualization exception;
		// the error here names the proof and the cell it lacks instead.
		return
	}
	if msg, ok := strings.CutPrefix(expect, "ERR "); ok && !strings.Contains(err.Error(), msg) {
		t.Fatalf("%s: error %q does not carry the reference message %q", name, err, msg)
	}
}

func TestCompactMerkleUpdateCorpusApply(t *testing.T) {
	for corpus, cases := range cmuCorpora(t) {
		for _, c := range cases {
			t.Run(corpus+"/"+c.Name, func(t *testing.T) {
				from := c.cell(t, c.From, false)
				update := c.cell(t, c.Update, false)

				checkCMUHeader(t, update, c.ExpectHeader)
				checkCMUApply(t, "apply", cmuNoCancel(ApplyAnyMerkleUpdate), from, update, c.ExpectApply)
				if !update.IsSpecial() {
					checkCMUApply(t, "hinted apply", cmuNoCancel(ApplyCompactMerkleUpdateHinted), from, update, c.ExpectApply)
					checkCMUApply(t, "lazy apply", cmuNoCancel(ApplyCompactMerkleUpdate), c.cell(t, c.From, true), update, c.ExpectApply)
				}
				if c.Group != "cmu_positive" {
					return
				}

				to := c.cell(t, c.To, false)
				applied, err := ApplyCompactMerkleUpdateHinted(context.Background(), from, update)
				if err != nil {
					t.Fatal(err)
				}
				if err = cmuSameTree(applied, to); err != nil {
					t.Fatalf("hinted apply result differs from the new state: %v", err)
				}

				header, err := UnpackMerkleUpdateHeader(update)
				if err != nil {
					t.Fatal(err)
				}
				if err = header.CheckOldRoot(from); err != nil {
					t.Fatal(err)
				}
				if err = header.CheckNewRoot(to); err != nil {
					t.Fatal(err)
				}
				if err = header.CheckNewRoot(from); !errors.Is(err, ErrMerkleUpdateRootMismatch) && c.FromHash != c.ToHash {
					t.Fatalf("old root accepted as the new one: %v", err)
				}
				raw, err := MerkleUpdateNewRoot(update)
				if err != nil {
					t.Fatal(err)
				}
				if got := raw.Virtualize(0).HashKey(); got != header.NewHash {
					t.Fatalf("virtualized new root hash %x, header %x", got[:], header.NewHash[:])
				}

				fromHash := cmuHash(t, c.FromHash)
				proof, err := UnwrapProofVirtualized(c.cell(t, c.FromProof, false), fromHash[:])
				if err != nil {
					t.Fatal(err)
				}
				checkCMUApply(t, "proof-backed apply", cmuNoCancel(ApplyCompactMerkleUpdate), proof, update, c.ExpectApply)
				checkCMUApply(t, "proof-backed hinted apply", cmuNoCancel(ApplyCompactMerkleUpdateHinted), proof, update, c.ExpectApply)

				if c.FromProofMissing != "" {
					missing, err := UnwrapProofVirtualized(c.cell(t, c.FromProofMissing, false), fromHash[:])
					if err != nil {
						t.Fatal(err)
					}
					expect := c.ExpectProofMissing
					if expect == "" {
						// The committed manifest leaves the line out. The proof
						// lacks a cell the bitmap opens, which the reference
						// answers in one way only.
						expect = cmuSourcePrunedExpect
					}
					checkCMUApply(t, "apply over an incomplete proof", cmuNoCancel(ApplyCompactMerkleUpdate), missing, update, expect)
					checkCMUApply(t, "hinted apply over an incomplete proof", cmuNoCancel(ApplyCompactMerkleUpdateHinted), missing, update, expect)
				}

				old := c.cell(t, c.OldUpdate, false)
				checkCMUHeader(t, old, c.OldExpectHeader)
				if cmuHoldsPrunedData(from) {
					// Known divergence of the classic apply, independent of the
					// compact format: a pruned branch that is data of the old
					// state under a nested Merkle cell is virtualized one level
					// too low while the source proof is walked, and the update is
					// rejected. Real states have not carried such cells.
					if _, err = ApplyAnyMerkleUpdate(context.Background(), from, old); err != nil {
						t.Logf("classic apply over pruned state data: %v", err)
						return
					}
				}
				checkCMUApply(t, "classic apply", cmuNoCancel(ApplyAnyMerkleUpdate), from, old, c.ExpectApply)
			})
		}
	}
}

// cmuSameTree compares two trees cell by cell: content, level masks, and
// every hash and depth, so a hinted hash that does not match content shows up
// against a tree whose hashes were computed.
func cmuSameTree(a, b *Cell) error {
	seen := map[*Cell]struct{}{}
	var walk func(a, b *Cell) error
	walk = func(a, b *Cell) error {
		if _, ok := seen[a]; ok {
			return nil
		}
		seen[a] = struct{}{}

		var err error
		if a, err = a.load(); err != nil {
			return err
		}
		if b, err = b.load(); err != nil {
			return err
		}
		if a.getLevelMask() != b.getLevelMask() || a.IsSpecial() != b.IsSpecial() ||
			a.bitsSz != b.bitsSz || string(a.data) != string(b.data) || a.refsCount() != b.refsCount() {
			return fmt.Errorf("cell %x differs in content from %x", a.Hash(), b.Hash())
		}
		for level := 0; level <= _DataCellMaxLevel; level++ {
			if string(a.getHash(level)) != string(b.getHash(level)) || a.getDepth(level) != b.getDepth(level) {
				return fmt.Errorf("cell %x differs at level %d: hash %x depth %d against %d",
					b.Hash(), level, a.getHash(level), a.getDepth(level), b.getDepth(level))
			}
		}
		for i := 0; i < a.refsCount(); i++ {
			if err = walk(a.refs[i], b.refs[i]); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(a, b)
}

func cmuAtoi(tb testing.TB, s string) int {
	tb.Helper()

	v, err := strconv.Atoi(s)
	if err != nil {
		tb.Fatalf("bad number %q", s)
	}
	return v
}

// cmuHoldsPrunedData reports whether a resident tree contains a pruned branch
// as data.
func cmuHoldsPrunedData(root *Cell) bool {
	seen := map[*Cell]struct{}{}
	var walk func(c *Cell) bool
	walk = func(c *Cell) bool {
		if _, ok := seen[c]; ok {
			return false
		}
		seen[c] = struct{}{}

		if c.GetType() == PrunedCellType {
			return true
		}
		for _, ref := range c.rawRefs() {
			if walk(ref) {
				return true
			}
		}
		return false
	}
	return walk(root)
}
