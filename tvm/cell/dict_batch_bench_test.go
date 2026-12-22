package cell

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"testing"
)

func BenchmarkDictionaryBatch256Bit(b *testing.B) {
	const n = 4096
	initial := BeginCell().MustStoreUInt(42, 64)
	changed := BeginCell().MustStoreUInt(43, 64)
	items := make([]DictBulkKV, n)
	var want uint64
	for i := range items {
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], uint64(i))
		k := sha256.Sum256(buf[:])
		items[i] = DictBulkKV{Key: k[:], Value: initial}
		want += dictEntryChecksum(k[:], 42)
	}

	base, err := NewDictFromItems(256, append([]DictBulkKV(nil), items...))
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		count, workers int
		same           bool
	}{{16, 1, false}, {64, 1, false}, {256, 1, false}, {4096, 1, false}, {256, 4, false}, {16, 1, true}} {
		name := fmt.Sprintf("Batch%dx%d", tc.count, tc.workers)
		if tc.same {
			name += "Unchanged"
		}
		b.Run(name, func(b *testing.B) {
			updates := append([]DictBulkKV(nil), items...)
			if !tc.same {
				for j := range updates {
					updates[j].Value = changed
				}
			}
			work := make([]DictBulkKV, tc.count)
			for i := 0; b.Loop(); i++ {
				off := (i * tc.count) & (n - 1)
				copy(work, updates[off:off+tc.count])
				d := *base
				if err := d.Multiset(work, tc.workers); err != nil {
					b.Fatal(err)
				}
				if d.AsCell() == nil {
					b.Fatal("empty result")
				}
			}
		})
	}
	b.Run("Build4096", func(b *testing.B) {
		work := make([]DictBulkKV, n)
		for b.Loop() {
			copy(work, items)
			d, err := NewDictFromItems(256, work)
			if err != nil {
				b.Fatal(err)
			}
			if d.AsCell() == nil {
				b.Fatal("empty result")
			}
		}
	})
	b.Run("LoadAll", func(b *testing.B) {
		for b.Loop() {
			pairs, err := base.LoadAll()
			if err != nil {
				b.Fatal(err)
			}
			var sum uint64
			for _, item := range pairs {
				var raw [32]byte
				if err := item.Key.LoadSliceInto(raw[:], 256); err != nil {
					b.Fatal(err)
				}
				sum += dictEntryChecksum(raw[:], item.Value.MustLoadUInt(64))
			}
			if sum != want {
				b.Fatal(sum, want)
			}
		}
	})
	b.Run("Borrowed", func(b *testing.B) {
		for b.Loop() {
			var sum uint64
			err := base.ForEachBorrowed(false, false, func(item DictItemView) error {
				var raw [32]byte
				if err := item.Key.LoadSliceInto(raw[:], 256); err != nil {
					return err
				}
				sum += dictEntryChecksum(raw[:], item.Value.MustLoadUInt(64))
				return nil
			})
			if err != nil || sum != want {
				b.Fatal(err, sum, want)
			}
		}
	})
	b.Run("Raw", func(b *testing.B) {
		for b.Loop() {
			var sum uint64
			err := base.ForEachRaw(func(raw []byte, v Slice) error {
				sum += dictEntryChecksum(raw, v.MustLoadUInt(64))
				return nil
			})
			if err != nil || sum != want {
				b.Fatal(err, sum, want)
			}
		}
	})
}

func dictEntryChecksum(k []byte, v uint64) uint64 {
	return (binary.BigEndian.Uint64(k) ^ binary.BigEndian.Uint64(k[8:]) ^ binary.BigEndian.Uint64(k[16:]) ^ binary.BigEndian.Uint64(k[24:])) + v
}
