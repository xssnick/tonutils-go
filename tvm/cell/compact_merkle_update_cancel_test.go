package cell

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// cmuNoCancel gives an apply entry point the two-argument shape the tables of
// the compact update tests share with ApplyMerkleUpdate, under a context that
// never ends.
func cmuNoCancel(apply func(ctx context.Context, from, update *Cell) (*Cell, error)) func(from, update *Cell) (*Cell, error) {
	return func(from, update *Cell) (*Cell, error) {
		return apply(context.Background(), from, update)
	}
}

type cmuCancelCase struct {
	cmuDictCase
	update *Cell
	// descents is the number of old-state cells a complete apply descends
	// into, which over a lazy previous state is its number of loads plus the
	// root (the root arrives loaded).
	descents int
}

func newCMUCancelCase(t *testing.T) cmuCancelCase {
	t.Helper()

	c := cmuCancelCase{cmuDictCase: newCMUDictCase(t, 2000, 300, 2026121901)}
	build, err := c.rs.CreateCompactMerkleUpdateApplied(c.to, 0)
	if err != nil {
		t.Fatal(err)
	}
	if c.update, err = FromBOC(build.Update.ToBOC()); err != nil {
		t.Fatal(err)
	}
	c.descents = len(build.OldVisited)
	if c.descents < 500 {
		t.Fatalf("the transition descends into %d old cells, too few to interrupt halfway", c.descents)
	}

	return c
}

// cancelAfterLoads returns a lazy root of state whose loader ends the context
// during its n-th load, and the loader to read the load count from.
func cancelAfterLoads(state *Cell, n int, cancel context.CancelFunc) (*Cell, *preparedLoader) {
	loader := newPreparedLoader(state)
	var lazyLoad LazyCellLoader
	lazyLoad = func(hash Hash) (*Cell, error) {
		loader.mu.Lock()
		loader.calls[hash]++
		loads, c := len(loader.calls), loader.cells[hash]
		loader.mu.Unlock()

		if loads == n {
			cancel()
		}
		if c == nil {
			return nil, ErrLazyRefNotFound
		}

		return cellWithLazyRefsFromCell(c, lazyLoad), nil
	}

	return cellWithLazyRefsFromCell(state, lazyLoad), loader
}

// Over a previous state read from a store the walk stops at the first cell it
// would have to load once the context has ended, where the reference stops at
// the first dfs_from that sees its token cancelled: the load that ended the
// context is the last one, wherever in the walk it falls, and the error names
// the interruption instead of passing for a verdict on the update.
func TestCompactMerkleUpdateApplyStopsOnContext(t *testing.T) {
	c := newCMUCancelCase(t)

	// None of these loads is the last one ahead of a multiple of the stride
	// resident cells are looked at with, so a walk that looked at its context
	// once per stride whatever the cell would go on loading after each of them.
	stops := []int{1, 37, 100, 130, 333, 450}
	for _, stopAt := range stops {
		if (stopAt+1)%compactApplyCancelStride == 0 || stopAt >= c.descents-1 {
			t.Fatalf("load %d of %d cannot tell a look per load from a look per stride", stopAt, c.descents-1)
		}
	}

	for name, apply := range map[string]func(ctx context.Context, from, update *Cell) (*Cell, error){
		"verified": ApplyCompactMerkleUpdate,
		"hinted":   ApplyCompactMerkleUpdateHinted,
		"any":      ApplyAnyMerkleUpdate,
	} {
		for _, stopAt := range stops {
			t.Run(fmt.Sprintf("%s/%d", name, stopAt), func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				from, loader := cancelAfterLoads(c.from, stopAt, cancel)

				root, err := apply(ctx, from, c.update)
				if root != nil {
					t.Fatal("an interrupted apply returned a root")
				}
				if !errors.Is(err, ErrMerkleUpdateCanceled) || !errors.Is(err, context.Canceled) {
					t.Fatalf("interrupted apply = %v, want ErrMerkleUpdateCanceled wrapping context.Canceled", err)
				}
				for _, class := range []error{
					ErrMerkleUpdateInvalid, ErrMerkleUpdateRootMismatch,
					ErrMerkleUpdateSourcePruned, ErrMerkleUpdateSourceLoad,
				} {
					if errors.Is(err, class) {
						t.Fatalf("interrupted apply is classified as %v: %v", class, err)
					}
				}
				// The load that ended the context still completes; nothing is
				// loaded after it.
				if loads := loader.loadCount(); loads != stopAt {
					t.Fatalf("the walk loaded %d more cells of %d after its context ended during load %d",
						loads-stopAt, c.descents-1, stopAt)
				}

				// The interrupted apply left nothing behind in the pooled
				// tables: the same update applies to the end right after it.
				done, err := apply(context.Background(), c.from, c.update)
				if err != nil {
					t.Fatalf("apply after an interrupted one: %v", err)
				}
				if done.HashKey() != c.to.HashKey() {
					t.Fatal("apply after an interrupted one produced another state")
				}
			})
		}
	}
}

// cmuCountingContext counts the looks an apply takes at its context.
type cmuCountingContext struct {
	context.Context
	looks int
}

func (c *cmuCountingContext) Err() error {
	c.looks++

	return c.Context.Err()
}

