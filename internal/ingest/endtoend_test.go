package ingest

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

const (
	e2eDays     = 2
	e2eDumps    = 2 * time.Hour // a resync, as at RouteViews
	e2eFiles    = time.Hour     // an update file
	established = 6
	idle        = 1
)

// e2ePeers are the peers of the synthetic collector, one per kind of session;
// a case lists the first 3 to 5. The unlisted one is in the data too.
var (
	e2ePeers = []wirePeer{
		{key: mrt.PeerKey{Addr: netip.MustParseAddr("192.0.2.1"), ASN: 64501}, as2: true},
		{key: mrt.PeerKey{Addr: netip.MustParseAddr("192.0.2.2"), ASN: 4200000002}},
		{key: mrt.PeerKey{Addr: netip.MustParseAddr("2001:db8::3"), ASN: 64503}},
		{key: mrt.PeerKey{Addr: netip.MustParseAddr("192.0.2.4"), ASN: 64504}, addPath: true},
		{key: mrt.PeerKey{Addr: netip.MustParseAddr("192.0.2.5"), ASN: 64505}, as2: true, addPath: true},
	}
	e2eUnlisted = wirePeer{key: mrt.PeerKey{Addr: netip.MustParseAddr("192.0.2.9"), ASN: 64509}}

	// 30 prefixes, nested up to six deep, from a default route to host routes.
	e2ePrefixes = func() []netip.Prefix {
		var out []netip.Prefix
		for _, s := range []string{
			"0.0.0.0/0", "10.0.0.0/8", "10.0.0.0/9", "10.64.0.0/10", "10.1.0.0/16", "10.1.0.0/17", "10.1.2.0/23",
			"10.1.2.0/24", "10.1.3.0/24", "10.1.2.128/25", "10.1.2.129/32", "10.200.0.0/13", "192.0.2.0/24",
			"192.0.2.0/25", "192.0.2.128/26", "198.51.100.0/24", "198.51.100.64/27", "203.0.113.0/24",
			"203.0.113.0/28", "203.0.113.8/29", "203.0.113.12/30", "203.0.113.14/31", "203.0.113.15/32",
			"255.255.255.252/30",
			"2001:db8::/32", "2001:db8::/45", "2001:db8:1::/48", "2001:db8:1:2::/64", "2001:db8:1:2::3/128", "2002::/16",
		} {
			out = append(out, netip.MustParsePrefix(s))
		}
		return out
	}()
	// Few origins, so that peers often agree and often conflict.
	e2eOrigins = []uint32{64496, 64497, 4200000000, mrt.ASSetOrigin}
)

// e2eCase is a generated collector: its files as MRT bytes, and the records
// that were encoded into each.
type e2eCase struct {
	src    memSource
	listed []mrt.PeerKey
	dumps  map[string][]mrt.RIBEntry
	msgs   map[string][]wireMsg
	resets int // of a listed peer that announced something
}

