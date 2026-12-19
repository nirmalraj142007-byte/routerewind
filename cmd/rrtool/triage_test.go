package main

import (
	"testing"

	"github.com/nirmalraj142007-byte/routerewind/internal/detect"
)

// The registered thresholds of propose v2, at their boundaries. The top of
// v2.3 is novel and unrelated, so every case here is too.
func TestProposeThresholds(t *testing.T) {
	top := func(mod func(*evidence)) evidence {
		e := evidence{NewOrigins: []uint32{64500}, ChildOrigins: []uint32{64500}, AncOrigins: []uint32{64501},
			Ancestor: "10.0.0.0/16", Novel: true, DurationS: 3600}
		mod(&e)
		return e
	}
	for _, c := range []struct {
		name string
		e    evidence
		want string
	}{
		{"transient", top(func(e *evidence) { e.DurationS = triageTransientS - 1 }), "transient (unknown)"},
		{"transient beats serial", top(func(e *evidence) { e.DurationS = 30; e.SerialCovers = 9 }), "transient (unknown)"},
		{"not transient at the bound", top(func(e *evidence) { e.DurationS = triageTransientS }), "possible leak or hijack"},
		{"serial short", top(func(e *evidence) { e.SerialCovers = triageSerialCovers }), "DDoS scrubbing or mitigation"},
		{"serial too few covers", top(func(e *evidence) { e.SerialCovers = triageSerialCovers - 1 }), "possible leak or hijack"},
		{"serial but long", top(func(e *evidence) { e.SerialCovers = 5; e.DurationS = triageShortS }), "possible leak or hijack"},
		{"leased", top(func(e *evidence) { e.CoverFanout = triageLeaseFanout; e.DurationS = triageLeaseS }), "sub-allocated or leased space"},
		{"leased too short", top(func(e *evidence) { e.CoverFanout = 9; e.DurationS = triageLeaseS - 1 }), "possible leak or hijack"},
		{"leased too few origins", top(func(e *evidence) { e.CoverFanout = triageLeaseFanout - 1; e.DurationS = triageLeaseS }), "possible leak or hijack"},
		{"not novel", top(func(e *evidence) { e.Novel = false }), "unknown"},
	} {
		if got, reason := propose(c.e, map[uint32]int{64500: 10}); got != c.want || reason == "" {
			t.Errorf("%s: %q (%s), want %q", c.name, got, reason, c.want)
		}
	}
}

func TestTriageSignals(t *testing.T) {
	unrelated := detect.V2{}
	linked := detect.V2{Outside: true}
	in := []detect.Conflict{
		{Ancestor: 1, AncSet: 10, Start: 0, End: 60},                // origin 7, short, cover set 10
		{Ancestor: 2, AncSet: 11, Start: 0, End: 60},                // origin 7, short, cover set 11
		{Ancestor: 2, AncSet: 11, Start: 0, End: triageShortS},      // origin 7, not short
		{Ancestor: 2, AncSet: 11, Start: 0, End: 10 * triageShortS}, // origin 8 under cover 2
		{Ancestor: 2, AncSet: 11, Start: 0, End: 10 * triageShortS}, // origin 9 under cover 2, related
	}
	f := []detect.V2{unrelated, unrelated, unrelated, unrelated, linked}
	newOf := [][]uint32{{7}, {7}, {7}, {8}, {9}}
	serial, fanout := triageSignals(in, f, newOf)
	if serial[7] != 2 || serial[8] != 0 {
		t.Errorf("serial = %v, want 7:2 and none for 8", serial)
	}
	if fanout[2] != 2 || fanout[1] != 1 { // cover 2: origins 7 and 8 (9 is related)
		t.Errorf("fanout = %v, want 2:2 1:1", fanout)
	}
}
