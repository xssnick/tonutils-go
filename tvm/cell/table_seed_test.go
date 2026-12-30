package cell

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"
)

// setTableSeed swaps the process seed for one sequential test. Tables filled
// under another seed must not outlive the swap; everything the package pools is
// emptied before reuse, so only the test's own values are in question.
func setTableSeed(t *testing.T, seed tableSeedWords) {
	t.Helper()

	previous := tableSeed
	tableSeed = seed
	t.Cleanup(func() { tableSeed = previous })
}

// useIdentityTableSeed makes TableFingerprint the four leading bytes of the
// hash, and wholeHashFingerprint the XOR of the four leading bytes of each of
// its words, so a test can lay out fingerprint collisions by hand. It is the
// seed the tables effectively ran with before they were keyed.
func useIdentityTableSeed(t *testing.T) {
	t.Helper()

	setTableSeed(t, tableSeedWords{xor: 0, mul: 1, mul2: 1})
}

func TestTableSeedIsDrawnPerProcess(t *testing.T) {
	if tableSeed.mul&1 == 0 {
		t.Fatalf("multiplier %#x is even", tableSeed.mul)
	}
	if tableSeed.mul2&1 == 0 {
		t.Fatalf("second multiplier %#x is even", tableSeed.mul2)
	}
	if tableSeed == (tableSeedWords{xor: 0, mul: 1, mul2: 1}) {
		t.Fatal("the process runs on the identity seed")
	}
	if first, second := newTableSeed(), newTableSeed(); first == second {
		t.Fatalf("two draws returned the same seed %#v", first)
	}
}

func TestIdentityTableSeedReadsLeadingBytes(t *testing.T) {
	useIdentityTableSeed(t)

	hash := Hash{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99}
	if got := TableFingerprint(hash); got != 0x44332211 {
		t.Fatalf("TableFingerprint = %#x, want 0x44332211", got)
	}
	if got := bocHashFingerprint(hash[:]); got != 0x44332211 {
		t.Fatalf("bocHashFingerprint = %#x, want 0x44332211", got)
	}
	if got := tableHash(binary.LittleEndian.Uint64(hash[:8])); got != 0x8877665544332211 {
		t.Fatalf("tableHash = %#x, want 0x8877665544332211", got)
	}
	if got := wholeHashFingerprint(hash); got != 0x44332211^0x99 {
		t.Fatalf("wholeHashFingerprint = %#x, want %#x", got, 0x44332211^0x99)
	}
}

// Every table takes its slot from the same mix, whichever form of the hash it
// holds. The read set probes with the cell's own bytes and inserts with a Hash,
// and the BoC index is handed a slice; forms that disagreed would file one cell
// under two positions.
func TestTableFingerprintFormsAgree(t *testing.T) {
	rnd := rand.New(rand.NewSource(2026121906))
	for range 1024 {
		var hash Hash
		rnd.Read(hash[:])

		want := TableFingerprint(hash)
		if got := bocHashFingerprint(hash[:]); got != want {
			t.Fatalf("bocHashFingerprint(%x) = %#x, TableFingerprint = %#x", hash[:8], got, want)
		}

		c := &Cell{hash0: hash}
		rs := NewReadSet(c)
		rs.Record(c)
		rs.Record(c)
		if rs.Size() != 1 {
			t.Fatalf("read set holds %d entries for one cell recorded twice", rs.Size())
		}
		if got, ok := rs.Contains(hash); !ok || got != c {
			t.Fatalf("read set lost the cell it recorded under %x", hash[:8])
		}
	}
}