// genE2E generates two days of a collector. rib is what each peer has told
// it so far, so a table dump holds what the records before it lead to, but for
// some drift: routes the collector has and the update files missed.
func genE2E(rt *rapid.T) *e2eCase {
	c := &e2eCase{dumps: map[string][]mrt.RIBEntry{}, msgs: map[string][]wireMsg{}}
	peers := append(slices.Clone(e2ePeers[:rapid.IntRange(3, len(e2ePeers)).Draw(rt, "peers")]), e2eUnlisted)
	for _, p := range peers[:len(peers)-1] {
		c.listed = append(c.listed, p.key)
	}
	origin := rapid.SampledFrom(e2eOrigins)
	prefix := rapid.IntRange(0, len(e2ePrefixes)-1)
	rib := make([][]uint32, len(peers))
	for slot := range rib {
		rib[slot] = make([]uint32, len(e2ePrefixes))
		for i := range rib[slot] {
			if rapid.IntRange(0, 2).Draw(rt, "in first dump") > 0 {
				rib[slot][i] = origin.Draw(rt, "origin")
			}
		}
	}

	addDump := func(at time.Time) {
		ts := uint32(at.Unix()) //nolint:gosec // 2026
		f := FileRef{Name: at.Format("2006.01/RIBS/rib.20060102.1504") + ".bz2", Start: at, Kind: KindRIB}
		for i, p := range e2ePrefixes {
			for slot, peer := range peers {
				if o := rib[slot][i]; o != 0 {
					c.dumps[f.Name] = append(c.dumps[f.Name], mrt.RIBEntry{T: ts, Peer: peer.key, Prefix: p, Origin: o, ASSet: o == mrt.ASSetOrigin})
				}
			}
		}
		c.src.add(f, encodeDump(ts, peers, e2ePrefixes, rib))
	}

	// apply adds m to a file and to the collector's table.
	apply := func(slot int, m wireMsg, file string) []byte {
		c.msgs[file] = append(c.msgs[file], m)
		ups, st := m.decoded()
		if st != nil && st.Old == established && st.New != established {
			if slot < len(c.listed) && slices.ContainsFunc(rib[slot], func(o uint32) bool { return o != 0 }) {
				c.resets++
			}
			clear(rib[slot])
		}
		for _, u := range ups {
			rib[slot][slices.Index(e2ePrefixes, u.Prefix)] = u.Origin // 0 for a withdrawal
		}
		return m.encode()
	}

	end := synthDay0.Add(e2eDays * 24 * time.Hour)
	for at := synthDay0; at.Before(end); at = at.Add(e2eFiles) {
		if at.Sub(synthDay0)%e2eDumps == 0 {
			if at.After(synthDay0) {
				for range rapid.IntRange(0, 3).Draw(rt, "drift") {
					slot := rapid.IntRange(0, len(peers)-1).Draw(rt, "peer")
					o := uint32(0)
					if rapid.Bool().Draw(rt, "announced") {
						o = origin.Draw(rt, "origin")
					}
					rib[slot][prefix.Draw(rt, "prefix")] = o
				}
			}
			addDump(at)
		}
		f := FileRef{Name: at.Format("2006.01/UPDATES/updates.20060102.1504") + ".bz2", Start: at, Kind: KindUpdates}
		var b []byte
		const span = uint32(e2eFiles / time.Second)
		start := uint32(at.Unix()) //nolint:gosec // 2026
		ts := start
		for range rapid.IntRange(0, 6).Draw(rt, "messages") {
			switch rapid.IntRange(0, 9).Draw(rt, "when") {
			case 0: // late: up to 3 s before the last record, maybe before the file
				ts -= min(ts-start+3, rapid.Uint32Range(0, 3).Draw(rt, "late"))
			case 1: // the file's last seconds, or past them
				ts = max(ts, start+span-2+rapid.Uint32Range(0, 4).Draw(rt, "spill"))
			case 2, 3: // the same second
			default:
				ts += rapid.Uint32Range(1, span/4).Draw(rt, "dt")
			}
			slot := rapid.IntRange(0, len(peers)-1).Draw(rt, "peer")
			m := wireMsg{t: ts, peer: peers[slot], et: rapid.Bool().Draw(rt, "et")}
			switch rapid.IntRange(0, 11).Draw(rt, "kind") {
			case 0: // session reset; often the peer comes back with a full table
				m.state, m.oldState, m.newState = true, established, idle
				b = append(b, apply(slot, m, f.Name)...)
				if !rapid.Bool().Draw(rt, "back") {
					continue
				}
				m.oldState, m.newState = 5, established
				b = append(b, apply(slot, m, f.Name)...)
				m = wireMsg{t: ts, peer: peers[slot], origin: origin.Draw(rt, "origin")}
				for i := rapid.IntRange(0, 2).Draw(rt, "first"); i < len(e2ePrefixes); i += 3 {
					m.add(e2ePrefixes[i], false)
				}
			case 1: // a state change that is not a reset
				m.state, m.oldState, m.newState = true, idle, 3
			default:
				m.origin = origin.Draw(rt, "origin")
				m.extended = rapid.Bool().Draw(rt, "extended")
				m.twoSeqs = rapid.Bool().Draw(rt, "two sequences")
				m.noise = rapid.Byte().Draw(rt, "noise")
				for range rapid.IntRange(1, 4).Draw(rt, "nlri") {
					m.add(e2ePrefixes[prefix.Draw(rt, "prefix")], rapid.IntRange(0, 2).Draw(rt, "withdraw") == 0)
				}
			}
			b = append(b, apply(slot, m, f.Name)...)
		}
		c.src.add(f, b)
	}
	return c
}

func (m *wireMsg) add(p netip.Prefix, withdraw bool) {
	l := &m.announce4
	switch v6 := p.Addr().Is6(); {
	case withdraw && v6:
		l = &m.withdraw6
	case withdraw:
		l = &m.withdraw4
	case v6:
		l = &m.announce6
	}
	*l = append(*l, p)
}

