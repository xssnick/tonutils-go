package cell

import (
	"errors"
	"fmt"
	"slices"
	"testing"
)

func TestAugDictInlineRootExtra(t *testing.T) {
	ref := BeginCell().MustStoreUInt(7, 5).EndCell()
	skipValue := func(s *Slice) error { return s.SkipBitsAndRefs(1, 1) }
	aug := ReadOnlyAugmentation{SkipExtraFn: func(s *Slice) error {
		if err := s.SkipBits(3); err != nil {
			return err
		}
		var child Slice
		if err := s.LoadRefInto(&child); err != nil {
			return err
		}
		if child.RefsNum() != 0 {
			var grandchild Slice
			return child.LoadRefInto(&grandchild)
		}
		return nil
	}}

	for _, mode := range []string{"leaf", "fork", "virtual", "lazy", "trace", "child trace", "descendant trace", "pending"} {
		t.Run(mode, func(t *testing.T) {
			pending := errors.New("child load rejected")
			type result struct {
				events    []string
				extra     Hash
				lazyLoads int
			}
			read := func(direct bool) result {
				var got result
				extraRef := ref
				var lazy *preparedLoader
				switch mode {
				case "child trace":
					extraRef = ref.WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) {
						got.events = append(got.events, "load extra ref")
					}}))
				case "descendant trace":
					traced := ref.WithTrace(NewTrace(TraceHooks{OnLoad: func(*Cell) {
						got.events = append(got.events, "load descendant")
					}}))
					extraRef = BeginCell().MustStoreRef(traced).EndCell()
				case "virtual":
					extraRef = prunedTwinForTest(t, ref)
				case "lazy":
					extraRef, lazy = dictReuseLazyRoot(t, ref)
				}

				b := BeginCell().MustStoreUInt(3, 2)
				if mode == "fork" {
					b.MustStoreUInt(0, 2).MustStoreRef(ref).MustStoreRef(ref)
				} else {
					b.MustStoreUInt(2, 2).MustStoreUInt(8, 4).MustStoreUInt(0xab, 8)
				}
				b.MustStoreUInt(5, 3).MustStoreRef(extraRef)
				if mode != "fork" {
					b.MustStoreUInt(1, 1).MustStoreRef(ref)
				}
				root := b.MustStoreUInt(2, 2).MustStoreRef(ref).EndCell()
				if mode == "virtual" {
					root = root.Virtualize(0)
				}
				s := root.MustBeginParse()
				if mode == "trace" || mode == "pending" {
					var trace *Trace
					trace = NewTrace(TraceHooks{
						OnChild: func(i int) *Trace {
							got.events = append(got.events, fmt.Sprintf("child %d", i))
							return trace
						},
						OnLoad:   func(c *Cell) { got.events = append(got.events, fmt.Sprintf("load %x", c.HashKey())) },
						OnCreate: func() { got.events = append(got.events, "create") },
						PendingError: func() error {
							if mode == "pending" {
								return pending
							}
							return nil
						},
					})
					s.SetTrace(trace)
				}

				s.MustLoadUInt(2)
				original := *s
				extra := *s
				var err error
				if direct {
					err = s.LoadAugDictInlineRootExtraInto(8, aug, skipValue, &extra)
				} else {
					var d *AugmentedDictionary
					d, err = s.ToAugDictWithValueAndAugmentation(8, aug, skipValue)
					if err == nil {
						err = d.LoadRootExtraInto(&extra)
					}
				}
				if mode == "pending" {
					if !errors.Is(err, pending) || (direct && (original != *s || original != extra)) {
						t.Fatalf("pending error: %v, changed cursors: %t", err, original != *s || original != extra)
					}
					return got
				}
				if err != nil {
					t.Fatal(err)
				}
				if extra.BitsLeft() != 3 || extra.RefsNum() != 1 || extra.MustLoadUInt(3) != 5 {
					t.Fatal("wrong bounds for the root extra")
				}
				observed, err := extra.LoadRefCell()
				if err != nil {
					t.Fatal(err)
				}
				got.extra = observed.HashKey()
				if s.BitsLeft() != 2 || s.RefsNum() != 1 || s.MustLoadUInt(2) != 2 {
					t.Fatal("inline read consumed the enclosing payload")
				}
				if lazy != nil {
					got.lazyLoads = lazy.snapshot()[ref.HashKey()]
				}
				return got
			}
			want, got := read(false), read(true)
			if want.extra != got.extra || want.lazyLoads != got.lazyLoads || !slices.Equal(want.events, got.events) {
				t.Fatalf("materialized %+v, inline %+v", want, got)
			}
		})
	}
}

func TestAugDictInlineRootExtraToEnd(t *testing.T) {
	for _, keys := range [][]uint64{{17}, {17, 19}} {
		dict := mustBuildTestAugDict(t, keys...)
		cursor := dict.RootCell().MustBeginParse()
		var extra Slice
		if err := cursor.LoadAugDictInlineRootExtraInto(8, testMetricAugmentation{}, nil, &extra); err != nil {
			t.Fatal(err)
		}
		if cursor.BitsLeft() != 0 || cursor.RefsNum() != 0 || extra.MustToCell().HashKey() != dict.GetRootExtra().HashKey() {
			t.Fatal("wrong root extra or trailing data")
		}
	}

	fork := mustBuildTestAugDict(t, 0, 1).RootCell()
	container := BeginCell().MustStoreBuilder(fork.ToBuilder()).MustStoreUInt(1, 1).EndCell()
	cursor := container.MustBeginParse()
	dst := *cursor
	original := *cursor
	err := cursor.LoadAugDictInlineRootExtraInto(8, testMetricAugmentation{}, nil, &dst)
	if !errors.Is(err, ErrNotInlineAugDictNode) || *cursor != original || dst != original {
		t.Fatalf("trailing fork data: %v, changed cursors: %t", err, *cursor != original || dst != original)
	}
}

func TestAugDictInlineRootExtraErrors(t *testing.T) {
	aug := ReadOnlyAugmentation{SkipExtraFn: func(s *Slice) error { return s.SkipBits(1) }}
	skipRef := func(s *Slice) error { _, err := s.LoadRefCell(); return err }
	b := BeginCell().MustStoreUInt(0, 2).MustStoreUInt(1, 1)
	deep := &Cell{depth0: maxDepth}
	b.refs[0], b.refsNum = deep, 1
	// A builder passed to LeafExtra can carry an unchecked ref. Its borrowed
	// slice does not require finalizing the unrepresentable enclosing cell.
	value := &Cell{data: b.data[:b.usedBytes()], bitsSz: uint16(b.BitsUsed())}
	value.setRefs(b.rawRefs())
	for _, tc := range []struct {
		name  string
		s     *Slice
		keySz uint
		want  error
	}{
		{"missing fork ref", BeginCell().MustStoreUInt(0, 2).EndCell().MustBeginParse(), 8, ErrNotInlineAugDictNode},
		{"missing leaf value", BeginCell().MustStoreUInt(0, 2).MustStoreUInt(1, 1).EndCell().MustBeginParse(), 0, ErrNotInlineAugDictNode},
		{"deep leaf reference", newSliceFromCell(value, nil), 0, ErrCellDepthLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := *tc.s
			dst := original
			err := tc.s.LoadAugDictInlineRootExtraInto(tc.keySz, aug, skipRef, &dst)
			if !errors.Is(err, tc.want) || *tc.s != original || dst != original {
				t.Fatalf("error %v, cursor changed %t", err, *tc.s != original || dst != original)
			}
		})
	}
}
