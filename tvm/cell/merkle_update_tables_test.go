package cell

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"runtime"
	"testing"
)

func TestMerkleUpdateExactTablesKeepFingerprintCollisionsDistinct(t *testing.T) {
	useIdentityTableSeed(t)

	var first, second Hash
	copy(first[:4], []byte{1, 2, 3, 4})
	copy(second[:4], []byte{1, 2, 3, 4})
	first[31] = 1
	second[31] = 2
	requireMerkleUpdateFingerprintCollision(t, []Hash{first, second})

	hashes := newMerkleUpdateHashTable[int](1)
	hashes.store(first, 11)
	hashes.store(second, 22)
	if got, ok := hashes.lookup(first); !ok || got != 11 {
		t.Fatalf("first colliding hash = %d, %v", got, ok)
	}
	if got, ok := hashes.lookup(second); !ok || got != 22 {
		t.Fatalf("second colliding hash = %d, %v", got, ok)
	}

	visits := newMerkleUpdateVisitTable[int](1)
	visits.store(merkleUpdateVisitKey{hash: first, merkleDepth: 0}, 1)
	visits.store(merkleUpdateVisitKey{hash: first, merkleDepth: 1}, 2)
	visits.store(merkleUpdateVisitKey{hash: second, merkleDepth: 0}, 3)
	for key, want := range map[merkleUpdateVisitKey]int{
		{hash: first, merkleDepth: 0}:  1,
		{hash: first, merkleDepth: 1}:  2,
		{hash: second, merkleDepth: 0}: 3,
	} {
		if got, ok := visits.lookup(key); !ok || got != want {
			t.Fatalf("visit %#v = %d, %v; want %d", key, got, ok, want)
		}
	}

	left := BeginCell().MustStoreUInt(7, 8).EndCell()
	right, err := FromBOC(left.ToBOC())
	if err != nil {
		t.Fatal(err)
	}
	if left == right || left.HashKey() != right.HashKey() {
		t.Fatal("test requires distinct pointers with equal hashes")
	}
	pointers := newMerkleUpdateCellVisitTable(1)
	pointers.store(left, 0)
	if pointers.contains(right, 0) {
		t.Fatal("pointer visit table collapsed a distinct equal-hash cell")
	}
	pointers.store(right, 0)
	if !pointers.contains(left, 0) || !pointers.contains(right, 0) {
		t.Fatal("pointer visit table lost an exact entry")
	}
}

// merkleUpdateTableTestHashes returns count distinct hashes. Colliding ones
// agree, under the identity seed, in the fingerprint of either table: in the
// leading word, which the visit table reads, and in the XOR of the four leading
// bytes of every word, which the hash table reads. All of them start probing
// from one home slot then.
func merkleUpdateTableTestHashes(t *testing.T, count int, colliding bool) []Hash {
	t.Helper()

	rnd := rand.New(rand.NewSource(2026122001))
	hashes := make([]Hash, count)
	for i := range hashes {
		hash := &hashes[i]
		rnd.Read(hash[:])
		if colliding {
			copy(hash[:8], []byte{1, 2, 3, 4, 5, 6, 7, 8})
			others := binary.LittleEndian.Uint32(hash[8:]) ^ binary.LittleEndian.Uint32(hash[16:])
			binary.LittleEndian.PutUint32(hash[24:], others)
		}
		binary.LittleEndian.PutUint32(hash[28:], uint32(i))
	}
	if colliding {
		requireMerkleUpdateFingerprintCollision(t, hashes)
	}

	return hashes
}

// requireMerkleUpdateFingerprintCollision keeps the collision tests honest: a
// fingerprint that started reading other bytes would leave them testing nothing.
func requireMerkleUpdateFingerprintCollision(t *testing.T, hashes []Hash) {
	t.Helper()

	for _, hash := range hashes[1:] {
		if wholeHashFingerprint(hash) != wholeHashFingerprint(hashes[0]) || TableFingerprint(hash) != TableFingerprint(hashes[0]) {
			t.Fatalf("hashes %x and %x do not collide", hash, hashes[0])
		}
	}
}