// checkDecoder decodes every file on its own and compares each decoded value
// with the generated one: the oracle below is built from what the decoder
// returned, so it could not tell a decoding mistake.
func (c *e2eCase) checkDecoder(ctx context.Context, rt *rapid.T) {
	for _, f := range c.src.files {
		r := bytes.NewReader(c.src.data[f.Name])
		if f.Kind == KindRIB {
			var got []mrt.RIBEntry
			st, err := mrt.ReadRIB(ctx, r, func(e mrt.RIBEntry) error { got = append(got, e); return nil })
			if err != nil || st.Errors+st.Skipped > 0 || !slices.Equal(got, c.dumps[f.Name]) {
				rt.Fatalf("%s: %v, %+v: decoded\n%v\ngenerated\n%v", f.Name, err, st, got, c.dumps[f.Name])
			}
			continue
		}
		type value struct {
			up mrt.Update
			st mrt.StateChange
		}
		var got, want []value
		for _, m := range c.msgs[f.Name] {
			ups, sc := m.decoded()
			if sc != nil {
				want = append(want, value{st: *sc})
			}
			for _, u := range ups {
				want = append(want, value{up: u})
			}
		}
		st, err := mrt.ReadUpdates(ctx, r,
			func(u mrt.Update) error { got = append(got, value{up: u}); return nil },
			func(s mrt.StateChange) error { got = append(got, value{st: s}); return nil })
		if err != nil || st.Errors+st.Skipped > 0 || st.Records != len(c.msgs[f.Name]) || !slices.Equal(got, want) {
			rt.Fatalf("%s: %v, %+v: decoded\n%+v\ngenerated\n%+v", f.Name, err, st, got, want)
		}
	}
}

// reduceDirect feeds the generated records, never encoded, to a reducer one
// file after another: what the pipeline's Changes must be.
func (c *e2eCase) reduceDirect(rt *rapid.T) (changes []reduce.Change, resyncs int) {
	red, err := reduce.New(c.listed, reduce.NewInterner(), func(ch reduce.Change) { changes = append(changes, ch) })
	if err != nil {
		rt.Fatal(err)
	}
	for i, f := range c.src.files {
		dump := func(yield func(mrt.RIBEntry) error) error {
			for _, e := range c.dumps[f.Name] {
				if err := yield(e); err != nil {
					return err
				}
			}
			return nil
		}
		ts := uint32(f.Start.Unix()) //nolint:gosec // 2026
		switch {
		case i == 0:
			err = red.InitFromRIB(ts, dump)
		case f.Kind == KindRIB:
			var d reduce.Drift
			d, err = red.Resync(ts, dump)
			resyncs += min(1, d.OnlyDump+d.OnlyState+d.Differ)
		}
		if err != nil {
			rt.Fatal(err)
		}
		for _, m := range c.msgs[f.Name] {
			ups, sc := m.decoded()
			if sc != nil {
				red.ApplyState(*sc)
			}
			for _, u := range ups {
				red.ApplyUpdate(u)
			}
		}
		red.Seal()
	}
	return changes, resyncs
}

// e2eQueries are the window's edges for every prefix, every change's second
// and the ones around it, for the first and last address of its prefix, and
// some random ones (indextest: also just outside a prefix, and IPv4-mapped).
func e2eQueries(rt *rapid.T, ic indextest.Case) []oracle.Query {
	var qs []oracle.Query
	last := func(p netip.Prefix) netip.Addr {
		b := p.Addr().AsSlice()
		for bit := p.Bits(); bit < 8*len(b); bit++ {
			b[bit/8] |= 0x80 >> (bit % 8)
		}
		a, _ := netip.AddrFromSlice(b)
		return a
	}
	for _, p := range ic.Prefixes {
		qs = append(qs, oracle.Query{IP: p.Addr(), T: ic.Base}, oracle.Query{IP: last(p), T: ic.End - 1})
	}
	for _, c := range ic.Changes {
		for d := int64(-1); d <= 1; d++ {
			if t := int64(c.T) + d; t >= ic.Base && t < ic.End {
				qs = append(qs, oracle.Query{IP: c.Prefix.Addr(), T: t}, oracle.Query{IP: last(c.Prefix), T: t})
			}
		}
	}
	return append(qs, indextest.Queries(ic).Draw(rt, "queries")...)
}