// groundHashFamilies are key sets whoever writes the cells can produce for
// next to nothing, each one a disaster for a slot position read from the hash:
//
//   - shared lead: every byte the unkeyed fingerprints read is equal, which
//     costs a 2^40 grind per cell and put the whole set on one home slot;
//   - window: only the five bits that pick an eighth of the final table are
//     fixed, 32 hashes per cell, and linear probing then chains the whole set
//     into one run anyway — the cheap form of the same attack;
//   - top bytes: the keys differ only in the top of the word the mix reads,
//     which a truncated multiply would never carry down to the slot bits;
//   - counter: consecutive words, which an additive or xor-only key would
//     leave side by side.
func groundHashFamilies(count int) map[string][]Hash {
	rnd := rand.New(rand.NewSource(2026121901))
	families := map[string][]Hash{}

	shared := make([]Hash, count)
	for i := range shared {
		rnd.Read(shared[i][:])
		copy(shared[i][:5], []byte{0xA0, 0xB1, 0xC2, 0xD3, 0xE4})
		binary.LittleEndian.PutUint32(shared[i][24:], uint32(i))
	}
	families["shared lead"] = shared

	window := make([]Hash, count)
	for i := range window {
		rnd.Read(window[i][:])
		for _, off := range []int{0, 1} {
			fingerprint := binary.LittleEndian.Uint32(window[i][off:])
			binary.LittleEndian.PutUint32(window[i][off:], fingerprint&^(0x1f<<12))
		}
		window[i][0] &^= readSetShards - 1
		binary.LittleEndian.PutUint32(window[i][24:], uint32(i))
	}
	families["window"] = window

	top := make([]Hash, count)
	for i := range top {
		top[i] = Hash{0x10, 0x32, 0x54, 0x76, 0x98}
		top[i][5] = byte(i >> 16)
		top[i][6] = byte(i)
		top[i][7] = byte(i >> 8)
	}
	families["top bytes"] = top

	counter := make([]Hash, count)
	for i := range counter {
		binary.LittleEndian.PutUint64(counter[i][:8], uint64(i)<<3)
	}
	families["counter"] = counter

	return families
}

func longestOccupiedRun(slots int, occupied func(int) bool) int {
	longest, run := 0, 0
	// Twice around, so a run that wraps the end of the table is seen whole.
	for i := 0; i < 2*slots; i++ {
		if !occupied(i % slots) {
			run = 0
			continue
		}
		run++
		if run > longest {
			longest = run
		}
		if run >= slots {
			break
		}
	}
	return longest
}

// A set of cells ground against the hash bytes must not chain into one probe
// run: that run is what every insert and every lookup of the set walks, so its
// length is the cost. With the slot position read from the hash each of these
// families left a run of the whole population; keyed, the longest run is what
// random keys leave, a few dozen slots at these load factors.
func TestTablesResistGroundHashes(t *testing.T) {
	const (
		count = 40000
		// Random keys at the densest load here (3/4) leave a longest run
		// around three hundred; a ground set leaves at least count/8.
		maxRun = 1024
	)

	for name, hashes := range groundHashFamilies(count) {
		cells := make([]*Cell, len(hashes))
		for i := range cells {
			cells[i] = &Cell{hash0: hashes[i]}
		}

		tables := map[string]func() int{
			"readSetShard": func() int {
				rs := NewReadSet(cells[0])
				for _, c := range cells {
					rs.Record(c)
				}
				if rs.Size() != count {
					t.Fatalf("%s: read set recorded %d of %d", name, rs.Size(), count)
				}
				longest := 0
				for i := range rs.shards {
					table := rs.shards[i].table.Load()
					if table == nil {
						continue
					}
					run := longestOccupiedRun(len(table.slots), func(pos int) bool {
						return table.slots[pos].Load() != 0
					})
					longest = max(longest, run)
				}
				return longest
			},
			"storageSeenSet": func() int {
				var set storageSeenSet
				for i, c := range cells {
					var stat StorageStat
					if err := set.walk(c, &stat, nil); err != nil || stat.Cells != 1 {
						t.Fatalf("%s: storage set dropped entry %d", name, i)
					}
				}
				return longestOccupiedRun(len(set.slots), func(pos int) bool { return set.slots[pos] != nil })
			},
			"proofBuildTable": func() int {
				var table proofBuildTable
				for i, c := range cells {
					table.store(hashes[i], 0, c, nil)
				}
				return longestOccupiedRun(len(table.slots), func(pos int) bool { return table.slots[pos] != 0 })
			},
			"merkleUpdateHashTable": func() int {
				table := newMerkleUpdateHashTable[int](16)
				for i := range hashes {
					if _, added := table.index(hashes[i], i); !added {
						t.Fatalf("%s: update table dropped entry %d", name, i)
					}
				}
				return longestOccupiedRun(len(table.slots), func(pos int) bool { return table.slots[pos] != 0 })
			},
			"merkleProofCombineCellTable": func() int {
				var table merkleProofCombineCellTable
				for i := range hashes {
					table.getOrInsert(hashes[i])
				}
				buckets := table.currentBuckets()
				return longestOccupiedRun(len(buckets), func(pos int) bool { return buckets[pos].used })
			},
			"bocHashIndex": func() int {
				var index bocHashIndex
				for i := range hashes {
					index.set(bocHashFingerprint(hashes[i][:]), uint32(i))
				}
				return longestOccupiedRun(len(index.entries), func(pos int) bool { return uint32(index.entries[pos]) != 0 })
			},
			"largeBOCHashIndex": func() int {
				s := &largeBOCSerializer{cellIndex: newLargeBOCHashIndex(0)}
				for i := range hashes {
					s.cellList = append(s.cellList, largeBOCItem{hash: hashes[i]})
					s.cellIndex.set(largeBOCHashFingerprint(hashes[i]), uint32(i), s)
				}
				return longestOccupiedRun(len(s.cellIndex.indexes), func(pos int) bool { return s.cellIndex.indexes[pos] != 0 })
			},
		}
		for table, fill := range tables {
			if run := fill(); run > maxRun {
				// The seed is what a failure depends on; setTableSeed replays it.
				t.Errorf("%s keys chain %d of %d entries into one probe run of %s under seed %#v",
					name, run, count, table, tableSeed)
			}
		}
	}
}

