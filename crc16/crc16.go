package crc16

const (
	poly    uint16 = 0x1021 // CRC-16-CCITT
	initCRC uint16 = 0x0000 // XMODEM init
	xorOut  uint16 = 0x0000
)

// table[k][i] is the CRC of byte i followed by k zero bytes.
var table [8][256]uint16

func init() {
	for i := 0; i < 256; i++ {
		var c = uint16(i) << 8
		for j := 0; j < 8; j++ {
			if (c & 0x8000) != 0 {
				c = (c << 1) ^ poly
			} else {
				c <<= 1
			}
		}
		table[0][i] = c
	}
	for k := 1; k < len(table); k++ {
		for i, c := range table[k-1] {
			table[k][i] = c<<8 ^ table[0][c>>8]
		}
	}
}

func ChecksumXMODEM(data []byte) uint16 {
	c := initCRC
	// Slicing by eight removes the serial dependency between successive
	// bytes. A standard TON address has four complete groups and a tail.
	for len(data) >= 8 {
		c = table[7][byte(c>>8)^data[0]] ^ table[6][byte(c)^data[1]] ^
			table[5][data[2]] ^ table[4][data[3]] ^ table[3][data[4]] ^
			table[2][data[5]] ^ table[1][data[6]] ^ table[0][data[7]]
		data = data[8:]
	}
	for _, b := range data {
		idx := byte((c >> 8) ^ uint16(b))
		c = (c << 8) ^ table[0][idx]
	}
	return c ^ xorOut
}
