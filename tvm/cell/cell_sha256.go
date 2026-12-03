package cell

// maxCellHashPreimage is the longest cell representation that is hashed:
// two descriptor bytes, a full 128-byte data payload, and the depths and
// hashes of four refs. Higher-level hashes replace the data with a 32-byte
// hash, and pruned branches carry no refs, so their preimages are shorter.
const maxCellHashPreimage = 2 + maxCellDataBytes + 4*depthSize + 4*hashSize

// cellHashBuf is scratch space for one cell hash preimage. Its size,
// cellHashBufSize, is set per platform: it also fits the SHA-256 padding where
// hashing pads the preimage in place. The buffer content after the preimage is
// garbage once a hash is computed. Nothing reads bytes past the preimage being
// assembled, which lets loop callers reuse one buffer without re-zeroing it per
// cell.
type cellHashBuf [cellHashBufSize]byte

// sha256PaddedSize is how many bytes of the buffer a one-shot hash of an
// n-byte message occupies once padded to whole 64-byte blocks.
func sha256PaddedSize(n int) int {
	return (n + 9 + 63) &^ 63
}
