package adnl

import (
	"bytes"
	"crypto/ed25519"
	"encoding/binary"
	"net"
	"reflect"
	"testing"

	"github.com/xssnick/tonutils-go/adnl/address"
	"github.com/xssnick/tonutils-go/adnl/keys"
	"github.com/xssnick/tonutils-go/tl"
)

func TestNodeInfoCanonicalAndLegacyWire(t *testing.T) {
	key := keys.PublicKeyED25519{Key: make([]byte, 32)}
	list := &address.List{Version: 7, Addresses: []address.Address{address.UDP{IP: net.IPv4(127, 0, 0, 1).To4(), Port: 30101}}}
	n := NodeInfo{ID: key, AddrList: list}
	buf, err := tl.Serialize(n, true)
	if err != nil {
		t.Fatal(err)
	}
	if binary.LittleEndian.Uint32(buf) != tl.CRC("adnl.node id:PublicKey addr_list:adnl.addressList = adnl.Node") {
		t.Fatal("incorrect registry constructor")
	}
	var decoded NodeInfo
	tail, err := tl.Parse(&decoded, buf, true)
	if err != nil || len(tail) != 0 || decoded.AddrList.Version != 7 {
		t.Fatalf("decode %v, tail %d", err, len(tail))
	}
	legacy := Node{ID: key, AddrList: list, Version: 3, Signature: []byte{1}}
	buf, err = tl.Serialize(legacy, true)
	if err != nil {
		t.Fatal(err)
	}
	var old Node
	tail, err = tl.Parse(&old, buf, true)
	if err != nil || len(tail) != 0 || old.Version != 3 || !bytes.Equal(old.Signature, legacy.Signature) || binary.LittleEndian.Uint32(buf) != tl.CRC("adnl.node id:PublicKey addr_list:adnl.addressList version:int signature:bytes = adnl.Node") {
		t.Fatalf("legacy descriptor: %v", err)
	}
}

type SignedNodeTestField struct {
	Value any `tl:"struct boxed [adnl.node]"`
}

type RegistryNodeTestField struct {
	Value any `tl:"struct boxed [adnl.nodeInfo]"`
}

func init() {
	tl.Register(SignedNodeTestField{}, "")
	tl.Register(RegistryNodeTestField{}, "")
}

func TestNodeDescriptorAllowlistsStayDisjoint(t *testing.T) {
	key := keys.PublicKeyED25519{Key: make([]byte, ed25519.PublicKeySize)}
	list := &address.List{Version: 7, Addresses: []address.Address{address.UDP{IP: net.IPv4(127, 0, 0, 1).To4(), Port: 30101}}}
	signed := Node{ID: key, AddrList: list, Version: 3, Signature: []byte{1}}
	registry := NodeInfo{ID: key, AddrList: list}
	for _, tc := range []struct {
		name              string
		allowed, rejected any
		field             func(any) any
		target            any
	}{
		{"signed", signed, registry, func(v any) any { return &SignedNodeTestField{v} }, &SignedNodeTestField{}},
		{"registry", registry, signed, func(v any) any { return &RegistryNodeTestField{v} }, &RegistryNodeTestField{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := tc.field(tc.allowed)
			wire, err := tl.Serialize(input, false)
			if err != nil {
				t.Fatal(err)
			}
			rest, err := tl.Parse(tc.target, wire, false)
			if err != nil || len(rest) != 0 || !reflect.DeepEqual(input, tc.target) {
				t.Fatalf("allowed descriptor: got %#v, trailing %d, error %v", tc.target, len(rest), err)
			}
			if _, err = tl.Serialize(tc.field(tc.rejected), false); err == nil {
				t.Fatal("restricted field serialized the other descriptor")
			}
			wire, err = tl.Serialize(tc.rejected, true)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = tl.Parse(tc.target, wire, false); err == nil {
				t.Fatal("restricted field decoded the other descriptor")
			}
		})
	}
}
