package rldp

import (
	"bytes"
	"testing"

	"github.com/xssnick/tonutils-go/tl"
)

func TestSerializeAnswerWire(t *testing.T) {
	id := bytes.Repeat([]byte{0x42}, 32)
	check := func(queryID []byte, value tl.Serializable) {
		t.Helper()
		body, err := tl.Serialize(value, true)
		if err != nil {
			t.Fatal(err)
		}
		want, err := tl.Serialize(Answer{ID: queryID, Data: body}, true)
		if err != nil {
			t.Fatal(err)
		}
		got, err := serializeAnswer(queryID, value)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("wire mismatch for %T with %d bytes: got %d, want %d", value, len(body), len(got), len(want))
		}
	}
	check(nil, &Message{ID: id, Data: []byte("payload")})
	check(id, []tl.Serializable{Complete{TransferID: id}, tl.Raw{1, 2, 3}})
	for _, size := range []int{0, 1, 2, 3, 4, 252, 253, 254, 255, 256, 256 << 10, 1 << 24} {
		check(id, tl.Raw(bytes.Repeat([]byte{0x7d}, size)))
	}
	if _, err := serializeAnswer(id[:31], tl.Raw{}); err == nil {
		t.Fatal("invalid query ID accepted")
	}
	if _, err := serializeAnswer(id, Message{ID: id[:1]}); err == nil {
		t.Fatal("invalid payload accepted")
	}
}

func BenchmarkSerializeAnswer(b *testing.B) {
	id := make([]byte, 32)
	answer := &Message{ID: id, Data: make([]byte, 256<<10)}
	for _, mode := range []string{"nested", "append"} {
		b.Run(mode, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(answer.Data)))
			for b.Loop() {
				if mode == "nested" {
					data, err := tl.Serialize(answer, true)
					if err != nil {
						b.Fatal(err)
					}
					if _, err = tl.Serialize(Answer{ID: id, Data: data}, true); err != nil {
						b.Fatal(err)
					}
				} else if _, err := serializeAnswer(id, answer); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
