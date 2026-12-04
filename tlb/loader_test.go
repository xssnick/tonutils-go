package tlb

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"reflect"
	"testing"

	"github.com/xssnick/tonutils-go/address"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

type smallStruct struct {
	Sz                 uint32           `tlb:"## 8"`
	DictMapInlineInt32 map[string]int64 `tlb:"dict inline 5 -> ## 32"`
}

type manualLoad struct {
	Val string
}

func (m *manualLoad) LoadFromCell(loader *cell.Slice) error {
	m.Val = string(uint8(loader.MustLoadUInt(8)))
	return nil
}

func (m manualLoad) ToCell() (*cell.Cell, error) {
	return cell.BeginCell().MustStoreUInt(uint64(m.Val[0]), 8).EndCell(), nil
}

type StructA struct {
	_   Magic `tlb:"$10"`
	Val int8  `tlb:"## 3"`
}

type StructB struct {
	_   Magic  `tlb:"#00AACC"`
	Val uint16 `tlb:"## 16"`
}

type StructC struct {
	_   Magic `tlb:"#00BBCC"`
	Val bool  `tlb:"bool"`
}

type testAny struct {
	StructAny any `tlb:"^ [StructA,StructB]"`
}

type testDict struct {
	Dict          *cell.Dictionary  `tlb:"dict 256"`
	DictMapBool   map[string]bool   `tlb:"dict 55 -> bool"`
	DictMapUint   map[string]uint64 `tlb:"dict 77 -> ## 43"`
	DictMapStruct map[string]any    `tlb:"dict 128 -> ^ [StructA,StructC]"`
}

type testInner struct {
	_           Magic            `tlb:"$1011"`
	Val         int64            `tlb:"## 34"`
	Val2        uint64           `tlb:"## 12"`
	ValCoins    Coins            `tlb:"."`
	SmallBigVal *big.Int         `tlb:"## 10"`
	BigVal      *big.Int         `tlb:"## 176"`
	B           bool             `tlb:"bool"`
	Addr        *address.Address `tlb:"addr"`
	Manual      manualLoad       `tlb:"."`
	Dict        testDict         `tlb:"^"`
	StructMaybe *smallStruct     `tlb:"maybe ^"`
}

type testTLB struct {
	_                 Magic      `tlb:"#ffaa"`
	Val               uint16     `tlb:"## 16"`
	MaybeVal          *uint32    `tlb:"maybe ## 32"`
	Inside            testInner  `tlb:"^"`
	InsideMaybe       *testInner `tlb:"maybe ^"`
	Part              testInner  `tlb:"."`
	InsideMaybeEither *testInner `tlb:"maybe either leave 20,0 ^ ."`
	Bits              []byte     `tlb:"bits 20"`
	Var               *big.Int   `tlb:"var uint 3"`
	EndCell           *cell.Cell `tlb:"."`
}

type testAddressTags struct {
	AnyExt         *address.Address `tlb:"addr"`
	AnyNil         *address.Address `tlb:"addr"`
	StdOptionalNil *address.Address `tlb:"addr std"`
	ExtOptionalNil *address.Address `tlb:"addr ext"`
	RequiredExt    *address.Address `tlb:"addr required"`
	StdRequired    *address.Address `tlb:"addr std required"`
	ExtRequired    *address.Address `tlb:"addr ext required"`
}

type testVarIntTag struct {
	Value *big.Int `tlb:"var int 3"`
}

func TestLoadAnyRegistered(t *testing.T) {
	Register(StructA{})
	Register(StructC{})

	v := testAny{
		StructAny: StructA{
			Val: 2,
		},
	}

	c, err := ToCell(v)
	if err != nil {
		t.Fatal(err)
	}

	var v2 testAny
	err = LoadFromCell(&v2, c.MustBeginParse())
	if err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(os.Stdout).Encode(v2)
}