// TestProp_EndToEnd: MRT bytes in, right answers out. A generated collector
// (3 to 5 listed peers and an unlisted one, 30 prefixes, two days, a table dump
// at the start and every 2 hours) goes through the ingest run's own path, that
// is decoder, concurrent pipeline and reducer, then Build. The decoder must
// return exactly the generated records, the pipeline must lead to the Changes
// that the same records give a reducer directly, the index must pass Validate,
// and every query, at and around every change included, must get the answer of
// the oracle built from the same Changes.
func TestProp_EndToEnd(t *testing.T) {
	testutil.NoLeaks(t)
	ctx := t.Context()
	// What the generated cases reached, so that the test cannot pass by
	// generating nothing of interest.
	reached := map[string]int{}
	cases, queries := 0, 0
	rapid.Check(t, func(rt *rapid.T) {
		c := genE2E(rt)
		c.checkDecoder(ctx, rt)

		cfg := testConfig(c.listed, e2eDays, day(e2eDays))
		cfg.UpdateEvery = e2eFiles
		cfg.Pipeline = PipelineConfig{Decoders: rapid.IntRange(1, 4).Draw(rt, "decoders"), Downloaders: 2}
		r := &run{cfg: &cfg}
		red, err := reduce.New(cfg.Peers, reduce.NewInterner(), r.collect)
		if err != nil {
			rt.Fatal(err)
		}
		r.red = red
		if err := r.apply(ctx, &c.src, c.src.files, true); err != nil {
			rt.Fatal(err)
		}
		state := r.finish(c.src.files)
		direct, resyncs := c.reduceDirect(rt)
		if !slices.Equal(r.changes, direct) {
			rt.Fatalf("changes from the bytes\n%v\nfrom the records\n%v", r.changes, direct)
		}

		base, end := day(0).Unix(), day(e2eDays).Unix()
		changes, _ := splitAt(r.changes, end) // the rest is the next generation's
		ix, err := index.Build(base, end, changes, state.Sets, r.gaps(day(0), day(e2eDays), nil))
		if err != nil {
			rt.Fatal(err)
		}
		if err := ix.Validate(); err != nil {
			rt.Fatal(err)
		}
		if len(ix.Gaps) != 0 {
			rt.Fatalf("coverage gaps %v with every file whole", ix.Gaps)
		}

		ic := indextest.Case{Base: base, End: end, Prefixes: e2ePrefixes, Sets: state.Sets, Changes: changes}
		qs := e2eQueries(rt, ic)
		answers, err := oracle.LookupBatch(ctx, oracle.FromChanges(end, changes), qs, 1)
		if err != nil {
			rt.Fatal(err)
		}
		for i, q := range qs {
			got, err := ix.Lookup(q.IP, q.T)
			if err != nil {
				rt.Fatalf("%v: %v", q, err)
			}
			a := answers[i]
			want := index.Result{Found: a.Found, Prefix: a.Prefix, Since: a.Since, Until: a.End, PeersSeen: a.PeersSeen}
			if a.Found {
				want.Origins = state.Sets[a.Set]
			}
			if !reflect.DeepEqual(got, want) {
				rt.Fatalf("%v: index %+v, oracle %+v", q, got, want)
			}
			switch {
			case !a.Found:
				reached["query: not found"]++
			case a.Since == q.T && q.T > base:
				reached["query: at the second of a change"]++
			case a.End == q.T+1 && q.T+1 < end:
				reached["query: the second before a change"]++
			}
			if a.Found && a.Prefix.Bits() < longest(ic.Prefixes, q.IP) {
				reached["query: a shorter prefix answers, the longest is withdrawn"]++
			}
			if len(want.Origins) > 1 {
				reached["query: conflicting origins"]++
			}
			if slices.Contains(want.Origins, mrt.ASSetOrigin) {
				reached["query: an AS_SET origin"]++
			}
		}
		for _, q := range []oracle.Query{{IP: e2ePrefixes[1].Addr(), T: base - 1}, {IP: e2ePrefixes[1].Addr(), T: end}} {
			if _, err := ix.Lookup(q.IP, q.T); !errors.Is(err, index.ErrOutsideWindow) {
				rt.Fatalf("%v: %v, want ErrOutsideWindow", q, err)
			}
		}

		cases++
		queries += len(qs)
		reached["input: session resets"] += c.resets
		reached["input: resyncs that changed something"] += resyncs
		for _, ms := range c.msgs {
			for _, m := range ms {
				switch {
				case m.state:
				case len(m.withdraw6)+len(m.announce6) == 0:
					reached["input: UPDATEs of IPv4 prefixes only (read in place)"]++
				case len(m.withdraw4)+len(m.announce4) > 0:
					reached["input: UPDATEs of both families"]++
				}
				if len(m.withdraw4) > 0 && len(m.announce4) > 0 {
					reached["input: UPDATEs that withdraw and announce"]++
				}
			}
		}
	})
	if t.Failed() {
		return
	}
	t.Logf("%d cases, %d queries, 0 mismatches", cases, queries)
	for _, what := range []string{
		"input: session resets", "input: resyncs that changed something",
		"input: UPDATEs of IPv4 prefixes only (read in place)", "input: UPDATEs of both families",
		"input: UPDATEs that withdraw and announce",
		"query: not found", "query: at the second of a change", "query: the second before a change",
		"query: a shorter prefix answers, the longest is withdrawn", "query: conflicting origins", "query: an AS_SET origin",
	} {
		t.Logf("%9d %s", reached[what], what)
		if reached[what] == 0 && cases >= 20 {
			t.Errorf("no case reached: %s", what)
		}
	}
}

// longest is the length of the longest of prefixes that contains ip, -1 if
// none does.
func longest(prefixes []netip.Prefix, ip netip.Addr) int {
	best := -1
	for _, p := range prefixes {
		if p.Contains(ip.Unmap()) {
			best = max(best, p.Bits())
		}
	}
	return best
}
