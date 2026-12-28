package nft

import (
	"bytes"
	"crypto/sha256"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestContentOnchainAttributes(t *testing.T) {
	var on ContentOnchain
	if on.GetAttribute("name") != "" || on.GetAttributeBinary("image_data") != nil {
		t.Fatal("zero-value content should have no attributes")
	}

	key := sha256.Sum256([]byte("image_data"))
	for _, size := range []int{0, 1, 126, 127, 253, 254, 1024} {
		want := bytes.Repeat([]byte{0xff}, size)
		if err := on.SetAttributeBinary("image_data", want); err != nil {
			t.Fatal(err)
		}
		root, err := on.ContentCell()
		if err != nil {
			t.Fatal(err)
		}

		// Read the wire layout independently of the attribute getters.
		s := root.MustBeginParse()
		if s.MustLoadUInt(8) != 0 {
			t.Fatal("expected onchain content")
		}
		value, err := s.MustLoadDict(256).LoadValue(cell.BeginCell().MustStoreSlice(key[:], 256).EndCell())
		if err != nil {
			t.Fatal(err)
		}
		ref := value.MustLoadRef()
		if ref.MustLoadUInt(8) != 0 || !bytes.Equal(ref.MustLoadBinarySnake(), want) {
			t.Fatalf("incorrect wire data at size %d", size)
		}

		got := on.GetAttributeBinary("image_data")
		if !bytes.Equal(got, want) || on.GetAttribute("image_data") != string(want) {
			t.Fatalf("incorrect attribute at size %d", size)
		}
		if len(got) != 0 {
			got[0] = 0
			if !bytes.Equal(on.GetAttributeBinary("image_data"), want) {
				t.Fatal("binary attribute aliases the stored value")
			}
		}
	}
}

func TestContentFromCell(t *testing.T) {
	on := ContentSemichain{
		ContentOnchain: ContentOnchain{
			Name:        "Super",
			Description: "Puper",
			Image:       "/img.png",
			ImageData:   []byte{0xAA, 0xBB, 0xCC},
		},
		ContentOffchain: ContentOffchain{
			URI: "https://tonutils.com/22.json",
		},
	}
	err := on.SetAttribute("agility", "100500")
	if err != nil {
		t.Fatal(err)
	}

	c, err := on.ContentCell()
	if err != nil {
		t.Fatal(err)
	}

	content, err := ContentFromCell(c)
	if err != nil {
		t.Fatal(err)
	}

	on2 := content.(*ContentSemichain)
	if on2.URI != on.URI {
		t.Fatal("URI not eq:", on2.URI)
	}
	if on2.Image != on.Image {
		t.Fatal("Image not eq:", on2.Image)
	}
	if on2.Description != on.Description {
		t.Fatal("Description not eq:", on2.Description)
	}
	if on2.Name != on.Name {
		t.Fatal("Name not eq:", on2.Name)
	}
	if !bytes.Equal(on2.ImageData, on.ImageData) {
		t.Fatal("ImageData not eq:", on2.ImageData)
	}
	if on2.GetAttribute("agility") != "100500" {
		t.Fatal("Attr not eq:", on2.GetAttribute("agility"))
	}
}

func TestContentFromCell_Offchain(t *testing.T) {
	off := ContentOffchain{
		URI: "https://tonutils.com/22.json",
	}

	c, err := off.ContentCell()
	if err != nil {
		t.Fatal(err)
	}

	content, err := ContentFromCell(c)
	if err != nil {
		t.Fatal(err)
	}

	off2 := content.(*ContentOffchain)
	if off2.URI != off.URI {
		t.Fatal("URI not eq:", off2.URI)
	}
}
