package adnl

import (
	"bytes"
	"errors"
	"testing"

	"github.com/xssnick/tonutils-go/tl"
)

func nestedTransportPayload(t testing.TB, depth int) []byte {
	t.Helper()
	payload, err := tl.Serialize(MessageNop{}, true)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < depth; i++ {
		payload, err = tl.Serialize(MessageCustom{Data: tl.Raw(payload)}, true)
		if err != nil {
			t.Fatal(err)
		}
	}
	return payload
}

type nestedTransportCase struct {
	name string
	data any
}

func TestMessageRejectsExcessiveNestedTransportDepth(t *testing.T) {
	payload := nestedTransportPayload(t, 1024)
	for _, test := range []nestedTransportCase{
		{"custom", MessageCustom{Data: tl.Raw(payload)}},
		{"query", MessageQuery{ID: make([]byte, 32), Data: tl.Raw(payload)}},
		{"answer", MessageAnswer{ID: make([]byte, 32), Data: tl.Raw(payload)}},
		{"after prefix", MessageCustom{Data: []tl.Serializable{MessagePing{Value: 1}, tl.Raw(payload)}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			wire, err := tl.Serialize(test.data, true)
			if err != nil {
				t.Fatal(err)
			}
			for _, parse := range []func(tl.Serializable, []byte, bool) ([]byte, error){tl.Parse, tl.ParseNoCopy} {
				var value any
				if _, err = parse(&value, wire, true); !errors.Is(err, tl.ErrParseDepth) {
					t.Fatalf("nested transport: %v", err)
				}
			}
			if _, _, err := parseMessageNoCopy(wire); !errors.Is(err, tl.ErrParseDepth) {
				t.Fatal(err)
			}
		})
	}
}

func TestMessageApplicationPrefixListKeepsOwnedPayload(t *testing.T) {
	payload := []byte{3, 4, 5, 6}
	wire, err := tl.Serialize(MessageCustom{Data: []tl.Serializable{MessagePing{Value: 7}, TestMsg{Data: payload}}}, true)
	if err != nil {
		t.Fatal(err)
	}
	value, rest, err := parseMessageNoCopy(wire)
	if err != nil || len(rest) != 0 {
		t.Fatalf("parse prefix list: %v", err)
	}
	clear(wire)
	list := value.(MessageCustom).Data.([]tl.Serializable)
	if len(list) != 2 || list[0].(MessagePing).Value != 7 || !bytes.Equal(list[1].(TestMsg).Data, payload) {
		t.Fatal("application prefix or owned bytes changed")
	}
}

func BenchmarkRejectNestedTransportPayload(b *testing.B) {
	wire := nestedTransportPayload(b, 1024)
	b.ReportAllocs()
	b.SetBytes(int64(len(wire)))
	b.ResetTimer()
	for b.Loop() {
		if _, _, err := parseMessageNoCopy(wire); !errors.Is(err, tl.ErrParseDepth) {
			b.Fatal(err)
		}
	}
}

func TestMessageNestedEnvelopesKeepOwnedFields(t *testing.T) {
	id := bytes.Repeat([]byte{11}, 32)
	payload := []byte{7, 8, 9}
	wire, err := tl.Serialize(MessageCustom{Data: MessageQuery{ID: id, Data: MessageAnswer{ID: id, Data: TestMsg{Data: payload}}}}, true)
	if err != nil {
		t.Fatal(err)
	}
	value, _, err := parseMessageNoCopy(wire)
	if err != nil {
		t.Fatal(err)
	}
	clear(wire)
	query := value.(MessageCustom).Data.(MessageQuery)
	answer := query.Data.(MessageAnswer)
	if !bytes.Equal(query.ID, id) || !bytes.Equal(answer.ID, id) || !bytes.Equal(answer.Data.(TestMsg).Data, payload) {
		t.Fatal("nested owned fields changed")
	}
}
