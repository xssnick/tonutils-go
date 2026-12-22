package ton

import (
	"slices"
	"strings"
	"testing"

	"github.com/xssnick/tonutils-go/tlb"
	"github.com/xssnick/tonutils-go/tvm/cell"
)

func TestGetMainValidatorsOrderAndWeight(t *testing.T) {
	block := &BlockIDExt{Workchain: -1, Shard: -1 << 63}
	list := cell.NewDict(16)
	var total uint64
	for _, key := range []uint64{65535, 5, 12, 9, 3, 1, 100, 32769, 2, 0, 77} {
		val, _, _ := makeSimplexValidator(t, byte(key), key+1)
		cl, err := tlb.ToCell(val)
		if err != nil {
			t.Fatal(err)
		}
		if err := list.SetBuilderByUintKey(key, cl.ToBuilder()); err != nil {
			t.Fatal(err)
		}
		total += val.Weight
	}

	// Golden weights from the sorted validator selection for catchain 37.
	for _, tc := range []struct {
		main    uint16
		shuffle bool
		want    []uint64
	}{
		{8, false, []uint64{1, 2, 3, 4, 6, 10, 13, 78}},
		{8, true, []uint64{10, 4, 1, 6, 2, 3, 13, 78}},
		{12, false, []uint64{1, 2, 3, 4, 6, 10, 13, 78, 101, 32770, 65536}},
		{12, true, []uint64{10, 101, 1, 6, 2, 65536, 13, 32770, 4, 78, 3}},
		{0, true, []uint64{}},
	} {
		cc := tlb.CatchainConfig{Config: tlb.CatchainConfigV2{ShuffleMcValidators: tc.shuffle}}
		set := tlb.ValidatorSetExt{Main: tc.main, List: list, TotalWeight: total}
		got, err := GetMainValidators(block, cc, tlb.ValidatorSetAny{Validators: set}, 37)
		if err != nil || got == nil {
			t.Fatalf("main=%d shuffle=%t: %v", tc.main, tc.shuffle, err)
		}
		weights := make([]uint64, len(got))
		for i, v := range got {
			weights[i] = v.Weight
		}
		if !slices.Equal(weights, tc.want) {
			t.Fatalf("main=%d shuffle=%t: got %v want %v", tc.main, tc.shuffle, weights, tc.want)
		}
	}

	cc := tlb.CatchainConfig{Config: tlb.CatchainConfigV1{}}
	// Only the first validator is selected. All others must still be checked.
	set := tlb.ValidatorSetExt{Main: 1, List: list, TotalWeight: 1}
	if got, err := GetMainValidators(block, cc, tlb.ValidatorSetAny{Validators: set}, 37); err == nil || got != nil || !strings.Contains(err.Error(), "sum of weights") {
		t.Fatalf("incorrect total weight accepted: %v", err)
	}
	if err := list.SetBuilderByUintKey(65535, cell.BeginCell()); err != nil {
		t.Fatal(err)
	}
	regular := tlb.ValidatorSet{Main: 1, List: list}
	if got, err := GetMainValidators(block, cc, tlb.ValidatorSetAny{Validators: regular}, 37); err == nil || got != nil || !strings.Contains(err.Error(), "parse validator addr") {
		t.Fatalf("invalid last validator accepted: %v", err)
	}
}

func TestGetMainValidatorsInvalidKeys(t *testing.T) {
	block := &BlockIDExt{Workchain: -1}
	cc := tlb.CatchainConfig{Config: tlb.CatchainConfigV1{}}
	val, _, _ := makeSimplexValidator(t, 1, 10)
	cl, err := tlb.ToCell(val)
	if err != nil {
		t.Fatal(err)
	}
	list := cell.NewDict(15)
	if err := list.SetBuilderByUintKey(1, cl.ToBuilder()); err != nil {
		t.Fatal(err)
	}
	set := tlb.ValidatorSetAny{Validators: tlb.ValidatorSet{Main: 1, List: list}}
	if got, err := GetMainValidators(block, cc, set, 0); got != nil || !cell.IsNotEnoughDataError(err) {
		t.Fatalf("short validator index: %v", err)
	}

	// A bad left entry must not mask the missing right branch.
	left := cell.NewDict(15)
	if err := left.SetBuilderByUintKey(0, cell.BeginCell()); err != nil {
		t.Fatal(err)
	}
	broken := cell.BeginCell().MustStoreUInt(0, 2).MustStoreRef(left.AsCell()).EndCell().AsDict(16)
	set.Validators = tlb.ValidatorSet{Main: 1, List: broken}
	if got, err := GetMainValidators(block, cc, set, 0); got != nil || err == nil || !strings.Contains(err.Error(), "load validators list dict") {
		t.Fatalf("wrong traversal error: %v", err)
	}
}
