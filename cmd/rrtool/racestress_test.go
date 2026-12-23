package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// The harness counts no mismatch on right answers and counts every lookup on
// wrong ones: zero mismatches in a long run means something.
func TestSwapStress(t *testing.T) {
	testutil.NoLeaks(t)
	in := smallInput()
	gens, qs, err := stressGens(t.Context(), in, 2_000, 1)
	if err != nil {
		t.Fatal(err)
	}
	differ := 0
	for i := range qs {
		if gens[0].inside[i] != gens[1].inside[i] || gens[0].want[i] != gens[1].want[i] {
			differ++
		}
	}
	if differ < len(qs)/2 {
		t.Errorf("the generations answer only %d of %d queries differently: a stale answer could pass", differ, len(qs))
	}
	res, err := swapStress(t.Context(), gens, qs, in.Sets, 8, time.Millisecond, 50*time.Millisecond)
	if err != nil || res.mismatches != 0 || res.lookups < 8*requestSize {
		t.Fatalf("%+v, %v: want no mismatch", res, err)
	}

	for _, g := range gens { // the oracle now says the opposite for every query
		for i := range g.inside {
			if g.want[i].Found = !g.want[i].Found; !g.inside[i] {
				g.inside[i] = true
			}
		}
	}
	res, err = swapStress(t.Context(), gens, qs, in.Sets, 8, time.Millisecond, 10*time.Millisecond)
	if err != nil || res.mismatches != res.lookups || res.lookups == 0 || len(res.examples) == 0 {
		t.Fatalf("%d of %d lookups counted as mismatches against wrong answers, %v", res.mismatches, res.lookups, err)
	}
}

func TestRaceStressCommand(t *testing.T) {
	testutil.NoLeaks(t)
	dir, _ := prepare(t)
	out := t.TempDir()
	var stdout strings.Builder
	err := run(t.Context(), []string{"racestress", "-dir", dir, "-out", out, "-size", "2d", "-dur", "50ms", "-swap", "1ms", "-readers", "4", "-n", "500"},
		&stdout, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if !raceEnabled {
		if err == nil || !strings.Contains(err.Error(), "-race") {
			t.Fatalf("without -race: %v, want a refusal", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(out, "raw", "concurrency", "*-racestress-local.txt"))
	if err != nil || len(files) != 1 {
		t.Fatalf("files %v, %v", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != stdout.String() || !strings.Contains(string(b), "\nmismatches=0\ndata_races=0\n") {
		t.Fatalf("wrote\n%s\nprinted\n%s", b, stdout.String())
	}
}

func TestRaceStressFlags(t *testing.T) {
	for _, args := range [][]string{{"-dur", "0s"}, {"-swap", "0s"}, {"-readers", "0"}, {"-n", "0"}, {"-size", "x"}, {"extra"}} {
		if _, err := parseRaceStressFlags(args); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}
