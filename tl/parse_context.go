package tl

import "errors"

// MaxParseDepth bounds nested TL objects and vector containers. Manual parsers
// that decode nested TL must implement ContextParseableTL to retain this bound.
const MaxParseDepth = 64

var ErrParseDepth = errors.New("TL nesting depth exceeds limit")

// ParseContext carries nesting depth and byte ownership through one decode.
// Pass it by value to each child. Its zero value uses Parse's copying behavior.
type ParseContext struct {
	NoCopy bool
	depth  uint8
	owned  bool
}

// ContextParseableTL lets a manual decoder keep the caller's depth and ownership
// when it dispatches nested TL objects through the supplied context.
type ContextParseableTL interface {
	ParseWithContext(data []byte, context ParseContext) ([]byte, error)
}

// Own returns immutable bytes a manual parser may retain. It checks the child
// depth before copying and reuses bytes already owned by a containing decoder.
func (c ParseContext) Own(data []byte) ([]byte, error) {
	if c.depth >= MaxParseDepth {
		return nil, ErrParseDepth
	}
	if c.owned {
		return data[:len(data):len(data)], nil
	}
	return append([]byte(nil), data...), nil
}

// ParseOwned parses input whose owner promises to keep it immutable and alive.
// The ownership applies only to this call and its nested decoders.
func (c ParseContext) ParseOwned(v Serializable, data []byte, boxed bool) ([]byte, error) {
	c.NoCopy, c.owned = true, true
	return c.Parse(v, data, boxed)
}
