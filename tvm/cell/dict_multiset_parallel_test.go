package cell

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"testing"
)

// A batch applied on several goroutines must leave the very tree that one
// goroutine builds: replacements, insertions and deletions, in a tree that
// the batch covers thinly and in one that it covers whole.
func TestDictionaryMultisetParallelMatchesSequential(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	key := func(n uint64) []byte {
		out := make([]byte, 32)
		binary.BigEndian.PutUint64(out, n*0x9E3779B97F4A7C15)
		binary.BigEndian.PutUint64(out[24:], n)
		return out
	}
	value := func(n uint64) *Builder { return BeginCell().MustStoreUInt(n, 64) }

	for _, size := range []int{0, 40, 3000, 40000} {
		initial := make([]DictBulkKV, size)
		for i := range initial {
			initial[i] = DictBulkKV{Key: key(uint64(i)), Value: value(uint64(i))}
		}
		base, err := NewDictFromItems(256, initial)
		if err != nil {
			t.Fatal(err)
		}

		for round := 0; round < 4; round++ {
			var batch []DictBulkKV
			for i := 0; i < size; i++ {
				switch rng.Intn(12) {
				case 0:
					batch = append(batch, DictBulkKV{Key: key(uint64(i)), Value: value(rng.Uint64())})
				case 1:
					batch = append(batch, DictBulkKV{Key: key(uint64(i))})
				}
			}
			for i := 0; i < 2000; i++ {
				batch = append(batch, DictBulkKV{Key: key(uint64(size + round*2000 + i)), Value: value(rng.Uint64())})
			}

			sequential := base.Copy()
			if err = sequential.Multiset(append([]DictBulkKV(nil), batch...)); err != nil {
				t.Fatal(err)
			}
			for _, workers := range []int{2, 3, 8, 64} {
				parallel := base.Copy()
				if err = parallel.Multiset(append([]DictBulkKV(nil), batch...), workers); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(dictRootHash(sequential), dictRootHash(parallel)) {
					t.Fatalf("size=%d round=%d workers=%d: the parallel root differs", size, round, workers)
				}
			}
		}
	}
}

// A deletion of a key that the dictionary does not hold fails the batch on
// any number of goroutines.
func TestDictionaryMultisetParallelRefusesAbsentDeletion(t *testing.T) {
	items := make([]DictBulkKV, 4000)
	for i := range items {
		key := make([]byte, 32)
		binary.BigEndian.PutUint64(key, uint64(i)*0x9E3779B97F4A7C15)
		items[i] = DictBulkKV{Key: key, Value: BeginCell().MustStoreUInt(uint64(i), 64)}
	}
	dict, err := NewDictFromItems(256, append([]DictBulkKV(nil), items[:3000]...))
	if err != nil {
		t.Fatal(err)
	}

	batch := append([]DictBulkKV(nil), items[:2000]...)
	batch = append(batch, DictBulkKV{Key: items[3500].Key})
	if err = dict.Multiset(batch, 8); err == nil {
		t.Fatal("a batch that deletes an absent key was applied")
	}
	if err = dict.Multiset(nil, 0); err == nil {
		t.Fatal("a parallelism of zero was taken")
	}
}
