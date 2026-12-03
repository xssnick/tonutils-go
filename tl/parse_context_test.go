package tl

import (
	"bytes"
	"errors"
	"testing"
)

type ParseDepthEnvelope struct {
	Value any `tl:"bytes struct boxed"`
}
type ParseDepthLeaf struct {
	Data []byte `tl:"bytes"`
}
type ParseDepthVector struct {
	Children []ParseDepthVector `tl:"vector struct"`
}

func init() {
	Register(ParseDepthEnvelope{}, "test.parseDepth.envelope value:bytes = test.ParseDepthEnvelope")
	Register(ParseDepthLeaf{}, "test.parseDepth.leaf data:bytes = test.ParseDepthLeaf")
	Register(ParseDepthVector{}, "test.parseDepth.vector children:(vector test.parseDepth.vector) = test.ParseDepthVector")
}

func parseDepthWire(t *testing.T, depth int) []byte {
	t.Helper()
	wire, err := Serialize(ParseDepthLeaf{Data: []byte{1, 2, 3}}, true)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < depth; i++ {
		wire, err = Serialize(ParseDepthEnvelope{Value: Raw(wire)}, true)
		if err != nil {
			t.Fatal(err)
		}
	}
	return wire
}

func TestParseContextBoundsNestedObjectsAndRestoresAfterError(t *testing.T) {
	good := parseDepthWire(t, MaxParseDepth-1)
	bad := parseDepthWire(t, MaxParseDepth)
	for _, noCopy := range []bool{false, true} {
		context := ParseContext{NoCopy: noCopy}
		var value any
		if _, err := context.Parse(&value, good, true); err != nil {
			t.Fatal("valid nesting", err)
		}
		if _, err := context.Parse(&value, bad, true); !errors.Is(err, ErrParseDepth) {
			t.Fatalf("deep nesting: %v", err)
		}
		wire := parseDepthWire(t, 0)
		if _, err := context.Parse(&value, wire, true); err != nil {
			t.Fatal("context did not recover", err)
		}
		clear(wire)
		got := value.(ParseDepthLeaf).Data
		if noCopy && !bytes.Equal(got, []byte{0, 0, 0}) {
			t.Fatal("ParseNoCopy stopped borrowing")
		}
		if !noCopy && !bytes.Equal(got, []byte{1, 2, 3}) {
			t.Fatal("Parse leaked borrowed data")
		}
	}
}

func TestParseContextBoundsRecursiveVectors(t *testing.T) {
	root := ParseDepthVector{}
	for i := 0; i < MaxParseDepth; i++ {
		root = ParseDepthVector{Children: []ParseDepthVector{root}}
	}
	wire, err := Serialize(root, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, parse := range []func(Serializable, []byte, bool) ([]byte, error){Parse, ParseNoCopy} {
		var value ParseDepthVector
		if _, err := parse(&value, wire, true); !errors.Is(err, ErrParseDepth) {
			t.Fatalf("recursive vector depth: %v", err)
		}
	}
}