func TestAddressTagOptionsRoundTrip(t *testing.T) {
	std := address.MustParseRawAddr("0:1212121212121212121212121212121212121212121212121212121212121212")
	ext := address.NewAddressExt(0, 20, []byte{0xAA, 0xBB, 0xC0})

	src := testAddressTags{
		AnyExt:      ext,
		RequiredExt: ext,
		StdRequired: std,
		ExtRequired: ext,
	}

	c, err := ToCell(src)
	if err != nil {
		t.Fatal(err)
	}

	var dst testAddressTags
	if err = LoadFromCell(&dst, c.MustBeginParse()); err != nil {
		t.Fatal(err)
	}

	if dst.AnyExt.Type() != address.ExtAddress {
		t.Fatalf("any address type mismatch, got %d", dst.AnyExt.Type())
	}
	if !dst.AnyNil.IsAddrNone() {
		t.Fatal("addr without options should allow nil")
	}
	if !dst.StdOptionalNil.IsAddrNone() {
		t.Fatal("std address without required should allow nil")
	}
	if !dst.ExtOptionalNil.IsAddrNone() {
		t.Fatal("ext address without required should allow nil")
	}
	if dst.RequiredExt.Type() != address.ExtAddress {
		t.Fatalf("required address should allow ext, got %d", dst.RequiredExt.Type())
	}
	if dst.StdRequired.StringRaw() != std.StringRaw() {
		t.Fatalf("std required address mismatch, got %s want %s", dst.StdRequired.StringRaw(), std.StringRaw())
	}
	if dst.ExtRequired.Type() != address.ExtAddress {
		t.Fatalf("ext required address mismatch, got type %d", dst.ExtRequired.Type())
	}

	c2, err := ToCell(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(c.Hash(), c2.Hash()) {
		t.Fatal("cell hashes not same after address tag round trip")
	}
}

func TestAddressRequiredRejectsNil(t *testing.T) {
	type requiredAddr struct {
		Addr *address.Address `tlb:"addr required"`
	}

	if _, err := ToCell(requiredAddr{}); err == nil {
		t.Fatal("expected required address store to reject nil")
	}
	if _, err := ToCell(requiredAddr{Addr: address.NewAddressNone()}); err == nil {
		t.Fatal("expected required address store to reject addr_none")
	}

	c := cell.BeginCell().MustStoreAddr(nil).EndCell()

	var dst requiredAddr
	if err := LoadFromCell(&dst, c.MustBeginParse()); err == nil {
		t.Fatal("expected required address load to reject addr_none")
	}
}

func TestAddressStdRejectsNonStd(t *testing.T) {
	type stdAddr struct {
		Addr *address.Address `tlb:"addr std"`
	}

	for _, addr := range []*address.Address{
		address.NewAddressExt(0, 20, []byte{0xAA, 0xBB, 0xC0}),
		address.NewAddressVar(0, -1, 20, []byte{0xDE, 0xAD, 0xB0}),
	} {
		if _, err := ToCell(stdAddr{Addr: addr}); err == nil {
			t.Fatalf("expected std address store to reject type %d", addr.Type())
		}

		var dst stdAddr
		c := cell.BeginCell().MustStoreAddr(addr).EndCell()
		if err := LoadFromCell(&dst, c.MustBeginParse()); err == nil {
			t.Fatalf("expected std address load to reject type %d", addr.Type())
		}
	}

	var dst stdAddr
	c := cell.BeginCell().MustStoreAddr(nil).EndCell()
	if err := LoadFromCell(&dst, c.MustBeginParse()); err != nil {
		t.Fatal(err)
	}
	if !dst.Addr.IsAddrNone() {
		t.Fatal("std address without required should allow addr_none")
	}
}

func TestAddressExtRejectsNonExt(t *testing.T) {
	type extAddr struct {
		Addr *address.Address `tlb:"addr ext"`
	}

	for _, addr := range []*address.Address{
		address.MustParseRawAddr("0:1212121212121212121212121212121212121212121212121212121212121212"),
		address.NewAddressVar(0, -1, 20, []byte{0xDE, 0xAD, 0xB0}),
	} {
		if _, err := ToCell(extAddr{Addr: addr}); err == nil {
			t.Fatalf("expected ext address store to reject type %d", addr.Type())
		}

		var dst extAddr
		c := cell.BeginCell().MustStoreAddr(addr).EndCell()
		if err := LoadFromCell(&dst, c.MustBeginParse()); err == nil {
			t.Fatalf("expected ext address load to reject type %d", addr.Type())
		}
	}

	var dst extAddr
	c := cell.BeginCell().MustStoreAddr(nil).EndCell()
	if err := LoadFromCell(&dst, c.MustBeginParse()); err != nil {
		t.Fatal(err)
	}
	if !dst.Addr.IsAddrNone() {
		t.Fatal("ext address without required should allow addr_none")
	}
}

func TestVarIntTagRoundTrip(t *testing.T) {
	for _, value := range []*big.Int{
		big.NewInt(0),
		big.NewInt(127),
		big.NewInt(128),
		big.NewInt(-1),
		big.NewInt(-128),
		big.NewInt(-129),
	} {
		src := testVarIntTag{Value: value}

		c, err := ToCell(src)
		if err != nil {
			t.Fatalf("store %s: %v", value, err)
		}

		var dst testVarIntTag
		if err = LoadFromCell(&dst, c.MustBeginParse()); err != nil {
			t.Fatalf("load %s: %v", value, err)
		}
		if dst.Value.Cmp(value) != 0 {
			t.Fatalf("var int mismatch: got %s want %s", dst.Value, value)
		}
	}
}

func BenchmarkInterfaceUnionLoad(b *testing.B) {
	Register(StructA{})
	Register(StructB{})

	src := testAny{
		StructAny: StructB{
			Val: 0xAACC,
		},
	}
	c, err := ToCell(src)
	if err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var dst testAny
		if err = LoadFromCell(&dst, c.MustBeginParse()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkInterfaceUnionStore(b *testing.B) {
	Register(StructA{})
	Register(StructB{})

	src := testAny{
		StructAny: StructB{
			Val: 0xAACC,
		},
	}

	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := ToCell(src); err != nil {
			b.Fatal(err)
		}
	}
}

func TestVarIntRejectsTooBigValue(t *testing.T) {
	type smallVarInt struct {
		Value *big.Int `tlb:"var int 1"`
	}

	if _, err := ToCell(smallVarInt{Value: big.NewInt(1)}); err == nil {
		t.Fatal("expected var int to reject value which needs a byte when max length is zero")
	}
}

func TestLoadFromCellMaybeClearsAbsentValue(t *testing.T) {
	type maybeValue struct {
		Value *uint32 `tlb:"maybe ## 32"`
	}

	previous := uint32(7)
	dst := maybeValue{Value: &previous}
	c := cell.BeginCell().MustStoreBoolBit(false).EndCell()

	if err := LoadFromCell(&dst, c.MustBeginParse()); err != nil {
		t.Fatal(err)
	}
	if dst.Value != nil {
		t.Fatal("expected absent maybe value to clear destination field")
	}
}

func TestEitherFallsBackToRefWhenInlineDoesNotFit(t *testing.T) {
	type eitherValue struct {
		Prefix []byte     `tlb:"bits 1022"`
		Body   *cell.Cell `tlb:"either . ^"`
	}

	body := cell.BeginCell().MustStoreUInt(1, 1).EndCell()
	src := eitherValue{
		Prefix: make([]byte, 128),
		Body:   body,
	}

	c, err := ToCell(src)
	if err != nil {
		t.Fatal(err)
	}

	loader := c.MustBeginParse()
	if _, err = loader.LoadSlice(1022); err != nil {
		t.Fatal(err)
	}
	isRef, err := loader.LoadBoolBit()
	if err != nil {
		t.Fatal(err)
	}
	if !isRef {
		t.Fatal("expected either to use ref branch when inline body does not fit")
	}

	var dst eitherValue
	if err = LoadFromCell(&dst, c.MustBeginParse()); err != nil {
		t.Fatal(err)
	}
	if dst.Body == nil || !bytes.Equal(dst.Body.Hash(), body.Hash()) {
		t.Fatal("body mismatch after either ref round trip")
	}
}

func TestMappedDictSignedKeysRoundTrip(t *testing.T) {
	type signedMap struct {
		Values map[string]uint8 `tlb:"dict 5 -> ## 8"`
	}

	src := signedMap{
		Values: map[string]uint8{
			"-16": 1,
			"-1":  2,
			"15":  3,
		},
	}

	c, err := ToCell(src)
	if err != nil {
		t.Fatal(err)
	}

	var dst signedMap
	if err = LoadFromCell(&dst, c.MustBeginParse()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dst, src) {
		t.Fatalf("signed map mismatch: got %#v want %#v", dst, src)
	}
	if _, err = ToCell(signedMap{Values: map[string]uint8{"16": 1}}); err == nil {
		t.Fatal("expected signed map key overflow to fail")
	}
}

func TestMappedDictSharesBudgetWithNestedValues(t *testing.T) {
	type group struct {
		Items map[string]uint8 `tlb:"dict 8 -> ## 8"`
	}
	type entry struct {
		Groups []group `tlb:"array ^"`
	}
	type catalog struct {
		Entries map[string]entry `tlb:"dict 8 -> ^"`
	}

	src := catalog{Entries: map[string]entry{
		"0": {Groups: []group{{Items: map[string]uint8{"2": 10}}}},
		"1": {Groups: []group{{Items: map[string]uint8{"3": 20}}}},
	}}
	root, err := ToCell(src)
	if err != nil {
		t.Fatal(err)
	}

	// The outer dictionary has a fork and two leaves. Each inner map adds one leaf.
	var dst catalog
	budget := cell.DictWalkBudget(4)
	if err = LoadFromCellWithDictBudget(&dst, root.MustBeginParse(), &budget); !errors.Is(err, cell.ErrDictWalkLimit) {
		t.Fatalf("expected shared dictionary limit, got %v", err)
	}
	if dst.Entries != nil {
		t.Fatal("partially decoded map was published")
	}

	budget = 5
	if err = LoadFromCellWithDictBudget(&dst, root.MustBeginParse(), &budget); err != nil {
		t.Fatal(err)
	}
	if budget != 0 || !reflect.DeepEqual(dst, src) {
		t.Fatalf("remaining budget %d, decoded %+v", budget, dst)
	}
}

func mustParseInt(x string) *big.Int {
	ret, ok := new(big.Int).SetString(x, 10)
	if !ok {
		panic(fmt.Errorf("big int from '%s'", ret))
	}
	return ret
}

func TestLoadFromCell(t *testing.T) {
	Register(StructA{})
	Register(StructC{})

	addr := address.MustParseAddr("EQCD39VS5jcptHL8vMjEXrzGaRcCVYto7HUn4bpAOg8xqB2N")
	dKey := cell.BeginCell().MustStoreSlice(addr.Data(), 256).EndCell()
	dVal := cell.BeginCell().MustStoreAddr(addr).EndCell()

	d := cell.NewDict(256)
	err := d.Set(dKey, dVal)
	if err != nil {
		t.Fatal(err)
	}

	dMapBoolKV := map[string]bool{"43": true, "76": false, "79": true}
	dMapBool := cell.NewDict(55)
	for k, v := range dMapBoolKV {
		err := dMapBool.Set(
			cell.BeginCell().MustStoreBigInt(mustParseInt(k), 55).EndCell(),
			cell.BeginCell().MustStoreBoolBit(v).EndCell())
		if err != nil {
			t.Fatal(err)
		}
	}
	dMapIntKV := map[string]uint64{"43": 43, "76": 75, "79": 79}
	dMapInt := cell.NewDict(77)
	for k, v := range dMapIntKV {
		err := dMapInt.Set(
			cell.BeginCell().MustStoreBigInt(mustParseInt(k), 77).EndCell(),
			cell.BeginCell().MustStoreUInt(v, 43).EndCell())
		if err != nil {
			t.Fatal(err)
		}
	}
	dMapStructKV := map[string]any{"43": StructA{Val: 1}, "322": StructC{Val: true}}
	dMapStruct := cell.NewDict(128)
	for k, v := range dMapStructKV {
		cl, _ := ToCell(v)
		err := dMapStruct.Set(
			cell.BeginCell().MustStoreBigInt(mustParseInt(k), 128).EndCell(),
			cell.BeginCell().MustStoreRef(cl).EndCell())
		if err != nil {
			t.Fatal(err)
		}
	}

	dMapIntInlKV := map[string]int64{"2": 43, "8": -75}
	dMapInnerInlineInt := cell.NewDict(5)
	for k, v := range dMapIntInlKV {
		err := dMapInnerInlineInt.Set(
			cell.BeginCell().MustStoreBigInt(mustParseInt(k), 5).EndCell(),
			cell.BeginCell().MustStoreInt(v, 32).EndCell())
		if err != nil {
			t.Fatal(err)
		}
	}

	dictC := cell.BeginCell().
		MustStoreDict(d).
		MustStoreDict(dMapBool).
		MustStoreDict(dMapInt).
		MustStoreDict(dMapStruct).
		EndCell()

	mRef := cell.BeginCell().
		MustStoreUInt('y', 8).
		MustStoreBuilder(dMapInnerInlineInt.AsCell().ToBuilder()).
		EndCell()

	ref := cell.BeginCell().MustStoreUInt(0b1011, 4).
		MustStoreInt(-7172, 34).
		MustStoreUInt(0xCCA, 12).
		MustStoreCoins(700000).
		MustStoreUInt(5, 10).
		MustStoreUInt(7126382921832, 176).
		MustStoreBoolBit(true).
		MustStoreAddr(addr).
		MustStoreUInt('x', 8).
		MustStoreRef(dictC).
		MustStoreMaybeRef(mRef)

	a := cell.BeginCell().MustStoreUInt(0xFFAA, 16).
		MustStoreUInt(0xFFBF, 16).MustStoreBoolBit(true).MustStoreUInt(0xFFBFFFAA, 32).MustStoreRef(ref.EndCell()).MustStoreMaybeRef(nil).
		MustStoreBuilder(ref).MustStoreMaybeRef(ref.EndCell()).MustStoreBoolBit(false).
		MustStoreSlice([]byte{0xFF, 0xFF, 0xAA}, 20).MustStoreVarUInt(999, 3).
		MustStoreUInt(1, 1).EndCell()

	x := testTLB{}

	check := func() {
		err = LoadFromCell(&x, a.MustBeginParse())
		if err != nil {
			t.Fatal(err)
		}

		if x.Val != 0xFFBF {
			t.Fatal("loaded val not eq")
		}

		if x.InsideMaybe != nil {
			t.Fatal("maybe not nil")
		}

		if x.Inside.SmallBigVal.Uint64() != 5 {
			t.Fatal("uint 5 not eq")
		}

		if x.Inside.BigVal.Uint64() != 7126382921832 {
			t.Fatal("uint 7126382921832 not eq")
		}

		if x.Inside.ValCoins.Nano().Uint64() != 700000 {
			t.Fatal("coins 700000 not eq")
		}

		if x.Inside.ValCoins.String() != "0.0007" {
			t.Fatal("coins 700000 not eq, got " + x.Inside.ValCoins.String())
		}

		if x.Part.BigVal.Uint64() != 7126382921832 {
			t.Fatal("uint part 7126382921832 not eq")
		}

		if x.InsideMaybeEither.BigVal.Uint64() != 7126382921832 {
			t.Fatal("uint part 7126382921832 not eq")
		}

		if !bytes.Equal(x.Bits, []byte{0xFF, 0xFF, 0xA0}) {
			t.Fatal("bits not eq")
		}

		if !x.Part.B {
			t.Fatal("bool not eq")
		}

		if x.Part.Addr.String() != addr.String() {
			t.Fatal("addr not eq")
		}

		if x.Part.Manual.Val != "x" {
			t.Fatal("manual not eq")
		}

		if !bytes.Equal(x.Part.Dict.Dict.Get(dKey).Hash(), dVal.Hash()) {
			t.Fatal("dict val not eq")
		}
		if !reflect.DeepEqual(x.Part.Dict.DictMapBool, dMapBoolKV) {
			t.Fatal("bool dict val not eq")
		}
		if !reflect.DeepEqual(x.Part.Dict.DictMapUint, dMapIntKV) {
			t.Fatal("uint dict val not eq")
		}
		if !reflect.DeepEqual(x.Part.Dict.DictMapStruct, dMapStructKV) {
			t.Fatal("struct dict val not eq")
		}
		if !reflect.DeepEqual(x.Part.StructMaybe.DictMapInlineInt32, dMapIntInlKV) {
			t.Fatal("struct dict val not eq")
		}

		if x.Var.Uint64() != 999 {
			t.Fatal("var not eq")
		}

		if x.EndCell.BitsSize() != 1 {
			t.Fatal("cell val not eq")
		}
	}
	hashA := a.Hash()
	check()

	a, err = ToCell(x)
	if err != nil {
		t.Fatal(err)
	}
	hashB := a.Hash()
	check()

	if !bytes.Equal(hashA, hashB) {
		t.Fatal("cell hashes not same after From to")
	}
}

func TestLoadFromCell_MappedDict(t *testing.T) {
	dict := cell.NewDict(3)

	b := cell.BeginCell()

	err := b.StoreBoolBit(true)
	if err != nil {
		t.Fatal(err)
	}

	err = dict.SetIntKey(big.NewInt(1), cell.BeginCell().MustStoreRef(b.EndCell()).EndCell())
	if err != nil {
		t.Fatal(err)
	}

	b = cell.BeginCell()
	if err := b.StoreDict(dict); err != nil {
		t.Fatal(err)
	}

	var ret struct {
		Value map[string]bool `tlb:"dict 3 -> ^ bool"`
	}

	x := b.EndCell()
	err = LoadFromCell(&ret, x.MustBeginParse())
	if err != nil {
		t.Fatal(err)
	}

	j, err := json.Marshal(ret)
	if err != nil {
		t.Fatal(err)
	}

	if string(j) != "{\"Value\":{\"1\":true}}" {
		t.Fatal("wrong map json")
	}

	cl, err := ToCell(ret)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(cl.Hash(), x.Hash()) {
		t.Fatal("wrong hash")
	}
}