// longestProbeRun returns the longest occupied run a linear-probed table of
// len(homes) slots is left with after it takes one entry per word, each at the
// home slot the low bits of the word select. Which slots end up occupied does
// not depend on the insertion order, so the run is counted from the home slots
// alone; homes is scratch.
func longestProbeRun(words []uint64, homes []uint32) int {
	clear(homes)
	mask := uint64(len(homes) - 1)
	for _, word := range words {
		homes[word&mask]++
	}

	// One time around the table shows it as it is only when it starts with as
	// many entries looking for a slot as the probing carries past the end, so
	// the pass repeats, starting from none, until the two agree.
	waiting := 0
	for {
		wrapped := waiting

		// lead is the run the pass starts inside, which a run reaching the end
		// of the table continues into.
		run, longest, lead := 0, 0, -1
		for _, arriving := range homes {
			waiting += int(arriving)
			if waiting == 0 {
				if lead < 0 {
					lead = run
				}
				run = 0
				continue
			}

			waiting--
			run++
			longest = max(longest, run)
		}

		if waiting != wrapped {
			continue
		}
		if lead < 0 {
			return len(homes)
		}

		return max(longest, run+lead)
	}
}

// An aligned block of words is the cheapest structured key set there is, and
// the one a single keyed multiply handles worst: the home slots form an
// arithmetic progression modulo the table size, which a fixed share of seeds
// folds into a few long runs. The process seed is one draw and says little
// about that share, so the property is checked here over a fixed stream of
// seeds, the same on every run. With the second multiply taken out of
// tableHash nine of these seeds fail, the worst with a run of 1756 slots.
func TestTableHashSpreadsAlignedBlocksUnderEverySeed(t *testing.T) {
	const (
		count = 40000
		seeds = 192
		// Over 20000 seeds random keys leave a longest run of at most 39 slots
		// at the lower of the two loads below and 136 at the higher.
		maxRun = 256
	)

	previous := tableSeed
	t.Cleanup(func() { tableSeed = previous })

	rnd := rand.New(rand.NewSource(2026122002))
	words := make([]uint64, count)
	// 65536 slots is the densest a table of this population gets (0.61, the BoC
	// indexes and the proof combine table), 131072 the half-load tables.
	tables := [][]uint32{make([]uint32, 65536), make([]uint32, 131072)}

	longest, failed := 0, 0
	for range seeds {
		tableSeed = tableSeedWords{xor: rnd.Uint64(), mul: rnd.Uint64() | 1, mul2: rnd.Uint64() | 1}

		seedFailed := false
		for _, shift := range []uint{0, 3, 17, 32, 48} {
			for i := range words {
				words[i] = tableHash(uint64(i) << shift)
			}

			for _, homes := range tables {
				run := longestProbeRun(words, homes)
				longest = max(longest, run)
				if run > maxRun {
					seedFailed = true
					t.Errorf("words i<<%d chain %d of %d entries into one probe run of %d slots under seed %#v",
						shift, run, count, len(homes), tableSeed)
				}
			}
		}
		if seedFailed {
			failed++
		}
	}

	t.Logf("longest run over %d seeds: %d slots, %d seeds over the limit", seeds, longest, failed)
}

// merkleUpdateHashTableRun fills the table that files the hashes of pruned
// source branches as they come off the wire and returns its longest probe run.
func merkleUpdateHashTableRun(t *testing.T, hashes []Hash) int {
	t.Helper()

	table := newMerkleUpdateHashTable[int](16)
	for i := range hashes {
		if _, added := table.index(hashes[i], i); !added {
			t.Fatalf("table dropped entry %d", i)
		}
	}

	return longestOccupiedRun(len(table.slots), func(pos int) bool { return table.slots[pos] != 0 })
}