func occupiedMerkleUpdateSlots(slots []uint32) int {
	occupied := 0
	for _, slot := range slots {
		if slot != 0 {
			occupied++
		}
	}

	return occupied
}

// add is the seen-or-record step of the update walks: it has to record a key
// exactly once whether the insert lands in a free slot or forces the table to
// grow, and it has to tell two keys apart that share a home slot.
func TestMerkleUpdateVisitTableAddRecordsOnce(t *testing.T) {
	for _, colliding := range []bool{false, true} {
		t.Run(fmt.Sprintf("colliding=%v", colliding), func(t *testing.T) {
			if colliding {
				useIdentityTableSeed(t)
			}

			const count = 300

			hashes := merkleUpdateTableTestHashes(t, count/2, colliding)
			keys := make([]merkleUpdateVisitKey, 0, count)
			for _, hash := range hashes {
				keys = append(keys,
					merkleUpdateVisitKey{hash: hash, merkleDepth: 0},
					merkleUpdateVisitKey{hash: hash, merkleDepth: 1},
				)
			}

			// The zero table is what the proof walk starts from.
			var table merkleUpdateVisitTable[int]
			for i, key := range keys {
				if !table.add(key, i) {
					t.Fatalf("add refused new key %d", i)
				}
				if table.add(key, -1) {
					t.Fatalf("add recorded key %d a second time", i)
				}
				if len(table.entries) != i+1 {
					t.Fatalf("table holds %d entries after %d keys", len(table.entries), i+1)
				}
			}

			if len(table.slots) < 2*count {
				t.Fatalf("table has %d slots for %d entries: it never grew", len(table.slots), count)
			}
			if occupied := occupiedMerkleUpdateSlots(table.slots); occupied != count {
				t.Fatalf("%d slots are occupied by %d entries", occupied, count)
			}

			for i, key := range keys {
				if table.add(key, -1) {
					t.Fatalf("add recorded key %d again after the table grew", i)
				}
				if got, ok := table.lookup(key); !ok || got != i {
					t.Fatalf("key %d = %d, %v; want its first value", i, got, ok)
				}
			}
		})
	}
}

