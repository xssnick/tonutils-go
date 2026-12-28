package nft

import (
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/xssnick/tonutils-go/tvm/cell"
)

type ContentAny interface {
	ContentCell() (*cell.Cell, error)
}

type ContentOffchain struct {
	URI string
}

type ContentOnchain struct {
	// Deprecated: use GetAttribute("name")
	Name string
	// Deprecated: use GetAttribute("description")
	Description string
	// Deprecated: use GetAttribute("image")
	Image string
	// Deprecated: use GetAttributeBinary("image_data")
	ImageData  []byte
	attributes *cell.Dictionary
}

type ContentSemichain struct {
	ContentOffchain
	ContentOnchain
}

func ContentFromCell(c *cell.Cell) (ContentAny, error) {
	var s cell.Slice
	if err := c.BeginParseInto(&s); err != nil {
		return nil, err
	}
	return ContentFromSlice(&s)
}

func ContentFromSlice(s *cell.Slice) (ContentAny, error) {
	if s.BitsLeft() < 8 {
		if s.RefsNum() == 0 {
			return &ContentOffchain{}, nil
		}
		s = s.MustLoadRef()
	}

	typ, err := s.LoadUInt(8)
	if err != nil {
		return nil, fmt.Errorf("failed to load type: %w", err)
	}
	t := uint8(typ)

	switch t {
	case 0x00:
		dict, err := s.LoadDict(256)
		if err != nil {
			return nil, fmt.Errorf("failed to load dict onchain data: %w", err)
		}

		uri := getOnchainString(dict, "uri")

		on := ContentOnchain{
			Name:        getOnchainString(dict, "name"),
			Description: getOnchainString(dict, "description"),
			Image:       getOnchainString(dict, "image"),
			ImageData:   getOnchainVal(dict, "image_data"),
			attributes:  dict,
		}

		var content ContentAny

		if uri != "" {
			content = &ContentSemichain{
				ContentOffchain: ContentOffchain{
					URI: uri,
				},
				ContentOnchain: on,
			}
		} else {
			content = &on
		}

		return content, nil
	case 0x01:
		str, err := s.LoadStringSnake()
		if err != nil {
			return nil, fmt.Errorf("failed to load snake offchain data: %w", err)
		}

		return &ContentOffchain{
			URI: str,
		}, nil
	default:
		str, err := s.LoadStringSnake()
		if err != nil {
			return nil, fmt.Errorf("failed to load snake offchain data: %w", err)
		}

		return &ContentOffchain{
			URI: string(t) + str,
		}, nil
	}
}

func loadOnchainSnake(dict *cell.Dictionary, key string, data *cell.Slice) error {
	if dict.IsEmpty() {
		return cell.ErrNoSuchKeyInDict
	}

	h := sha256.Sum256([]byte(key))
	var value cell.Slice
	if err := dict.LoadValueByBytesKeyInto(h[:], &value); err != nil {
		return err
	}
	if err := value.LoadRefInto(data); err != nil {
		return err
	}

	typ, err := data.LoadUInt(8)
	if err != nil {
		return err
	}
	if typ == 0x01 { // chunked data
		return errors.ErrUnsupported
	}
	return nil
}

func getOnchainVal(dict *cell.Dictionary, key string) []byte {
	var data cell.Slice
	if err := loadOnchainSnake(dict, key, &data); err != nil {
		return nil
	}

	raw, _ := data.LoadBinarySnake()
	return raw
}

func getOnchainString(dict *cell.Dictionary, key string) string {
	var data cell.Slice
	if err := loadOnchainSnake(dict, key, &data); err != nil {
		return ""
	}

	s, _ := data.LoadStringSnake()
	return s
}

func setOnchainVal(dict *cell.Dictionary, key string, val []byte) error {
	v := cell.BeginCell().MustStoreUInt(0x00, 8)
	if err := v.StoreBinarySnake(val); err != nil {
		return err
	}
	return setOnchainCell(dict, key, v.EndCell())
}

func setOnchainCell(dict *cell.Dictionary, key string, v *cell.Cell) error {
	h := sha256.Sum256([]byte(key))
	return dict.SetBuilderByBytesKey(h[:], cell.BeginCell().MustStoreRef(v))
}

func (c *ContentOffchain) ContentCell() (*cell.Cell, error) {
	return cell.BeginCell().MustStoreUInt(0x01, 8).MustStoreStringSnake(c.URI).EndCell(), nil
}

func (c *ContentSemichain) ContentCell() (*cell.Cell, error) {
	if c.attributes == nil {
		c.attributes = cell.NewDict(256)
	}

	if c.URI != "" && getOnchainVal(c.attributes, "uri") == nil {
		if err := setOnchainVal(c.attributes, "uri", []byte(c.URI)); err != nil {
			return nil, err
		}
	}

	return c.ContentOnchain.ContentCell()
}

func (c *ContentOnchain) SetAttribute(name, value string) error {
	return c.SetAttributeBinary(name, []byte(value))
}

func (c *ContentOnchain) SetAttributeBinary(name string, value []byte) error {
	if c.attributes == nil {
		c.attributes = cell.NewDict(256)
	}

	err := setOnchainVal(c.attributes, name, value)
	if err != nil {
		return fmt.Errorf("failed to set attribute: %w", err)
	}
	return nil
}

func (c *ContentOnchain) SetAttributeCell(key string, cl *cell.Cell) error {
	if c.attributes == nil {
		c.attributes = cell.NewDict(256)
	}

	return setOnchainCell(c.attributes, key, cl)
}

func (c *ContentOnchain) GetAttribute(name string) string {
	return getOnchainString(c.attributes, name)
}

func (c *ContentOnchain) GetAttributeBinary(name string) []byte {
	return getOnchainVal(c.attributes, name)
}

func (c *ContentOnchain) ContentCell() (*cell.Cell, error) {
	if c.attributes == nil {
		c.attributes = cell.NewDict(256)
	}

	if len(c.Image) > 0 {
		err := setOnchainVal(c.attributes, "image", []byte(c.Image))
		if err != nil {
			return nil, fmt.Errorf("failed to store image: %w", err)
		}
	}
	if len(c.ImageData) > 0 {
		err := setOnchainVal(c.attributes, "image_data", c.ImageData)
		if err != nil {
			return nil, fmt.Errorf("failed to store image_data: %w", err)
		}
	}
	if len(c.Name) > 0 {
		err := setOnchainVal(c.attributes, "name", []byte(c.Name))
		if err != nil {
			return nil, fmt.Errorf("failed to store name: %w", err)
		}
	}
	if len(c.Description) > 0 {
		err := setOnchainVal(c.attributes, "description", []byte(c.Description))
		if err != nil {
			return nil, fmt.Errorf("failed to store description: %w", err)
		}
	}

	return cell.BeginCell().MustStoreUInt(0x00, 8).MustStoreDict(c.attributes).EndCell(), nil
}