// The author of a MERKLE_UPDATE writes the hashes of its pruned branches out in
// full, so the keys of one update can agree in any bytes and differ in the rest.
// Whichever word tells them apart has to reach the slot position: one that does
// not puts every key on one home slot under every seed.
func TestMerkleUpdateHashTableResistsChosenHashes(t *testing.T) {
	const (
		count = 40000
		// This population leaves the table at a third load, where random keys
		// keep the longest run under 40 slots.
		maxRun = 128
	)

	rnd := rand.New(rand.NewSource(2026122003))
	var base Hash
	rnd.Read(base[:])

	families := map[string][]Hash{}
	for word := range len(base) / 8 {
		if word > 0 {
			leading := make([]Hash, count)
			for i := range leading {
				rnd.Read(leading[i][:])
				copy(leading[i][:8*word], base[:])
			}
			families[fmt.Sprintf("%d equal leading bytes", 8*word)] = leading
		}

		for _, shift := range []uint{0, 17, 48} {
			block := make([]Hash, count)
			for i := range block {
				block[i] = base
				binary.LittleEndian.PutUint64(block[i][8*word:], uint64(i)<<shift)
			}
			families[fmt.Sprintf("only word %d differs, i<<%d", word, shift)] = block
		}
	}

	for range 4 {
		setTableSeed(t, tableSeedWords{xor: rnd.Uint64(), mul: rnd.Uint64() | 1, mul2: rnd.Uint64() | 1})
		for name, hashes := range families {
			if run := merkleUpdateHashTableRun(t, hashes); run > maxRun {
				t.Fatalf("%s: %d of %d entries chain into one probe run under seed %#v", name, run, count, tableSeed)
			}
		}
	}
}

// Seeds under which the rounds that take the words of a hash in lay an aligned
// block in its last word out as a few long runs: nothing but the closing
// multiply of wholeHashFingerprint is left to break them, and without it these
// leave runs of 2500, 1071 and 4445 slots.
func TestMerkleUpdateHashTableSpreadsAlignedBlocksOfTheLastWord(t *testing.T) {
	const (
		count  = 40000
		maxRun = 128
	)

	for _, tc := range []struct {
		seed  tableSeedWords
		shift uint
	}{
		{seed: tableSeedWords{xor: 0xe4b8c3170aa4c70c, mul: 0x9e949ba4dffffe99, mul2: 0xa34de2cf5efa5065}, shift: 48},
		{seed: tableSeedWords{xor: 0xc6ee0b5e82d482, mul: 0xe0f82fb9fa05c3c3, mul2: 0x33c95c3fa07fcf47}, shift: 0},
		{seed: tableSeedWords{xor: 0x8a72e3b370fc2208, mul: 0xb465dd93e38e38bf, mul2: 0xb0163fe602c0f297}, shift: 48},
	} {
		t.Run(fmt.Sprintf("%x-%x-%x", tc.seed.xor, tc.seed.mul, tc.seed.mul2), func(t *testing.T) {
			setTableSeed(t, tc.seed)

			hashes := make([]Hash, count)
			for i := range hashes {
				binary.LittleEndian.PutUint64(hashes[i][24:], uint64(i)<<tc.shift)
			}
			if run := merkleUpdateHashTableRun(t, hashes); run > maxRun {
				t.Fatalf("words i<<%d chain %d of %d entries into one probe run", tc.shift, run, count)
			}
		})
	}
}

