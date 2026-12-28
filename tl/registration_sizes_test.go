package tl

import (
	"reflect"
	"testing"
)

type TestRegistrationList struct {
	Items []TestRegistrationItem `tl:"vector struct"`
}

type TestRegistrationItem struct {
	Key    TestRegistrationKey `tl:"struct"`
	Weight uint64              `tl:"long"`
}

type TestRegistrationKey struct {
	ID []byte `tl:"int256"`
}

type TestRegistrationNested struct {
	Lists [][]TestRegistrationItem `tl:"vector vector struct"`
}

func init() {
	// Fill two placeholders in succession. The final type only references
	// completed declarations, but introduces two new vector descriptors.
	Register(TestRegistrationList{}, "")
	Register(TestRegistrationItem{}, "")
	Register(TestRegistrationKey{}, "")
	Register(TestRegistrationNested{}, "")
}

func TestTLRegistrationSizes(t *testing.T) {
	list := _structInfoTableByType[reflect.TypeOf(TestRegistrationList{})]
	nested := _structInfoTableByType[reflect.TypeOf(TestRegistrationNested{})]
	outer := nested.fields[0].structInfo
	if outer.minimumWireSize != 4 {
		t.Fatalf("outer minimum = %d", outer.minimumWireSize)
	}
	for _, si := range []*structInfo{
		list.fields[0].structInfo,
		outer.fields[0].structInfo,
		_structInfoTableByType[reflect.TypeOf(TestRegistrationItem{})],
	} {
		if si.minimumWireSize != 40 || !si.fixedSize || si.fixedWireSize != 40 ||
			si.appendSizeStart != 0 || si.appendFixedSize != 40 {
			t.Fatalf("incomplete size cache: %+v", si)
		}
	}

	// Recalculate all registered types, including allowed boxed variants,
	// manual types and recursive fields, without modifying their caches.
	var infos []*structInfo
	seen := map[*structInfo]struct{}{}
	for _, si := range _structInfoTableByType {
		collectStructInfos(si, seen, &infos)
	}
	for _, si := range _structInfoTableTLNames {
		collectStructInfos(si, seen, &infos)
	}
	for _, si := range infos {
		if want := calculateMinimumWireSize(si, map[*structInfo]bool{}); want != si.minimumWireSize {
			t.Fatalf("%v: cached minimum = %d, want %d", si.tp, si.minimumWireSize, want)
		}
		n, fixed := calculateFixedWireSize(si, map[*structInfo]bool{}, map[*structInfo]fixedWireSizeResult{})
		if n != si.fixedWireSize || fixed != si.fixedSize {
			t.Fatalf("%v: cached size = (%d,%t), want (%d,%t)", si.tp, si.fixedWireSize, si.fixedSize, n, fixed)
		}
	}
}
