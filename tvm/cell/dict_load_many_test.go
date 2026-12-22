package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/rand"
	"sync"
	"testing"
)

// A batch of lookups finds what single lookups find, on any number of
// goroutines: every held key once for each time it was asked, with its value,
// and no key that the dictionary does not hold.
func TestDictionaryLoadManyMatchesSingleLookups(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	for _, keySz := range []uint{7, 16, 64, 256} {
		keyBytes := int(keySz+7) / 8
		key := func(n uint64) []byte {
			raw := make([]byte, 32)
			binary.BigEndian.PutUint64(raw, n*0x9E3779B97F4A7C15)
			binary.BigEndian.PutUint64(raw[24:], n)
			out := bytes.Clone(raw[:keyBytes])
			if rest := keySz % 8; rest != 0 {
				out[keyBytes-1] &= byte(0xFF) << (8 - rest)
			}
			return out
		}

		for _, size := range []int{0, 1, 2, 90, 5000} {
			dict := NewDict(keySz)
			for i := 0; i < size; i++ {
				if err := dict.SetBuilderByBytesKey(key(uint64(i)), BeginCell().MustStoreUInt(uint64(i), 64)); err != nil {
					t.Fatal(err)
				}
			}

			var keys [][]byte
			for i := 0; i < size+300; i++ {
				switch rng.Intn(4) {
				case 0:
					keys = append(keys, key(uint64(i)))
				case 1:
					keys = append(keys, key(uint64(i)), key(uint64(i)))
				case 2:
					keys = append(keys, key(uint64(size+1000+i)))
				}
			}
			rng.Shuffle(len(keys), func(i, j int) { keys[i], keys[j] = keys[j], keys[i] })

			for _, workers := range []int{1, 2, 8, 64} {
				var mu sync.Mutex
				seen := make(map[int][]byte)
				err := dict.LoadManyByBytes(keys, func(index int, value *Slice) error {
					data, err := value.Copy().LoadSlice(value.BitsLeft())
					if err != nil {
						return err
					}
					mu.Lock()
					defer mu.Unlock()

					if _, twice := seen[index]; twice {
						t.Errorf("key %d was visited twice", index)
					}
					seen[index] = data
					return nil
				}, workers)
				if err != nil {
					t.Fatal(err)
				}

				for i, k := range keys {
					var value Slice
					err := dict.LoadValueByBytesKeyInto(k, &value)
					got, found := seen[i]
					if errors.Is(err, ErrNoSuchKeyInDict) {
						if found {
							t.Fatalf("keySz=%d size=%d workers=%d: an absent key was visited", keySz, size, workers)
						}
						continue
					}
					if err != nil {
						t.Fatal(err)
					}
					want, err := value.LoadSlice(value.BitsLeft())
					if err != nil {
						t.Fatal(err)
					}
					if !found || !bytes.Equal(got, want) {
						t.Fatalf("keySz=%d size=%d workers=%d key %x: visited %v with %x, a lookup reads %x", keySz, size, workers, k, found, got, want)
					}
				}
			}
		}
	}
}

func TestDictionaryLoadManyReportsItsErrors(t *testing.T) {
	dict := NewDict(256)
	keys := make([][]byte, 500)
	for i := range keys {
		keys[i] = make([]byte, 32)
		binary.BigEndian.PutUint64(keys[i], uint64(i)*0x9E3779B97F4A7C15)
		if err := dict.SetBuilderByBytesKey(keys[i], BeginCell().MustStoreUInt(uint64(i), 64)); err != nil {
			t.Fatal(err)
		}
	}

	stop := errors.New("stop")
	for _, workers := range []int{1, 8} {
		err := dict.LoadManyByBytes(keys, func(index int, value *Slice) error {
			if index == 333 {
				return stop
			}
			return nil
		}, workers)
		if !errors.Is(err, stop) {
			t.Fatalf("workers=%d: the error of a visit was lost: %v", workers, err)
		}
	}
	if err := dict.LoadManyByBytes([][]byte{{1}}, func(int, *Slice) error { return nil }); err == nil {
		t.Fatal("a short key was taken")
	}
	if err := dict.LoadManyByBytes(keys, func(int, *Slice) error { return nil }, 0); err == nil {
		t.Fatal("a parallelism of zero was taken")
	}
}