// tableSeedWorkload runs every table of the package over one fixed pair of
// states and returns each thing a node would put on the wire or compare
// against another node's: enumeration order, proofs, both update formats, the
// applied root, the accounting and the serialized bytes.
func tableSeedWorkload(t *testing.T) map[string][]byte {
	t.Helper()

	from, keys := merkleUpdateSourceDict(t, 2048, 2026121902)
	record := func(seed int64, reads, writes, deletes int) (*ReadSet, *Cell) {
		rs := NewReadSet(from)
		dict, err := rs.Root().BeginParse()
		if err != nil {
			t.Fatal(err)
		}
		rebuilt := dict.MustToCell().AsDict(64)
		rnd := rand.New(rand.NewSource(seed))
		for i := 0; i < reads; i++ {
			if _, err = rebuilt.LoadValue(merkleUpdateDictKey(keys[rnd.Intn(len(keys))])); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < writes; i++ {
			key := keys[rnd.Intn(len(keys))]
			if err = rebuilt.Set(merkleUpdateDictKey(key), merkleUpdateDictValue(key^uint64(i+1))); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < deletes; i++ {
			if err = rebuilt.Delete(merkleUpdateDictKey(keys[rnd.Intn(len(keys))])); err != nil {
				t.Fatal(err)
			}
		}
		return rs, rebuilt.AsCell()
	}

	out := map[string][]byte{}
	wire := BOCSerializeOptions{WithCRC32C: true, WithIndex: true, WithCacheBits: true, WithTopHash: true, WithIntHashes: true}
	boc := func(name string, c *Cell, err error) *Cell {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out[name] = c.ToBOCWithOptions(wire)
		return c
	}

	rs, to := record(2026121903, 512, 256, 64)
	for _, hash := range rs.Hashes() {
		out["read order"] = append(out["read order"], hash[:]...)
	}
	for _, c := range rs.Cells() {
		out["cell order"] = append(out["cell order"], c.getHash(_DataCellMaxLevel)...)
	}

	proof, err := rs.Proof()
	boc("proof", proof, err)

	update, err := rs.CreateMerkleUpdate(to)
	boc("update", update, err)
	if err = ValidateMerkleUpdate(update); err != nil {
		t.Fatalf("validate update: %v", err)
	}
	applied, err := ApplyMerkleUpdate(from, update)
	boc("applied", applied, err)
	prepared, err := PrepareMerkleUpdatePlanned(update)
	if err != nil {
		t.Fatalf("prepare update: %v", err)
	}
	preparedApplied, err := prepared.ApplyTo(from)
	boc("prepared applied", preparedApplied, err)

	parallelUpdate, parallelApplied, memo, err := rs.CreateMerkleUpdateAppliedSized(to, 0, 4)
	boc("parallel update", parallelUpdate, err)
	boc("parallel applied", parallelApplied, nil)
	out["parallel memo"] = fmt.Append(nil, memo)

	compact, err := rs.CreateCompactMerkleUpdate(to)
	boc("compact update", compact, err)
	compactApplied, err := ApplyCompactMerkleUpdate(context.Background(), from, compact)
	boc("compact applied", compactApplied, err)

	otherRS, _ := record(2026121904, 384, 0, 0)
	otherProof, err := otherRS.Proof()
	boc("other proof", otherProof, err)
	combined, err := CombineMerkleProof(proof, otherProof)
	boc("combined proof", combined, err)
	combinedFast, err := CombineMerkleProofFast(proof, otherProof)
	boc("combined proof fast", combinedFast, err)

	stat := NewCellStorageStat()
	if err = stat.AddCell(to); err != nil {
		t.Fatal(err)
	}
	if err = stat.AddProof(from, rs); err != nil {
		t.Fatal(err)
	}
	out["storage stat"] = fmt.Append(nil, stat.TotalStat())

	records := testCellRecordsForTree(to)
	var large bytes.Buffer
	loader := &testBatchRecordLoader{records: records}
	if err = ToLargeBOC(&large, []Hash{to.HashKey()}, wire, loader, uint64(len(records)), testLargeBOCLoadBatchSize); err != nil {
		t.Fatal(err)
	}
	out["large boc"] = large.Bytes()

	return out
}

// The seed may move where an entry sits and nothing else. Every node draws its
// own, so a byte that followed the seed would be a byte two nodes disagree on:
// a proof, an update or a BoC that does not match its peer's.
func TestTableSeedChangesNoOutput(t *testing.T) {
	want := tableSeedWorkload(t)
	if len(want["read order"]) == 0 || len(want["update"]) == 0 || len(want["large boc"]) == 0 {
		t.Fatal("workload produced no output")
	}

	for _, seed := range []tableSeedWords{
		{xor: 0, mul: 1, mul2: 1},
		{xor: 0x243f6a8885a308d3, mul: 0x13198a2e03707345, mul2: 0x452821e638d01377},
		{xor: 0xa4093822299f31d0, mul: 0x082efa98ec4e6c89, mul2: 0xbe5466cf34e90c6d},
		newTableSeed(),
	} {
		t.Run(fmt.Sprintf("%x-%x-%x", seed.xor, seed.mul, seed.mul2), func(t *testing.T) {
			setTableSeed(t, seed)

			got := tableSeedWorkload(t)
			if len(got) != len(want) {
				t.Fatalf("workload produced %d outputs, want %d", len(got), len(want))
			}
			for name, bytesWant := range want {
				if !bytes.Equal(got[name], bytesWant) {
					t.Errorf("%s depends on the table seed", name)
				}
			}
		})
	}
}
