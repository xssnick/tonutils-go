package tuple

import (
	"math/big"
	"reflect"
	"testing"

	"github.com/xssnick/tonutils-go/tvm/cell"
	"github.com/xssnick/tonutils-go/tvm/vmerr"
)

func TestTupleBindingHelpers(t *testing.T) {
	var nilTuple *Tuple

	if nilTuple.Len() != 0 {
		t.Fatalf("nil tuple len = %d, want 0", nilTuple.Len())
	}
	if nilTuple.BindingID() != nil {
		t.Fatalf("nil tuple binding id = %v, want nil", nilTuple.BindingID())
	}
	if !bindingIDsEqual(nil, nil) {
		t.Fatal("nil binding ids should be equal")
	}
	if bindingIDsEqual([]int{1}, []int{1}) {
		t.Fatal("non-comparable binding ids should not be equal")
	}

	id := struct{ N int }{N: 7}
	if !bindingIDsEqual(id, id) {
		t.Fatal("comparable binding ids should be equal")
	}

	bound := nilTuple.WithBindingID(id)
	if !bound.HasBindingID(id) {
		t.Fatal("tuple should keep assigned binding id")
	}

	tup := NewTupleValue("a")
	if tup.HasBindingID(id) {
		t.Fatal("fresh tuple should not have binding id")
	}

	withID := tup.WithBindingID(id)
	if !withID.HasBindingID(id) {
		t.Fatal("tuple should report assigned binding id")
	}

	withSameID := withID.WithBindingID(id)
	if withSameID.BindingID() != id {
		t.Fatalf("binding id = %v, want %v", withSameID.BindingID(), id)
	}

	empty := NewTupleSized(0)
	if empty.Len() != 0 {
		t.Fatal("zero-sized tuple should be empty")
	}
	if empty.IsNull() {
		t.Fatal("zero-sized tuple should be non-null")
	}
}

func TestTupleAppendMaintainsSnapshotSummary(t *testing.T) {
	original := NewTupleValue(big.NewInt(1))
	if original.NeedsValueSnapshot() {
		t.Fatal("scalar tuple unexpectedly needs a snapshot")
	}

	copyTuple := original.Copy()
	copyTuple.Append(cell.BeginCell().EndCell().MustBeginParse())
	if !copyTuple.NeedsValueSnapshot() {
		t.Fatal("appended slice was not reflected in the snapshot summary")
	}
	if original.NeedsValueSnapshot() {
		t.Fatal("append mutated the original persistent tuple")
	}

	copyTuple.Append(big.NewInt(2))
	if !copyTuple.NeedsValueSnapshot() {
		t.Fatal("appending a scalar cleared the snapshot summary")
	}

	nested := NewTupleValue(original)
	if nested.NeedsValueSnapshot() {
		t.Fatal("nested scalar tuple unexpectedly needs a snapshot")
	}
	nested.Append(copyTuple)
	if !nested.NeedsValueSnapshot() {
		t.Fatal("appended nested mutable tuple was not reflected in the snapshot summary")
	}
}

func TestNewTupleSizedRejectsNegativeSize(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("negative tuple size did not panic")
		}
	}()
	_ = NewTupleSized(-1)
}

func TestTupleTypedNilLeavesCloneWithoutPanic(t *testing.T) {
	var intVal *big.Int
	var sliceVal *cell.Slice
	var builderVal *cell.Builder

	tup := NewTupleValue(intVal, sliceVal, builderVal)
	gotInt, err := tup.Index(0)
	if err != nil {
		t.Fatalf("index typed nil integer: %v", err)
	}
	if gotInt != nil {
		t.Fatalf("typed nil integer normalized to %T, want nil", gotInt)
	}

	gotSlice, err := tup.Index(1)
	if err != nil {
		t.Fatalf("index typed nil slice: %v", err)
	}
	if reflect.TypeOf(gotSlice) != reflect.TypeOf(sliceVal) || !reflect.ValueOf(gotSlice).IsNil() {
		t.Fatalf("typed nil slice = %#v, want typed nil slice", gotSlice)
	}
	gotBuilder, err := tup.Index(2)
	if err != nil {
		t.Fatalf("index typed nil builder: %v", err)
	}
	if reflect.TypeOf(gotBuilder) != reflect.TypeOf(builderVal) || !reflect.ValueOf(gotBuilder).IsNil() {
		t.Fatalf("typed nil builder = %#v, want typed nil builder", gotBuilder)
	}

	got, err := tup.PopLast()
	if err != nil {
		t.Fatalf("pop typed nil builder: %v", err)
	}
	if reflect.TypeOf(got) != reflect.TypeOf(builderVal) || !reflect.ValueOf(got).IsNil() {
		t.Fatalf("popped typed nil builder = %#v, want typed nil builder", got)
	}
}