// The walk looks at its context ahead of every cell it has to load, which is
// what keeps a load from following the end of the context, and only once per
// stride while the cells are in memory, where a look per cell would be a
// visible share of the walk.
func TestCompactMerkleUpdateApplyLooksAtContextPerLoadOrStride(t *testing.T) {
	c := newCMUCancelCase(t)

	for name, tc := range map[string]struct {
		from *Cell
		want int
	}{
		// The root arrives loaded and is the first descent, which looks as the
		// start of a stride; every other descent is a load.
		"lazy": {from: newPreparedLoader(c.from).lazyRoot(c.from), want: c.descents},
		"resident": {
			from: c.from,
			want: (c.descents + compactApplyCancelStride - 1) / compactApplyCancelStride,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := &cmuCountingContext{Context: context.Background()}

			root, err := ApplyCompactMerkleUpdate(ctx, tc.from, c.update)
			if err != nil {
				t.Fatal(err)
			}
			if root.HashKey() != c.to.HashKey() {
				t.Fatal("apply produced another state")
			}
			if ctx.looks != tc.want {
				t.Fatalf("the walk looked at its context %d times over %d descents, want %d",
					ctx.looks, c.descents, tc.want)
			}
		})
	}
}

// A context that is over before the apply starts costs no load at all, and one
// that ends by its deadline is reported as a deadline.
func TestCompactMerkleUpdateApplyWithEndedContext(t *testing.T) {
	c := newCMUCancelCase(t)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, release := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer release()

	for name, tc := range map[string]struct {
		ctx  context.Context
		want error
	}{
		"cancelled": {cancelled, context.Canceled},
		"expired":   {expired, context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			loader := newPreparedLoader(c.from)
			_, err := ApplyCompactMerkleUpdate(tc.ctx, loader.lazyRoot(c.from), c.update)
			if !errors.Is(err, ErrMerkleUpdateCanceled) || !errors.Is(err, tc.want) {
				t.Fatalf("apply = %v, want ErrMerkleUpdateCanceled wrapping %v", err, tc.want)
			}
			if loads := loader.loadCount(); loads != 0 {
				t.Fatalf("an apply under an ended context loaded %d cells", loads)
			}
		})
	}

	// The checks that precede the walk keep their verdicts under an ended
	// context: they read the update and the root only, so nothing about them
	// can be interrupted and a malformed update is still a malformed update.
	other := newCMUDictCase(t, 50, 10, 2026121902)
	if _, err := ApplyCompactMerkleUpdate(cancelled, other.from, c.update); !errors.Is(err, ErrMerkleUpdateRootMismatch) {
		t.Fatalf("apply to another root under an ended context = %v, want ErrMerkleUpdateRootMismatch", err)
	}
}

// A context that can end but does not changes nothing: same root, same loads
// as under a context that cannot end.
func TestCompactMerkleUpdateApplyUnderLiveContext(t *testing.T) {
	c := newCMUCancelCase(t)

	plainLoader := newPreparedLoader(c.from)
	plain, err := ApplyCompactMerkleUpdate(context.Background(), plainLoader.lazyRoot(c.from), c.update)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	liveLoader := newPreparedLoader(c.from)
	live, err := ApplyCompactMerkleUpdate(ctx, liveLoader.lazyRoot(c.from), c.update)
	if err != nil {
		t.Fatal(err)
	}

	if plain.HashKey() != c.to.HashKey() || live.HashKey() != c.to.HashKey() {
		t.Fatal("apply produced another state")
	}
	if plainLoader.loadCount() != liveLoader.loadCount() || liveLoader.loadCount() != c.descents-1 {
		t.Fatalf("loads: %d without cancellation, %d with a live context, want %d",
			plainLoader.loadCount(), liveLoader.loadCount(), c.descents-1)
	}
}

// A MERKLE_UPDATE has no cancellation point: the reference gives its apply no
// token, and its walk is bounded by the proof the update carries.
func TestApplyAnyMerkleUpdateClassicIgnoresContext(t *testing.T) {
	c := newCMUCancelCase(t)
	classic, err := c.rs.CreateMerkleUpdate(c.to)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	root, err := ApplyAnyMerkleUpdate(ctx, c.from, classic)
	if err != nil {
		t.Fatalf("classic apply under an ended context: %v", err)
	}
	if root.HashKey() != c.to.HashKey() {
		t.Fatal("classic apply produced another state")
	}
}

// BenchmarkCompactMerkleUpdateApplyContext prices the cancellation check of
// the old-state walk on the transition BenchmarkCompactMerkleUpdateApply uses:
// the same apply under a context that cannot end, where the walk has no
// channel to poll, and under a live one that can, which is what a candidate
// validation passes.
func BenchmarkCompactMerkleUpdateApplyContext(b *testing.B) {
	c := newCMUBenchCase(b)
	want := c.to.HashKey()

	live, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()

	for _, parent := range []struct {
		name string
		from func() *Cell
	}{
		{"resident", func() *Cell { return c.from }},
		{"lazy", func() *Cell { return newPreparedLoaderShared(c.from).lazyRoot(c.from) }},
	} {
		for _, variant := range []struct {
			name  string
			apply func(ctx context.Context, from, update *Cell) (*Cell, error)
		}{
			{"compact", ApplyCompactMerkleUpdate},
			{"compact_hinted", ApplyCompactMerkleUpdateHinted},
		} {
			for _, mode := range []struct {
				name string
				ctx  context.Context
			}{
				{"background", context.Background()},
				{"live", live},
			} {
				b.Run(parent.name+"/"+variant.name+"/"+mode.name, func(b *testing.B) {
					b.ReportAllocs()
					for i := 0; i < b.N; i++ {
						root, err := variant.apply(mode.ctx, parent.from(), c.compact)
						if err != nil {
							b.Fatal(err)
						}
						if root.HashKey() != want {
							b.Fatal("wrong root")
						}
					}
				})
			}
		}
	}
}
