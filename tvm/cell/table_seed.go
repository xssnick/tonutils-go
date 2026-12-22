package cell

import (
	"crypto/rand"
	"encoding/binary"
	"math/bits"
)

// tableSeed keys the slot position of every open-addressed table keyed by a
// cell hash. A cell hash is picked by whoever writes the cell — a contract's
// storage, a message body, a block candidate — so a position read straight from
// its bytes is theirs to pick too. Linear probing makes that cheap to abuse: the
// home slots only have to fall into a window narrower than the population, four
// or five fixed bits per cell, and every insert and lookup then scans the whole
// run. Measured on real cells ground with 13 fixed bits each, 65536 of them (one
// account at the state size limit, 8 s of grinding on a laptop) took 5 s to
// serialize instead of 7 ms, 3.2 s to record in a ReadSet instead of 12 ms and
// 13 s to apply as a Merkle update instead of 10 ms.
//
// The seed is drawn once per process and never leaves it. Nothing may persist a
// fingerprint, send one, or derive an order from slot positions: every table
// built on it keeps its entries in insertion order beside the slots and compares
// full hashes, so the seed moves where an entry is found and never which entry
// or in which order. It is initialized as a package variable, not in init, so
// that the dependency order puts it ahead of any package-level value that fills
// a table.
var tableSeed = newTableSeed()

type tableSeedWords struct {
	xor  uint64
	mul  uint64
	mul2 uint64
}

func newTableSeed() tableSeedWords {
	var raw [24]byte
	// crypto/rand never returns an error: it aborts the process when the
	// system cannot supply entropy.
	rand.Read(raw[:])

	return tableSeedWords{
		xor: binary.LittleEndian.Uint64(raw[:8]),
		// Odd, so the low half of each product alone is already a bijection of
		// its input and a zero multiplier cannot collapse every key to one slot.
		mul:  binary.LittleEndian.Uint64(raw[8:16]) | 1,
		mul2: binary.LittleEndian.Uint64(raw[16:]) | 1,
	}
}

// tableHash mixes one word of a cell hash with the process seed: two 128-bit
// multiplies by secret odd constants, each folded. A truncated product would
// not do, because a difference confined to the top bits of the word never
// reaches the low bits of a 64-bit product; the fold is what carries it down.
//
// One folded multiply keeps most pairs of chosen words apart, though not a word
// and its complement, and says nothing about words that land next to each other,
// and linear probing pays for those just the same. An aligned block of words
// (i<<s for consecutive i) takes home slots in an arithmetic progression modulo
// the table size, and a fixed share of seeds lays that progression out as a few
// long runs: with 40000 such keys in 131072 slots, 0.35% to 0.9% of seeds leave
// a run of 128 slots or more and 0.02% to 0.06% one of more than 1024, where
// random keys stay under 40. The second multiply breaks the progression. That
// is a measurement and not a proof: over 200000 draws of a seed and such a
// family, at that load and at twice it, the longest runs are 41 and 157 slots,
// in line with the 39 and 136 that 40000 draws of random keys leave. The mix
// is not a pseudorandom function.
//
// The mix reads one word, which is enough for a hash the node computes: that is
// SHA-256 output, and a second cell sharing all 64 bits costs 2^64 hashes to
// find. Keys that are picked freely can agree in the whole word, share a home
// slot under every seed then, and need wholeHashFingerprint.
func tableHash(word uint64) uint64 {
	hi, lo := bits.Mul64(word^tableSeed.xor, tableSeed.mul)
	hi, lo = bits.Mul64(hi^lo, tableSeed.mul2)
	return hi ^ lo
}

// TableFingerprint is the fingerprint an in-memory open-addressed table keyed
// by cell hash takes its slot position from. It is keyed with a seed drawn at
// process start, so it differs between processes: it must not be persisted,
// sent, or used to order anything, and equality of fingerprints never stands in
// for equality of hashes.
//
// It reads the leading eight bytes only. A table whose keys somebody else picks
// freely takes wholeHashFingerprint instead.
func TableFingerprint(hash Hash) uint32 {
	return uint32(tableHash(binary.LittleEndian.Uint64(hash[:8])))
}

// wholeHashFingerprint is TableFingerprint for keys somebody else picks. The
// hashes a pruned branch answers with below its own level are read from its
// data, so whoever writes the source side of a MERKLE_UPDATE chooses all 32
// bytes of them without grinding anything, and they are filed before the update
// is compared with a state the node knows. Keys that differed only in bytes
// left out here would all share one home slot.
//
// Every word goes through the keyed multiply of its own round and at least one
// more, for the reason tableHash takes two.
func wholeHashFingerprint(hash Hash) uint32 {
	mixed := tableSeed.xor
	for off := 0; off < len(hash); off += 8 {
		hi, lo := bits.Mul64(mixed^binary.LittleEndian.Uint64(hash[off:]), tableSeed.mul)
		mixed = hi ^ lo
	}
	hi, lo := bits.Mul64(mixed, tableSeed.mul2)

	return uint32(hi ^ lo)
}
