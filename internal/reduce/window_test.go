package reduce

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

func clock(hhmm string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", "2026-11-28 "+hhmm)
	if err != nil {
		panic(err)
	}
	return t
}

func grid(from, to string, step time.Duration) []time.Time {
	var ts []time.Time
	for t := clock(from); !t.After(clock(to)); t = t.Add(step) {
		ts = append(ts, t)
	}
	return ts
}

func TestWindow(t *testing.T) {
	ribs := grid("00:00", "22:00", 2*time.Hour)
	upds := grid("00:00", "23:45", 15*time.Minute)
	slices.Reverse(ribs) // input order must not matter
	slices.Reverse(upds)

	tests := []struct {
		name, from, to   string
		init, first, end string
		n                int
	}{
		{"mid-file start", "10:07", "14:00", "12:00", "12:00", "13:45", 8},
		{"start on a dump", "10:00", "12:00", "10:00", "10:00", "11:45", 8},
		{"end mid-file", "10:00", "10:20", "10:00", "10:00", "10:15", 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			init, files, err := Window(clock(tc.from), clock(tc.to), ribs, upds)
			if err != nil {
				t.Fatal(err)
			}
			if !init.Equal(clock(tc.init)) {
				t.Errorf("initDump = %v, want %s", init, tc.init)
			}
			if len(files) != tc.n || !files[0].Equal(clock(tc.first)) || !files[len(files)-1].Equal(clock(tc.end)) {
				t.Errorf("files = %v", files)
			}
			if !slices.IsSortedFunc(files, time.Time.Compare) {
				t.Errorf("files not in time order: %v", files)
			}
		})
	}

	if _, _, err := Window(clock("22:01"), clock("23:59"), ribs, upds); !errors.Is(err, ErrNoDump) {
		t.Errorf("no dump left: err = %v, want ErrNoDump", err)
	}
	if _, _, err := Window(clock("10:07"), clock("12:00"), ribs, upds); !errors.Is(err, ErrNoDump) {
		t.Errorf("first dump at the window end: err = %v, want ErrNoDump", err)
	}
	if _, _, err := Window(clock("10:00"), clock("10:00"), ribs, upds); err == nil {
		t.Error("empty window: want error")
	}
}

// TestWindowMidFileStart runs a synthetic window whose start falls mid-file:
// each update file holds records one second before its start, at its start
// and one second before its end, each with its own origin.
func TestWindowMidFileStart(t *testing.T) {
	from, to := clock("10:07"), clock("12:30")
	initDump, files, err := Window(from, to, grid("00:00", "22:00", 2*time.Hour), grid("00:00", "23:45", 15*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	r, _, got := newTestReducer(t, tp1)
	sec := func(ts time.Time) uint32 { return uint32(ts.Unix()) } //nolint:gosec // 2026 fits uint32
	dump := sec(initDump)
	r.InitFromRIB(dump, []mrt.RIBEntry{ribEntry(tp1, pfx1, 7)})
	for i, f := range files {
		base := uint32(1000 + 10*i) //nolint:gosec // small test index
		for k, at := range []uint32{sec(f) - 1, sec(f), sec(f.Add(15*time.Minute)) - 1} {
			if InWindow(at, initDump, to) {
				r.ApplyUpdate(announce(at, tp1, pfx1, base+uint32(k))) //nolint:gosec // k < 3
			}
		}
	}
	r.Flush()
	var ts []uint32
	for _, c := range *got {
		if c.T < dump || c.T >= sec(to) {
			t.Errorf("change outside the window: %+v", c)
		}
		ts = append(ts, c.T)
	}
	// 12:00 (baseline and same-second record collapsed), 12:14:59, 12:15, 12:29:59.
	if want := []uint32{dump, dump + 899, dump + 900, dump + 1799}; !slices.Equal(ts, want) {
		t.Errorf("change times = %v, want %v", ts, want)
	}
	if set := r.in.Set((*got)[0].Set); !slices.Equal(set, []uint32{1001}) {
		t.Errorf("set at 12:00 = %v, want the last state [1001]", set)
	}
}
