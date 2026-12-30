package cell

import (
	"math/rand"
	"testing"
)

func TestBuilderEqualsStoredWidths(t *testing.T) {
	rng := rand.New(rand.NewSource(71810))
	refs := [4]*Cell{}
	for i := range refs {
		refs[i] = BeginCell().MustStoreUInt(uint64(i+1), 8).EndCell()
	}
	for n := 0; n <= 1023; n++ {
		p := make([]byte, (n+7)/8)
		rng.Read(p)
		builder := BeginCell().MustStoreSlice(p, uint(n))
		for i := 0; i <= 4; i++ {
			if i > 0 {
				builder.MustStoreRef(refs[i-1])
			}
			cell := builder.EndCell()
			b := cell.ToBuilder()
			same := func(want bool) {
				t.Helper()
				if got := b.EqualsCell(cell); got != want {
					t.Fatalf("bits=%d refs=%d got %t", n, i, got)
				}
			}
			same(true)
			if n&7 != 0 {
				b.data[n/8] ^= byte(0xff >> uint(n&7))
				same(true)
			}
			if n > 0 {
				for _, j := range []int{0, n / 2, n - 1} {
					bit := byte(0x80 >> (j & 7))
					b.data[j/8] ^= bit
					same(false)
					b.data[j/8] ^= bit
				}
			}
			for j := range b.rawRefs() {
				b.refs[j] = refs[j].copy()
				same(true)
				b.refs[j] = refs[(j+1)%4]
				same(false)
				b.refs[j] = refs[j]
			}
		}
	}
}