// store finds the free slot with the probe that looked for the key. The slot
// is only valid while the table keeps its size: a store that crosses the load
// limit must leave the placing to grow, and one that does not must not grow.
func TestMerkleUpdateTablesStoreAcrossGrowth(t *testing.T) {
	for _, colliding := range []bool{false, true} {
		t.Run(fmt.Sprintf("colliding=%v", colliding), func(t *testing.T) {
			if colliding {
				useIdentityTableSeed(t)
			}

			const count = 300

			hashes := merkleUpdateTableTestHashes(t, count, colliding)

			hashTable := newMerkleUpdateHashTable[int](1)
			visitTable := newMerkleUpdateVisitTable[int](1)
			for i, hash := range hashes {
				slotsBefore := len(hashTable.slots)
				hashTable.store(hash, i)
				visitTable.store(merkleUpdateVisitKey{hash: hash, merkleDepth: i & 3}, i)

				// The table doubles exactly when the new entry takes it past
				// half load, the limit every sizing hint is computed for.
				wantSlots := slotsBefore
				if (i+1)*2 > slotsBefore {
					wantSlots = 2 * slotsBefore
				}
				if len(hashTable.slots) != wantSlots || len(visitTable.slots) != wantSlots {
					t.Fatalf("after %d entries the tables have %d and %d slots, want %d",
						i+1, len(hashTable.slots), len(visitTable.slots), wantSlots)
				}

				for j := 0; j <= i; j += 1 + i/16 {
					if got, ok := hashTable.lookup(hashes[j]); !ok || got != j {
						t.Fatalf("hash table lost entry %d after %d stores: %d, %v", j, i+1, got, ok)
					}
					key := merkleUpdateVisitKey{hash: hashes[j], merkleDepth: j & 3}
					if got, ok := visitTable.lookup(key); !ok || got != j {
						t.Fatalf("visit table lost entry %d after %d stores: %d, %v", j, i+1, got, ok)
					}
				}
			}

			for i, hash := range hashes {
				hashTable.store(hash, i+count)
				visitTable.store(merkleUpdateVisitKey{hash: hash, merkleDepth: i & 3}, i+count)
			}

			if len(hashTable.entries) != count || len(visitTable.entries) != count {
				t.Fatalf("a repeated store appended: %d and %d entries, want %d",
					len(hashTable.entries), len(visitTable.entries), count)
			}
			if occupied := occupiedMerkleUpdateSlots(hashTable.slots); occupied != count {
				t.Fatalf("%d hash table slots are occupied by %d entries", occupied, count)
			}
			if occupied := occupiedMerkleUpdateSlots(visitTable.slots); occupied != count {
				t.Fatalf("%d visit table slots are occupied by %d entries", occupied, count)
			}

			for i, hash := range hashes {
				if got, ok := hashTable.lookup(hash); !ok || got != i+count {
					t.Fatalf("hash table entry %d = %d, %v; want the stored update", i, got, ok)
				}
				if hashTable.entries[i].hash != hash {
					t.Fatalf("hash table entry %d left its insertion position", i)
				}
				key := merkleUpdateVisitKey{hash: hash, merkleDepth: i & 3}
				if got, ok := visitTable.lookup(key); !ok || got != i+count {
					t.Fatalf("visit table entry %d = %d, %v; want the stored update", i, got, ok)
				}
				if _, ok := visitTable.lookup(merkleUpdateVisitKey{hash: hash, merkleDepth: (i + 1) & 3}); ok {
					t.Fatalf("visit table matched entry %d at another depth", i)
				}
			}
		})
	}
}

func TestValidateMerkleUpdateDescendsDistinctEqualHashPointers(t *testing.T) {
	leaf := BeginCell().MustStoreUInt(0xA5, 8).EndCell()
	branch := BeginCell().MustStoreRef(leaf).EndCell()
	good := testLazyLoaderForCells(leaf)
	badCalls := 0
	bad := func(Hash) (*Cell, error) {
		badCalls++
		return nil, errors.New("second equal-hash branch is unavailable")
	}
	first := cellWithLazyRefsFromCell(branch, good.LoadCell)
	second := cellWithLazyRefsFromCell(branch, bad)
	if first == second || first.HashKey() != second.HashKey() {
		t.Fatal("test requires distinct equal-hash branch pointers")
	}

	body := BeginCell().MustStoreRef(first).MustStoreRef(second).EndCell()
	update := mustMerkleUpdateCell(t, body, body)
	if err := ValidateMerkleUpdate(update); err == nil {
		t.Fatal("validation skipped the second equal-hash pointer's failing descendant")
	}
	if badCalls == 0 {
		t.Fatal("the second equal-hash pointer was not descended")
	}
}

func TestMerkleUpdateApplyArenaOutputSurvivesLaterApplies(t *testing.T) {
	tc := newMerkleUpdateLargeDictCase(t, 512, 20, 2026082501)
	first, err := ApplyMerkleUpdate(tc.from, tc.update)
	if err != nil {
		t.Fatal(err)
	}
	wantHash := first.HashKey()
	wantBOC := append([]byte(nil), first.ToBOC()...)

	for range 32 {
		if _, err = ApplyMerkleUpdate(tc.from, tc.update); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()

	if first.HashKey() != wantHash {
		t.Fatal("an arena-backed output changed after later Apply calls")
	}
	if got := first.ToBOC(); !bytes.Equal(got, wantBOC) {
		t.Fatal("an arena-backed output BOC changed after later Apply calls")
	}
}
