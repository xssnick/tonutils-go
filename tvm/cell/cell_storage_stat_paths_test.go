package cell

import (
	"fmt"
	"testing"
)

// Use complete value keys in an independent map. Revisit shared nodes
// through new cells as well as identical pointers, including lazy refs.
func TestStorageStatMultiRootParity(t *testing.T) {
	tree, _, _ := buildLargeBOCBenchmarkRoot(t, 1<<20)
	skeleton := CreateProofSkeleton()
	skeleton.ProofRef(0).ProofRef(0).SetRecursive()
	proof, err := tree.CreateProof(skeleton)
	if err != nil {
		t.Fatal(err)
	}
	for i, source := range []*Cell{tree, proof} {
		raw := source.ToBOCWithOptions(BOCSerializeOptions{WithIndex: true, WithCacheBits: true, WithIntHashes: true, WithCRC32C: true})
		fresh, err := FromBOC(raw)
		if err != nil {
			t.Fatal(err)
		}
		lazy, err := FromBOCWithOptions(raw, BOCParseOptions{Lazy: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, hint := range []int{0, 32, 8192, 22000} {
			t.Run(fmt.Sprintf("%d_%d", i, hint), func(t *testing.T) {
				for _, checkProof := range []bool{false, true} {
					seen := map[Hash]bool{}
					var want StorageStat
					var read *ReadSet
					if checkProof {
						read = NewReadSet(fresh)
						child := fresh.MustPeekRef(0)
						if i == 0 {
							read.Record(child)
						}
					}
					var visit func(*Cell)
					visit = func(c *Cell) {
						h := c.HashKey()
						if seen[h] {
							want.InternalRefs++
							return
						}
						if _, ok := read.Prunable(h); ok {
							want.ExternalRefs++
							return
						}
						seen[h] = true
						want.InternalRefs++
						want.Cells++
						body, err := c.Prewarm()
						if err != nil {
							t.Fatal(err)
						}
						want.Bits += uint64(body.BitsSize())
						for j := 0; j < int(body.RefsNum()); j++ {
							visit(body.MustPeekRef(j))
						}
					}
					st := NewCellStorageStatSized(hint, hint)
					for j, c := range []*Cell{lazy, fresh, source, fresh.MustPeekRef(0), fresh} {
						visit(c)
						var e error
						if checkProof {
							e = st.AddProof(c, read)
						} else {
							e = st.AddCell(c)
						}
						if e != nil {
							t.Fatal(e)
						}
						if got := st.TotalStat(); got != want {
							t.Fatalf("step %d proof %v got %+v want %+v", j, checkProof, got, want)
						}
						if checkProof && j == 0 {
							read.Record(fresh)
						}
					}
				}
			})
		}
	}
}
