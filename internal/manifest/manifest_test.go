package manifest

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

func genRef(gen uint64) GenRef {
	return GenRef{
		Gen:       gen,
		Segment:   SegmentName("test", gen, [32]byte{byte(gen)}), //nolint:gosec // small test generations
		State:     StateName("test", gen, [32]byte{byte(gen)}),   //nolint:gosec // small test generations
		CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
}

func sample(gen uint64, tag string) Manifest {
	m := Manifest{Schema: Schema, Collector: "route-views2", Peers: []string{"192.0.2.1 AS64496"}, WindowDays: 28,
		Current: genRef(gen), CodeVersion: tag}
	for g := gen - 1; g >= 1 && len(m.Previous) < MaxPrevious; g-- {
		m.Previous = append(m.Previous, genRef(g))
	}
	return m
}

func TestValidate(t *testing.T) {
	if err := sample(3, "").Validate(); err != nil {
		t.Fatal(err)
	}
	broken := sample(3, "")
	broken.Previous[0].Gen = 1 // skips 2
	if err := broken.Validate(); !errors.Is(err, ErrInvalid) {
		t.Errorf("broken chain: %v", err)
	}
	long := sample(5, "")
	long.Previous = append(long.Previous, genRef(2))
	if err := long.Validate(); !errors.Is(err, ErrInvalid) {
		t.Errorf("3 previous: %v", err)
	}
	if err := (Manifest{Schema: Schema, WindowDays: 28}).Validate(); !errors.Is(err, ErrInvalid) {
		t.Errorf("no current: %v", err)
	}
}

func TestNames(t *testing.T) {
	sum := [32]byte{0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x67}
	if got := SegmentName("prod", 7, sum); got != "segments/prod/gen-00000007-abcdef012345.rrwd" {
		t.Error(got)
	}
	if got := StateName("prod", 7, sum); got != "state/prod/state-gen-00000007-abcdef012345.bin" {
		t.Error(got)
	}
}

func TestCommitDir(t *testing.T) {
	st, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runCommitContract(t, st)
}

// runCommitContract checks Read, Commit and the race on a real store.
func runCommitContract(t *testing.T, st store.Store) {
	t.Helper()
	ctx := t.Context()
	name := Name("test")
	m, g, err := Read(ctx, st, name)
	if err != nil || g != 0 || m.Current.Gen != 0 {
		t.Fatalf("missing manifest: %+v at %d, %v", m, g, err)
	}

	one := sample(1, "a")
	if err := Commit(ctx, st, name, one, 0); err != nil {
		t.Fatal(err)
	}
	// A retry of the same commit (its response lost) succeeds.
	if err := Commit(ctx, st, name, one, 0); err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	// A different manifest at the same expected generation does not.
	if err := Commit(ctx, st, name, sample(1, "b"), 0); !errors.Is(err, store.ErrPrecondition) {
		t.Fatalf("stale commit: %v", err)
	}
	got, g1, err := Read(ctx, st, name)
	if err != nil || got.CodeVersion != "a" || g1 == 0 {
		t.Fatalf("read back: %+v at %d, %v", got, g1, err)
	}

	// Two writers from the same generation: exactly one wins.
	const writers = 2
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() { errs[i] = Commit(ctx, st, name, sample(2, fmt.Sprint("w", i)), g1) })
	}
	wg.Wait()
	wins, lost := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, store.ErrPrecondition):
			lost++
		default:
			t.Fatalf("race: %v", err)
		}
	}
	if wins != 1 || lost != 1 {
		t.Fatalf("race: %d won, %d lost: %v", wins, lost, errs)
	}
	got, _, err = Read(ctx, st, name)
	if err != nil || got.Current.Gen != 2 || len(got.Previous) != 1 {
		t.Fatalf("after race: %+v, %v", got, err)
	}

	// A broken chain is refused before it is written.
	broken := sample(3, "c")
	broken.Previous[0].Gen = 1
	if err := Commit(ctx, st, name, broken, 0); !errors.Is(err, ErrInvalid) {
		t.Fatalf("broken chain: %v", err)
	}
}
