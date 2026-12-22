package cell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// cmuFuzzEnv sets how many scenarios each differential loop runs against the
// reference binary; the default keeps the opt-in test under a minute.
const cmuFuzzEnv = "TONUTILS_CMU_FUZZ"

type cmuOracle struct {
	bin string
	dir string
	seq int
}

func newCMUOracle(t *testing.T) *cmuOracle {
	t.Helper()

	bin := os.Getenv(cmuOracleEnv)
	if bin == "" {
		t.Skipf("%s is not set: no reference binary to compare against", cmuOracleEnv)
	}
	return &cmuOracle{bin: bin, dir: t.TempDir()}
}

func (o *cmuOracle) run(t *testing.T, args ...string) string {
	t.Helper()

	out, err := exec.Command(o.bin, args...).Output()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("run reference: %v", err)
	}
	line, _, _ := strings.Cut(string(out), "\n")
	if line == "" {
		t.Fatalf("reference printed nothing for %v (%v)", args, err)
	}
	return line
}

func (o *cmuOracle) file(t *testing.T, root *Cell) string {
	t.Helper()

	o.seq++
	path := filepath.Join(o.dir, strconv.Itoa(o.seq)+".boc")
	if err := os.WriteFile(path, root.ToBOC(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// apply runs the reference apply over a resident old state.
func (o *cmuOracle) apply(t *testing.T, from, update string) string {
	return o.run(t, "mu-apply", from, update)
}

func cmuFuzzIterations(t *testing.T, fallback int) int {
	if raw := os.Getenv(cmuFuzzEnv); raw != "" {
		return cmuAtoi(t, raw)
	}
	return fallback
}

// cmuVerdict renders an apply outcome the way the reference prints it, down
// to the class of a rejection: the new state, a previous-state proof that
// lacks a cell the update opens, or an update that is refused for itself.
func cmuVerdict(root *Cell, err error) string {
	switch {
	case err == nil:
		return cmuApplyLine(root)
	case errors.Is(err, ErrMerkleUpdateSourcePruned):
		return cmuSourcePrunedExpect
	default:
		return "ERR"
	}
}

func cmuReferenceVerdict(line string) string {
	switch {
	case strings.HasPrefix(line, "OK "):
		return line
	case line == cmuSourcePrunedExpect:
		return cmuSourcePrunedExpect
	default:
		return "ERR"
	}
}

// TestCompactMerkleUpdateOracleGenerate feeds updates generated here to the
// reference apply: over the resident old state, and over a proof of it that
// carries nothing but the cells the build reported.
func TestCompactMerkleUpdateOracleGenerate(t *testing.T) {
	oracle := newCMUOracle(t)

	check := func(name string, from, to *Cell, rs *ReadSet) {
		t.Helper()

		build, err := rs.CreateCompactMerkleUpdateApplied(to, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := cmuApplyLine(to)
		fromFile, updateFile := oracle.file(t, from), oracle.file(t, build.Update)
		if got := oracle.apply(t, fromFile, updateFile); got != want {
			t.Fatalf("%s: reference apply: %s, want %s", name, got, want)
		}

		visited := cmuHashSet(build.OldVisited)
		proof, err := from.CreateHashUsageProof(func(hash Hash) bool {
			_, ok := visited[hash]
			return ok
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := oracle.run(t, "mu-apply", "--from-proof", oracle.file(t, proof), updateFile); got != want {
			t.Fatalf("%s: reference apply over the reported cells only: %s, want %s", name, got, want)
		}
		if got := oracle.run(t, "mu-header", updateFile); !strings.HasPrefix(got, "OK compact=1 ") {
			t.Fatalf("%s: reference header: %s", name, got)
		}
	}

	shapes := 0
	for _, spec := range cmuSpecs() {
		from, target := preparedTree(t, spec)
		if from.Level() != 0 || target.Level() != 0 {
			continue
		}
		rs := NewReadSet(from)
		check(fmt.Sprintf("%s/size=%d/changes=%d", spec.shape, spec.size, spec.changes), from, cmuRecordedTransition(t, rs.Root(), target), rs)
		shapes++
	}

	nested, _ := newCMUNestedCase(t)
	check("nested", nested.from, nested.to, nested.rs)

	dicts := cmuFuzzIterations(t, 40)
	for i := 0; i < dicts; i++ {
		rnd := rand.New(rand.NewSource(int64(i)))
		c := newCMUDictCase(t, 1+rnd.Intn(3000), rnd.Intn(300), int64(1000+i))
		check(fmt.Sprintf("dict/%d", i), c.from, c.to, c.rs)
	}
	t.Logf("reference applied %d tree-shaped and %d dictionary-shaped updates generated here, each over the old state and over a proof of its opened cells", shapes, dicts)
}

// TestCompactMerkleUpdateOracleIncompleteProof takes one opened cell out of
// the previous-state proof of updates generated here and has the reference
// apply them over it. The reference refuses with the line it keeps for a proof
// that falls short, and the apply here has to land in the class that says the
// same: the proof, not the update, is what cannot be judged.
func TestCompactMerkleUpdateOracleIncompleteProof(t *testing.T) {
	oracle := newCMUOracle(t)

	cases, refused := cmuFuzzIterations(t, 40), 0
	for i := 0; i < cases; i++ {
		rnd := rand.New(rand.NewSource(int64(5000 + i)))
		c := newCMUDictCase(t, 1+rnd.Intn(3000), 1+rnd.Intn(300), int64(6000+i))
		name := fmt.Sprintf("dict/%d", i)

		build, err := c.rs.CreateCompactMerkleUpdateApplied(c.to, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		// The root is the proof's own body and cannot be pruned out of it.
		rootHash := c.from.HashKey()
		var opened []Hash
		for _, hash := range build.OldVisited {
			if hash != rootHash {
				opened = append(opened, hash)
			}
		}
		if len(opened) == 0 {
			// A transition that changes nothing below the root leaves no
			// opened cell to take out.
			continue
		}

		carried := cmuHashSet(build.OldVisited)
		delete(carried, opened[rnd.Intn(len(opened))])
		proof, err := c.from.CreateHashUsageProof(func(hash Hash) bool {
			_, ok := carried[hash]
			return ok
		})
		if err != nil {
			t.Fatal(err)
		}

		line := oracle.run(t, "mu-apply", "--from-proof", oracle.file(t, proof), oracle.file(t, build.Update))
		if line != cmuSourcePrunedExpect {
			t.Fatalf("%s: reference apply over a proof without an opened cell: %s, want %s", name, line, cmuSourcePrunedExpect)
		}

		// What is judged is the bytes the reference was handed.
		update, err := FromBOC(build.Update.ToBOC())
		if err != nil {
			t.Fatal(err)
		}
		for mode, apply := range map[string]func(ctx context.Context, from, update *Cell) (*Cell, error){
			"verified": ApplyCompactMerkleUpdate, "hinted": ApplyCompactMerkleUpdateHinted,
		} {
			virtual, err := UnwrapProofVirtualized(proof, rootHash[:])
			if err != nil {
				t.Fatal(err)
			}

			root, err := apply(context.Background(), virtual, update)
			if got := cmuVerdict(root, err); got != cmuReferenceVerdict(line) {
				t.Fatalf("%s, %s apply over a proof without an opened cell: %s (%v), reference: %s", name, mode, got, err, line)
			}
			checkCMUApply(t, name+" "+mode, cmuNoCancel(apply), virtual, update, line)
		}
		refused++
	}
	if refused*2 < cases {
		t.Fatalf("only %d of %d generated updates opened a cell below the root", refused, cases)
	}
	t.Logf("reference and both applies refused %d updates over a previous-state proof lacking one opened cell", refused)
}

// TestCompactMerkleUpdateOracleScenarios has the reference generate fresh
// scenarios — random trees with pruned branches and nested proofs, and
// dictionaries — and requires its outcome of every one: apply, header,
// proof-backed apply, and the reference's own update bytes rebuilt from the
// dumped provenance.
func TestCompactMerkleUpdateOracleScenarios(t *testing.T) {
	oracle := newCMUOracle(t)

	iterations := cmuFuzzIterations(t, 200)
	for i := 0; i < iterations; i++ {
		dir := filepath.Join(oracle.dir, "scenario")
		args := []string{"mu-random", "--seed=" + strconv.Itoa(700000+i), "--out=" + dir}
		switch i % 4 {
		case 1:
			args = append(args, "--no-pruned")
		case 2:
			args = append(args, "--from-max=200", "--to-max=200")
		case 3:
			args = []string{"mu-dict", "--seed=" + strconv.Itoa(700000+i), "--keys=" + strconv.Itoa(1+i%700),
				"--ops=" + strconv.Itoa(i%60), "--out=" + dir}
		}
		if out, err := exec.Command(oracle.bin, args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}

		raw, err := os.ReadFile(filepath.Join(dir, "case", "case.json"))
		if err != nil {
			t.Fatal(err)
		}
		var c cmuCase
		if err = json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		c.dir = dir
		name := strings.Join(args[:2], " ")

		from, update, to := c.cell(t, c.From, false), c.cell(t, c.Update, false), c.cell(t, c.To, false)
		checkCMUHeader(t, update, c.ExpectHeader)
		checkCMUApply(t, name, cmuNoCancel(ApplyCompactMerkleUpdate), from, update, c.ExpectApply)
		checkCMUApply(t, name+" hinted", cmuNoCancel(ApplyCompactMerkleUpdateHinted), from, update, c.ExpectApply)
		checkCMUApply(t, name+" lazy", cmuNoCancel(ApplyCompactMerkleUpdate), c.cell(t, c.From, true), update, c.ExpectApply)

		fromHash := cmuHash(t, c.FromHash)
		proof, err := UnwrapProofVirtualized(c.cell(t, c.FromProof, false), fromHash[:])
		if err != nil {
			t.Fatal(err)
		}
		checkCMUApply(t, name+" proof-backed", cmuNoCancel(ApplyCompactMerkleUpdate), proof, update, c.ExpectApply)

		// And back: the same scenario replayed over a record here must give an
		// update the reference accepts.
		rs, replayed := cmuReplay(t, c)
		build, err := rs.CreateCompactMerkleUpdateApplied(replayed, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		cmuCheckBuild(t, name, rs.Source(), replayed, build)
		if got := oracle.apply(t, filepath.Join(dir, c.From), oracle.file(t, build.Update)); got != cmuApplyLine(to) {
			t.Fatalf("%s: reference apply of the update generated here: %s", name, got)
		}
	}
	t.Logf("%d reference scenarios agreed", iterations)
}

// cmuMutate returns the update with one cell changed and every hash above it
// honestly recomputed, the header's new hash and depth included, so that the
// corruption is judged by the walks rather than by the first hash check. ok is
// false when the change cannot be expressed as a level-zero update.
func cmuMutate(rnd *rand.Rand, update *Cell) (mutated *Cell, ok bool) {
	defer func() {
		// Builders refuse some forged cells by panicking in their Must forms.
		if recover() != nil {
			mutated, ok = nil, false
		}
	}()

	type place struct {
		cell *Cell
		path []int
	}
	var places []place
	seen := map[*Cell]struct{}{}
	var collect func(cell *Cell, path []int)
	collect = func(cell *Cell, path []int) {
		if _, dup := seen[cell]; dup {
			return
		}
		seen[cell] = struct{}{}
		places = append(places, place{cell: cell, path: append([]int(nil), path...)})
		for i, ref := range cell.rawRefs() {
			collect(ref, append(path, i))
		}
	}
	collect(update, nil)

	target := places[rnd.Intn(len(places))]
	forged := func(cell *Cell) (*Cell, error) {
		data := append([]byte(nil), cell.data...)
		bits := uint(cell.bitsSz)
		refs := append([]*Cell(nil), cell.rawRefs()...)
		switch op := rnd.Intn(10); {
		case op < 6 && bits > 0:
			bit := rnd.Intn(int(bits))
			data[bit>>3] ^= 0x80 >> (bit & 7)
		case op < 7 && bits > 1:
			bits--
		case op < 8 && bits < 1023:
			bits++
			data = append(data, 0)
		case op < 9 && len(refs) > 1:
			refs[0], refs[len(refs)-1] = refs[len(refs)-1], refs[0]
		default:
			if len(refs) == 0 {
				return nil, errors.New("nothing to drop")
			}
			refs = refs[:len(refs)-1]
		}

		builder := BeginCell()
		if err := builder.storeBitRange(data, 0, bits); err != nil {
			return nil, err
		}
		for _, ref := range refs {
			if err := builder.StoreRef(ref); err != nil {
				return nil, err
			}
		}
		return finalizeCellFromBuilder(builder, cell.IsSpecial())
	}

	var rebuild func(cell *Cell, path []int) (*Cell, error)
	rebuild = func(cell *Cell, path []int) (*Cell, error) {
		if len(path) == 0 {
			return forged(cell)
		}

		refs := append([]*Cell(nil), cell.rawRefs()...)
		child, err := rebuild(refs[path[0]], path[1:])
		if err != nil {
			return nil, err
		}
		refs[path[0]] = child

		if cell.GetType() == MerkleProofCellType {
			return CreateMerkleProof(child)
		}
		if cell == update && path[0] == 1 && child.GetType() == MerkleProofCellType && child.Level() == 0 {
			// Keep the header in step with the right side it commits to.
			header := append([]byte(nil), cell.data...)
			copy(header[1+hashSize:], child.data[1:1+hashSize])
			copy(header[1+2*hashSize+depthSize:], child.data[1+hashSize:1+hashSize+depthSize])
			return BeginCell().MustStoreSlice(header, uint(cell.bitsSz)).MustStoreRef(refs[0]).MustStoreRef(refs[1]).EndCell(), nil
		}
		return cell.RebuildWithRefs(refs)
	}

	mutated, err := rebuild(update, target.path)
	if err != nil || mutated.Level() != 0 || mutated.HashKey() == update.HashKey() {
		return nil, false
	}
	return mutated, true
}

// TestCompactMerkleUpdateOracleMutations corrupts updates and requires the
// reference's verdict on each: the same new state when it is accepted, a
// rejection of the same class when it is not.
func TestCompactMerkleUpdateOracleMutations(t *testing.T) {
	oracle := newCMUOracle(t)

	type seedCase struct {
		name     string
		from     *Cell
		fromFile string
		update   *Cell
	}
	var seeds []seedCase
	for _, c := range loadCMUCorpus(t, cmuCorpusDir) {
		if c.Group != "cmu_positive" && c.Group != "cmu_positive_crafted" {
			continue
		}
		seeds = append(seeds, seedCase{
			name: c.Name, from: c.cell(t, c.From, false),
			fromFile: filepath.Join(c.dir, c.From), update: c.cell(t, c.Update, false),
		})
	}

	iterations := cmuFuzzIterations(t, 1500)
	rnd := rand.New(rand.NewSource(2026121120))
	accepted, rejected, texts := 0, 0, 0
	classes := map[string]int{}
	for done := 0; done < iterations; {
		seed := seeds[rnd.Intn(len(seeds))]
		mutated, ok := cmuMutate(rnd, seed.update)
		if !ok {
			continue
		}
		// What is judged is the bytes: the reference parses them, so must we.
		parsed, err := FromBOCMultiRootWithOptions(mutated.ToBOC(), BOCParseOptions{})
		if err != nil {
			continue
		}
		done++

		line := oracle.apply(t, seed.fromFile, oracle.file(t, mutated))
		want := cmuReferenceVerdict(line)
		for mode, apply := range map[string]func(from, update *Cell) (*Cell, error){
			"verified": cmuNoCancel(ApplyCompactMerkleUpdate), "hinted": cmuNoCancel(ApplyCompactMerkleUpdateHinted),
		} {
			root, err := apply(seed.from, parsed[0])
			if got := cmuVerdict(root, err); got != want {
				t.Fatalf("%s, %s apply of a mutated update: %s (%v), reference: %s\nupdate: %x",
					seed.name, mode, got, err, line, mutated.ToBOC())
			}
			if err != nil && mode == "verified" {
				msg := strings.TrimPrefix(line, "ERR ")
				if strings.Contains(err.Error(), msg) {
					texts++
				} else {
					t.Logf("%s: same verdict, different text: %q against reference %q", seed.name, err, msg)
				}
				if reason, _, cut := strings.Cut(msg, "branch "); cut {
					msg = reason + "branch"
				}
				classes[msg]++
			}
		}
		if strings.HasPrefix(want, "OK ") {
			accepted++
		} else {
			rejected++
		}
	}
	t.Logf("%d mutated updates: %d accepted by both with the same state, %d rejected by both (%d with the reference's message)",
		iterations, accepted, rejected, texts)
	t.Logf("rejection reasons: %v", classes)
}

// BenchmarkCompactMerkleUpdateCorpus measures apply, generate and the
// estimator on the reference corpus' own largest dictionary case, the one the
// reference timings are quoted for.
func BenchmarkCompactMerkleUpdateCorpus(b *testing.B) {
	dir := os.Getenv(cmuCorpusEnv)
	if dir == "" {
		b.Skipf("%s is not set", cmuCorpusEnv)
	}

	for _, c := range loadCMUCorpus(b, dir) {
		if c.Name != "dict_08_k256_n20000_ops1500" {
			continue
		}
		from, update := c.cell(b, c.From, false), c.cell(b, c.Update, false)
		classic := c.cell(b, c.OldUpdate, false)
		rs, to := cmuReplay(b, c)

		for name, apply := range map[string]func(from, update *Cell) (*Cell, error){
			"apply": cmuNoCancel(ApplyCompactMerkleUpdate), "apply_hinted": cmuNoCancel(ApplyCompactMerkleUpdateHinted),
		} {
			b.Run(name, func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if _, err := apply(from, update); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
		b.Run("apply_classic", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := ApplyMerkleUpdate(from, classic); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("generate", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := rs.CreateCompactMerkleUpdateApplied(to, 0); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("generate_classic", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, _, err := rs.CreateMerkleUpdateApplied(to); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("estimate", func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				stat := NewCompactMerkleUpdateRightStat(rs)
				if err := stat.AddRoot(to); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
