package index_test

import (
	"net/netip"
	"slices"
	"testing"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// trimmed is the change stream of [cutoff, end) built without Merge: per
// prefix, the set it has at cutoff (a Change at cutoff, Set 0 included so the
// prefix is kept) and its changes after cutoff.
func trimmed(changes []reduce.Change, cutoff int64) []reduce.Change {
	var order []netip.Prefix
	at := make(map[netip.Prefix]reduce.Change)
	var after []reduce.Change
	for _, c := range changes {
		if _, ok := at[c.Prefix]; !ok {
			order = append(order, c.Prefix)
			at[c.Prefix] = reduce.Change{}
		}
		if int64(c.T) <= cutoff {
			if c.Set != at[c.Prefix].Set { // a repeat keeps the first's PeersSeen
				at[c.Prefix] = c
			}
		} else {
			after = append(after, c)
		}
	}
	out := make([]reduce.Change, 0, len(order)+len(after))
	for _, p := range order {
		out = append(out, reduce.Change{T: uint32(cutoff), Prefix: p, Set: at[p].Set, PeersSeen: at[p].PeersSeen}) //nolint:gosec // test window
	}
	return append(out, after...)
}

func TestProp_MergeEqualsBuild(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		c := indextest.Cases().Draw(rt, "case")
		split := rapid.Int64Range(c.Base, c.End).Draw(rt, "split")
		cutoff := rapid.Int64Range(c.Base, c.End-1).Draw(rt, "cutoff")
		var a, b []reduce.Change
		need := 1
		for _, ch := range c.Changes {
			if int64(ch.T) < split {
				a = append(a, ch)
				need = max(need, int(ch.Set)+1)
			} else {
				b = append(b, ch)
			}
		}
		// The old generation knew only the sets its changes used.
		old, err := index.Build(c.Base, max(split, c.Base+1), a, c.Sets[:need], nil)
		if err != nil {
			rt.Fatal(err)
		}
		merged, err := index.Merge(old, b, c.Sets, nil, cutoff, c.End)
		if err != nil {
			rt.Fatal(err)
		}
		full, err := index.Build(c.Base, c.End, c.Changes, c.Sets, nil)
		if err != nil {
			rt.Fatal(err)
		}
		// The same bytes as an index built straight at cutoff.
		direct, err := index.Build(cutoff, c.End, trimmed(c.Changes, cutoff), c.Sets, nil)
		if err != nil {
			rt.Fatal(err)
		}
		for name, ix := range map[string]*index.Index{"old": old, "merged": merged, "full": full, "direct": direct} {
			if err := ix.Validate(); err != nil {
				rt.Fatalf("%s: %v", name, err)
			}
		}
		if merged.SHA256() != direct.SHA256() {
			rt.Fatalf("merge %x != build at cutoff %x", merged.SHA256(), direct.SHA256())
		}
		if err := merged.CheckForest(); err != nil {
			rt.Fatal(err)
		}
		if !slices.Equal(merged.Parent, direct.Parent) {
			rt.Fatalf("parent %v != %v", merged.Parent, direct.Parent)
		}

		// Every query in [cutoff, end) answers as the full build and the
		// oracle do, with Since clamped to the new window.
		iv := oracle.FromChanges(c.End, c.Changes)
		for _, q := range indextest.Queries(c).Draw(rt, "queries") {
			q.T = max(q.T, cutoff)
			got, err := merged.Lookup(q.IP, q.T)
			if err != nil {
				rt.Fatalf("%v: %v", q, err)
			}
			want, err := full.Lookup(q.IP, q.T)
			if err != nil {
				rt.Fatalf("%v: %v", q, err)
			}
			if want.Found {
				want.Since = max(want.Since, cutoff)
			}
			if got.Found != want.Found || got.Prefix != want.Prefix || got.Since != want.Since ||
				got.Until != want.Until || got.PeersSeen != want.PeersSeen || !slices.Equal(got.Origins, want.Origins) {
				rt.Fatalf("%v: merge %+v, build %+v", q, got, want)
			}
			o := oracle.Lookup(iv, q)
			if o.Found {
				o.Since = max(o.Since, cutoff)
			}
			if !same(got, o, c.Sets) {
				rt.Fatalf("%v: merge %+v, oracle %+v", q, got, o)
			}
		}
	})
}

func TestMergeRejectsEarlierChange(t *testing.T) {
	p := netip.MustParsePrefix("10.0.0.0/8")
	sets := indextest.Sets()
	old, err := index.Build(100, 200, []reduce.Change{{T: 150, Prefix: p, Set: 1}}, sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []uint32{120, 150} {
		if _, err := index.Merge(old, []reduce.Change{{T: tt, Prefix: p, Set: 2}}, sets, nil, 100, 300); err == nil {
			t.Errorf("change at %d after an event at 150: no error", tt)
		}
	}
	if _, err := index.Merge(old, nil, sets[:1], nil, 100, 300); err == nil {
		t.Error("a set table shorter than the old one: no error")
	}
}

func TestMergeBaselineAtCutoff(t *testing.T) {
	p := netip.MustParsePrefix("10.0.0.0/8")
	q := netip.MustParsePrefix("192.0.2.0/24")
	sets := indextest.Sets()
	old, err := index.Build(100, 200, []reduce.Change{
		{T: 110, Prefix: p, Set: 1}, {T: 120, Prefix: q, Set: 2}, {T: 130, Prefix: p, Set: 3}, {T: 140, Prefix: q, Set: 0},
	}, sets, nil)
	if err != nil {
		t.Fatal(err)
	}
	ix, err := index.Merge(old, []reduce.Change{{T: 210, Prefix: p, Set: 3}, {T: 220, Prefix: p, Set: 1}}, sets, nil, 150, 300)
	if err != nil {
		t.Fatal(err)
	}
	// p: baseline set 3 at 150, the repeat at 210 dropped, set 1 at 220.
	// q: withdrawn before the cutoff, kept with no events.
	want := []index.Event{{T: 0, Set: 3}, {T: 70, Set: 1}}
	if ix.Base != 150 || ix.End != 300 || !slices.Equal(ix.Ev, want) || !slices.Equal(ix.Off, []uint32{0, 2, 2}) {
		t.Fatalf("base %d end %d off %v ev %v", ix.Base, ix.End, ix.Off, ix.Ev)
	}
}