func TestTupleIndexClonesMutableLeaves(t *testing.T) {
	intVal := big.NewInt(11)
	sliceVal := cell.BeginCell().MustStoreUInt(0xAA, 8).EndCell().MustBeginParse()
	builderVal := cell.BeginCell().MustStoreUInt(0xBB, 8)

	tup := NewTupleValue(intVal, sliceVal, builderVal)

	gotIntAny, err := tup.Index(0)
	if err != nil {
		t.Fatalf("index int: %v", err)
	}
	gotInt := gotIntAny.(*big.Int)
	gotInt.Add(gotInt, big.NewInt(5))

	rawIntAny, err := tup.RawIndex(0)
	if err != nil {
		t.Fatalf("raw index int: %v", err)
	}
	rawInt := rawIntAny.(*big.Int)
	if rawInt.Int64() != 11 {
		t.Fatalf("raw int changed to %d", rawInt.Int64())
	}

	gotSliceAny, err := tup.Index(1)
	if err != nil {
		t.Fatalf("index slice: %v", err)
	}
	gotSlice := gotSliceAny.(*cell.Slice)
	if _, err = gotSlice.LoadUInt(8); err != nil {
		t.Fatalf("load from copied slice: %v", err)
	}

	rawSliceAny, err := tup.RawIndex(1)
	if err != nil {
		t.Fatalf("raw index slice: %v", err)
	}
	rawSlice := rawSliceAny.(*cell.Slice)
	if bits := rawSlice.BitsLeft(); bits != 8 {
		t.Fatalf("raw slice bits left = %d, want 8", bits)
	}

	gotBuilderAny, err := tup.Index(2)
	if err != nil {
		t.Fatalf("index builder: %v", err)
	}
	gotBuilder := gotBuilderAny.(*cell.Builder)
	if err = gotBuilder.StoreUInt(0xCC, 8); err != nil {
		t.Fatalf("mutate copied builder: %v", err)
	}

	rawBuilderAny, err := tup.RawIndex(2)
	if err != nil {
		t.Fatalf("raw index builder: %v", err)
	}
	rawBuilder := rawBuilderAny.(*cell.Builder)
	if bits := rawBuilder.BitsUsed(); bits != 8 {
		t.Fatalf("raw builder bits used = %d, want 8", bits)
	}
}

func TestTupleMutationHelpers(t *testing.T) {
	tup := NewTupleSized(2)
	if err := tup.Set(0, "left"); err != nil {
		t.Fatalf("set index 0: %v", err)
	}
	if err := tup.Set(1, "right"); err != nil {
		t.Fatalf("set index 1: %v", err)
	}

	copyTup := tup.Copy()
	if err := copyTup.Set(1, "changed"); err != nil {
		t.Fatalf("set on copied tuple: %v", err)
	}

	origAny, err := tup.RawIndex(1)
	if err != nil {
		t.Fatalf("raw index original: %v", err)
	}
	if origAny.(string) != "right" {
		t.Fatalf("original tuple changed to %q", origAny.(string))
	}

	copyAny, err := copyTup.RawIndex(1)
	if err != nil {
		t.Fatalf("raw index copy: %v", err)
	}
	if copyAny.(string) != "changed" {
		t.Fatalf("copied tuple value = %q, want changed", copyAny.(string))
	}

	tup.Append("tail")
	if tup.Len() != 3 {
		t.Fatalf("tuple len after append = %d, want 3", tup.Len())
	}

	last, err := tup.PopLast()
	if err != nil {
		t.Fatalf("pop last: %v", err)
	}
	if last.(string) != "tail" {
		t.Fatalf("last value = %q, want tail", last.(string))
	}
	if tup.Len() != 2 {
		t.Fatalf("tuple len after pop = %d, want 2", tup.Len())
	}

	tup.Resize(4)
	if tup.Len() != 4 {
		t.Fatalf("tuple len after grow = %d, want 4", tup.Len())
	}
	tup.Resize(-1)
	if tup.Len() != 0 {
		t.Fatalf("tuple len after shrink = %d, want 0", tup.Len())
	}

	if _, err = tup.Index(0); err == nil {
		t.Fatal("expected range error from empty tuple")
	} else {
		var vmErr vmerr.VMError
		if ok := errorAs(err, &vmErr); !ok || vmErr.Code != vmerr.CodeRangeCheck {
			t.Fatalf("expected range check error, got %v", err)
		}
	}

	var nilTuple *Tuple
	if _, err = nilTuple.PopLast(); err == nil {
		t.Fatal("expected pop from nil tuple to fail")
	}
	if err = nilTuple.Set(0, "x"); err == nil {
		t.Fatal("expected set on nil tuple to fail")
	}
}

func errorAs(err error, target interface{}) bool {
	switch t := target.(type) {
	case *vmerr.VMError:
		if err == nil {
			return false
		}
		if vmErr, ok := err.(vmerr.VMError); ok {
			*t = vmErr
			return true
		}
	}
	return false
}

func TestSetExtendSharesNoMutableStorage(t *testing.T) {
	var tup Tuple
	if err := tup.SetExtend(2, big.NewInt(7)); err != nil {
		t.Fatal(err)
	}
	if tup.Len() != 3 || tup.IsNull() {
		t.Fatalf("expected a tuple of length 3, got %d", tup.Len())
	}
	original := tup.Copy()
	if err := tup.SetExtend(2, big.NewInt(8)); err != nil {
		t.Fatal(err)
	}
	if err := tup.SetExtend(254, cell.BeginCell()); err != nil {
		t.Fatal(err)
	}
	if tup.Len() != 255 || !tup.NeedsValueSnapshot() {
		t.Fatal("expected an extended tuple containing mutable data")
	}
	if original.Len() != 3 || original.NeedsValueSnapshot() {
		t.Fatal("original tuple was modified")
	}
	if v, err := original.Index(2); err != nil || v.(*big.Int).Int64() != 7 {
		t.Fatalf("original slot = %v err=%v", v, err)
	}
	if v, err := tup.Index(2); err != nil || v.(*big.Int).Int64() != 8 {
		t.Fatalf("updated slot = %v err=%v", v, err)
	}
	if v, err := tup.Index(253); err != nil || v != nil {
		t.Fatalf("gap slot = %v err=%v", v, err)
	}
	for _, idx := range []int{-1, 255} {
		if code, _ := vmerr.ErrorCode(tup.SetExtend(idx, nil)); code != vmerr.CodeRangeCheck {
			t.Fatalf("index %d: code=%d", idx, code)
		}
	}
}
