package cell

import (
	"bytes"
	"errors"
	"testing"
)

func TestDictionaryRawLookupLongSameLabel(t *testing.T) {
	// A raw byte key may exceed one cell. The first fork also leaves the
	// repeated-bit leaf label at a non-byte-aligned position in the key.
	const suffix = 4096
	for _, bit := range []uint64{0, 1} {
		leaf := BeginCell().MustStoreUInt(3, 2).MustStoreUInt(bit, 1).
			MustStoreUInt(suffix, dictLabelSizeBits(suffix)).MustStoreUInt(42, 8).EndCell()
		root := BeginCell().MustStoreUInt(0, 2).MustStoreRef(leaf).MustStoreRef(leaf).EndCell()
		d := root.AsDict(1 + suffix)
		key := bytes.Repeat([]byte{byte(bit * 255)}, (1+suffix+7)/8)

		var value Slice
		if err := d.LoadValueByBytesKeyInto(key, &value); err != nil {
			t.Fatal(err)
		}
		if got := value.MustLoadUInt(8); got != 42 {
			t.Fatalf("value = %d, want 42", got)
		}
		key[len(key)-1] ^= 0x80
		if err := d.LoadValueByBytesKeyInto(key, &value); !errors.Is(err, ErrNoSuchKeyInDict) {
			t.Fatalf("differing final bit returned %v", err)
		}
	}
}

func TestDictionaryUintLookupOverflowOnEmptyRoot(t *testing.T) {
	const width = 17
	aug, err := NewAugDict(width, borrowedIntoBenchmarkAugmentation{})
	if err != nil {
		t.Fatal(err)
	}
	var value Slice
	if err := aug.LoadValueByUintKeyInto(1<<width, &value); err != ErrTooBigValue {
		t.Fatalf("augmented overflow = %v, want %v", err, ErrTooBigValue)
	}
	defer func() {
		if got := recover(); got != ErrTooBigValue {
			t.Fatalf("plain overflow panic = %v, want %v", got, ErrTooBigValue)
		}
	}()
	_ = NewDict(width).LoadValueByUintKeyInto(1<<width, &value)
}
