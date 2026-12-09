package segment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// tb is what the helpers here need of a *testing.T, *testing.F or *rapid.T.
type tb interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

// op is one input record of a reducer: an update, a session state change, or
// a table dump to resync with.
type op struct {
	t      uint32
	kind   int // opUpdate, opState, opResync
	update mrt.Update
	state  mrt.StateChange
	dump   []mrt.RIBEntry
}

const (
	opUpdate = iota
	opState
	opResync
)

func (o op) apply(t tb, r *reduce.Reducer) {
	switch o.kind {
	case opUpdate:
		r.ApplyUpdate(o.update)
	case opState:
		r.ApplyState(o.state)
	case opResync:
		if _, err := r.Resync(o.t, dumpOf(o.dump)); err != nil {
			t.Fatal(err)
		}
	}
}

func dumpOf(entries []mrt.RIBEntry) reduce.Dump {
	return func(yield func(mrt.RIBEntry) error) error {
		for _, e := range entries {
			if err := yield(e); err != nil {
				return err
			}
		}
		return nil
	}
}

// stream is a reducer input: peers, an optional initial table dump, and
// records in time order (several may share a second).
type stream struct {
	peers    []mrt.PeerKey
	initAt   uint32
	init     []mrt.RIBEntry // nil: no initial dump
	ops      []op
	unlisted mrt.PeerKey
}

var (
	streamPrefixes = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("10.1.0.0/16"),
		netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.128/25"), netip.MustParsePrefix("0.0.0.0/0"),
		netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2001:db8:1::/48"),
	}
	streamOrigins = []uint32{64496, 64497, 64498, 4200000000, mrt.ASSetOrigin}
	streamPeers   = []mrt.PeerKey{
		{Addr: netip.MustParseAddr("192.0.2.1"), ASN: 64501},
		{Addr: netip.MustParseAddr("2001:db8::2"), ASN: 64502},
		{Addr: netip.MustParseAddr("192.0.2.3"), ASN: 4200000003},
		{Addr: netip.MustParseAddr("::ffff:192.0.2.4"), ASN: 64504},
		{Addr: netip.MustParseAddr("192.0.2.5"), ASN: 64505},
	}
)

func streams() *rapid.Generator[stream] {
	return rapid.Custom(func(t *rapid.T) stream {
		peers := rapid.Permutation(streamPeers).Draw(t, "peers")
		s := stream{peers: peers[:rapid.IntRange(1, len(peers)-1).Draw(t, "npeers")], unlisted: peers[len(peers)-1]}
		peer := func() mrt.PeerKey {
			if rapid.IntRange(0, 9).Draw(t, "unlisted") == 0 {
				return s.unlisted
			}
			return rapid.SampledFrom(s.peers).Draw(t, "peer")
		}
		entries := func() []mrt.RIBEntry {
			var es []mrt.RIBEntry
			for range rapid.IntRange(0, 12).Draw(t, "entries") {
				es = append(es, mrt.RIBEntry{
					Peer: peer(), Prefix: rapid.SampledFrom(streamPrefixes).Draw(t, "prefix"),
					Origin: rapid.SampledFrom(streamOrigins).Draw(t, "origin"),
				})
			}
			return es
		}
		now := rapid.Uint32Range(0, 1<<20).Draw(t, "start")
		if rapid.Bool().Draw(t, "init") {
			s.initAt, s.init = now, entries()
		}
		for range rapid.IntRange(0, 120).Draw(t, "ops") {
			now += uint32(rapid.IntRange(0, 3).Draw(t, "dt")) //nolint:gosec // 0..3
			o := op{t: now}
			switch k := rapid.IntRange(0, 19).Draw(t, "kind"); {
			case k < 15:
				o.kind = opUpdate
				o.update = mrt.Update{
					T: now, Peer: peer(), Prefix: rapid.SampledFrom(streamPrefixes).Draw(t, "prefix"),
					Origin: rapid.SampledFrom(streamOrigins).Draw(t, "origin"), Withdraw: rapid.IntRange(0, 3).Draw(t, "withdraw") == 0,
				}
			case k < 18:
				o.kind = opState
				o.state = mrt.StateChange{T: now, Peer: peer(), Old: uint16(rapid.IntRange(1, 6).Draw(t, "old")), New: uint16(rapid.IntRange(1, 6).Draw(t, "new"))} //nolint:gosec // 1..6
			default:
				o.kind = opResync
				o.dump = entries()
			}
			s.ops = append(s.ops, o)
		}
		return s
	})
}

// start makes a reducer for s and applies its initial dump.
func (s stream) start(t tb, emit func(reduce.Change)) (*reduce.Reducer, *reduce.Interner) {
	in := reduce.NewInterner()
	r, err := reduce.New(s.peers, in, emit)
	if err != nil {
		t.Fatal(err)
	}
	if s.init != nil {
		if err := r.InitFromRIB(s.initAt, dumpOf(s.init)); err != nil {
			t.Fatal(err)
		}
	}
	return r, in
}

func sameState(a, b *reduce.State) error {
	switch {
	case !slices.Equal(a.Peers, b.Peers):
		return fmt.Errorf("peers %v, %v", a.Peers, b.Peers)
	case !slices.Equal(a.PeerUp, b.PeerUp):
		return fmt.Errorf("peer_up %v, %v", a.PeerUp, b.PeerUp)
	case !slices.Equal(a.Prefixes, b.Prefixes):
		return fmt.Errorf("prefixes %v, %v", a.Prefixes, b.Prefixes)
	case !slices.EqualFunc(a.Origin, b.Origin, slices.Equal):
		return fmt.Errorf("origin %v, %v", a.Origin, b.Origin)
	case !slices.Equal(a.CurSet, b.CurSet) || !slices.Equal(a.CurPeers, b.CurPeers):
		return fmt.Errorf("cur_set %v, %v; cur_peers %v, %v", a.CurSet, b.CurSet, a.CurPeers, b.CurPeers)
	case !slices.EqualFunc(a.Sets, b.Sets, slices.Equal):
		return fmt.Errorf("sets %v, %v", a.Sets, b.Sets)
	case a.CursorFile != b.CursorFile || a.CursorTime != b.CursorTime:
		return fmt.Errorf("cursor %q %d, %q %d", a.CursorFile, a.CursorTime, b.CursorFile, b.CursorTime)
	case !slices.Equal(a.Pending, b.Pending):
		return fmt.Errorf("pending %v, %v", a.Pending, b.Pending)
	}
	return nil
}

func writeStateBytes(t tb, st *reduce.State, gen uint64) []byte {
	t.Helper()
	var buf bytes.Buffer
	sum, size, err := WriteState(&buf, st, gen)
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(buf.Len()) || sum != sha256.Sum256(buf.Bytes()) {
		t.Fatalf("WriteState returned size %d, sum %x for %d bytes", size, sum, buf.Len())
	}
	return buf.Bytes()
}

func loadStateBytes(b []byte) (*reduce.State, error) {
	return LoadState(context.Background(), bytes.NewReader(b), int64(len(b)))
}

// TestStateResume: run A, snapshot, write, load, restore, run B gives the
// Change stream and the interner of running A, sealing the second there, then
// B in one reducer. Ingest seals at every input file boundary, so the cut may
// fall anywhere, inside a second too: records after it stamped no later than
// the sealed second belong to the next one in both runs.
func TestStateResume(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		s := streams().Draw(rt, "stream")
		k := rapid.IntRange(0, len(s.ops)).Draw(rt, "cut")

		var whole []reduce.Change
		r, in := s.start(rt, func(c reduce.Change) { whole = append(whole, c) })
		for i, o := range s.ops {
			if i == k {
				r.Seal()
			}
			o.apply(rt, r)
		}
		r.Flush()

		var resumed []reduce.Change
		emit := func(c reduce.Change) { resumed = append(resumed, c) }
		ra, _ := s.start(rt, emit)
		for _, o := range s.ops[:k] {
			o.apply(rt, ra)
		}
		st := ra.Snapshot()
		st.CursorFile = fmt.Sprintf("route-views2/UPDATES/updates.%d.bz2", k)
		b := writeStateBytes(rt, st, 42)
		loaded, err := loadStateBytes(b)
		if err != nil {
			rt.Fatal(err)
		}
		if err := sameState(st, loaded); err != nil {
			rt.Fatalf("state after a round trip: %v", err)
		}
		if again := writeStateBytes(rt, loaded, 42); !bytes.Equal(again, b) {
			rt.Fatal("writing what was loaded gives other bytes")
		}
		rb, inB, err := reduce.Restore(loaded, emit)
		if err != nil {
			rt.Fatal(err)
		}
		for _, o := range s.ops[k:] {
			o.apply(rt, rb)
		}
		rb.Flush()

		if !slices.Equal(resumed, whole) {
			rt.Fatalf("cut at %d of %d:\nresumed %v\nwhole   %v", k, len(s.ops), resumed, whole)
		}
		if inB.Len() != in.Len() {
			rt.Fatalf("interner has %d sets, want %d", inB.Len(), in.Len())
		}
		for id := range uint32(in.Len()) { //nolint:gosec // small
			if !slices.Equal(inB.Set(id), in.Set(id)) {
				rt.Fatalf("set %d is %v, want %v", id, inB.Set(id), in.Set(id))
			}
		}
		final := rb.Snapshot()
		final.CursorFile = ""
		if err := sameState(final, r.Snapshot()); err != nil {
			rt.Fatalf("final state: %v", err)
		}
	})
}

// smallState is a state with two peers (one down), three prefixes and every
// section non-empty.
func smallState(t tb) *reduce.State {
	t.Helper()
	in := reduce.NewInterner()
	p1, p2 := streamPeers[0], streamPeers[1]
	r, err := reduce.New([]mrt.PeerKey{p1, p2}, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []mrt.Update{
		{T: 100, Peer: p1, Prefix: streamPrefixes[0], Origin: 64496},
		{T: 100, Peer: p2, Prefix: streamPrefixes[0], Origin: 64497},
		{T: 101, Peer: p2, Prefix: streamPrefixes[6], Origin: mrt.ASSetOrigin},
		{T: 102, Peer: p1, Prefix: streamPrefixes[2], Origin: 64498},
	} {
		r.ApplyUpdate(u)
	}
	r.ApplyState(mrt.StateChange{T: 103, Peer: p2, Old: mrt.StateEstablished, New: 1})
	st := r.Snapshot()
	st.CursorFile = "updates.20261128.0000.bz2"
	st.Pending = []reduce.Change{{T: 104, Prefix: st.Prefixes[0], Set: 1, PeersSeen: 2}, {T: 105, Prefix: st.Prefixes[1], Set: 0}}
	return st
}

func TestStateRoundTrip(t *testing.T) {
	st := smallState(t)
	if !slices.Equal(st.PeerUp, []bool{true, false}) || st.CursorTime != 103 {
		t.Fatalf("peer_up %v, cursor time %d", st.PeerUp, st.CursorTime)
	}
	b := writeStateBytes(t, st, 7)
	if string(b[:4]) != "RRST" || binary.LittleEndian.Uint16(b[4:]) != StateVersion || binary.LittleEndian.Uint64(b[6:]) != 7 {
		t.Errorf("header % x", b[:stateHeaderSize])
	}
	got, err := loadStateBytes(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := sameState(st, got); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reduce.Restore(got, nil); err != nil {
		t.Fatal(err)
	}
}

// stateTable parses the section table without checking it.
func stateTable(b []byte) []Section {
	out := make([]Section, stateSections)
	for i := range out {
		out[i] = parseEntry(b[stateHeaderSize+i*entrySize:])
	}
	return out
}

func refreshStateCRC(b []byte) {
	for i, s := range stateTable(b) {
		if s.Offset <= uint64(len(b)) && s.Length <= uint64(len(b))-s.Offset {
			binary.LittleEndian.PutUint32(b[stateHeaderSize+i*entrySize+18:], crc32.Checksum(b[s.Offset:s.Offset+s.Length], castagnoli))
		}
	}
}

func TestStateCorruptSection(t *testing.T) {
	good := writeStateBytes(t, smallState(t), 7)
	for _, s := range stateTable(good) {
		t.Run(s.Kind.String(), func(t *testing.T) {
			for bit := range s.Length * 8 {
				b := bytes.Clone(good)
				b[s.Offset+bit/8] ^= 1 << (bit % 8)
				if st, err := loadStateBytes(b); st != nil || !errors.Is(err, ErrChecksum) {
					t.Fatalf("bit %d: %v, want ErrChecksum", bit, err)
				}
			}
		})
	}
}

func TestStateLoadErrors(t *testing.T) {
	good := writeStateBytes(t, smallState(t), 7)
	tab := stateTable(good)
	at := func(k Kind) uint64 {
		for _, s := range tab {
			if s.Kind == k {
				return s.Offset
			}
		}
		t.Fatalf("no %v", k)
		return 0
	}
	edit := func(f func(b []byte)) []byte {
		b := bytes.Clone(good)
		f(b)
		refreshStateCRC(b)
		return b
	}
	le := binary.LittleEndian
	cases := map[string]struct {
		b    []byte
		want error
	}{
		"empty":                {nil, ErrBounds},
		"magic":                {edit(func(b []byte) { b[3] = 'X' }), ErrBadMagic},
		"segment magic":        {edit(func(b []byte) { copy(b, "RRWD") }), ErrBadMagic},
		"version 1":            {edit(func(b []byte) { b[4] = 1 }), ErrVersion},
		"33 peers":             {edit(func(b []byte) { le.PutUint32(b[14:], 33) }), ErrBounds},
		"2^24+1 prefixes":      {edit(func(b []byte) { le.PutUint32(b[18:], MaxPrefixes+1) }), ErrBounds},
		"no sets":              {edit(func(b []byte) { le.PutUint32(b[22:], 0) }), ErrBounds},
		"long cursor":          {edit(func(b []byte) { le.PutUint32(b[30:], MaxCursorFile+1) }), ErrBounds},
		"9 sections":           {edit(func(b []byte) { b[38] = 9 }), ErrBounds},
		"2^24+1 pending":       {edit(func(b []byte) { le.PutUint32(b[34:], MaxPending+1) }), ErrBounds},
		"pending prefix":       {edit(func(b []byte) { le.PutUint32(b[at(KindStatePending)+4:], 99) }), ErrBounds},
		"pending set":          {edit(func(b []byte) { le.PutUint32(b[at(KindStatePending)+8:], 99) }), ErrBounds},
		"pending padding":      {edit(func(b []byte) { b[at(KindStatePending)+15] = 1 }), ErrBounds},
		"segment kind":         {edit(func(b []byte) { le.PutUint16(b[stateHeaderSize:], uint16(KindPrefixes)) }), ErrBounds},
		"peer_up 2":            {edit(func(b []byte) { b[at(KindStatePeerUp)] = 2 }), ErrBounds},
		"peer family 5":        {edit(func(b []byte) { b[at(KindStatePeers)+20] = 5 }), ErrBounds},
		"peer padding":         {edit(func(b []byte) { b[at(KindStatePeers)+23] = 1 }), ErrBounds},
		"IPv4 peer, 5th byte":  {edit(func(b []byte) { b[at(KindStatePeers)+4] = 1 }), ErrBounds},
		"prefix length 33":     {edit(func(b []byte) { b[at(KindStatePrefixes)+17] = 33 }), ErrBounds},
		"prefix host bits":     {edit(func(b []byte) { b[at(KindStatePrefixes)+3] = 1 }), ErrBounds},
		"prefix family 0":      {edit(func(b []byte) { b[at(KindStatePrefixes)+16] = 0 }), ErrBounds},
		"set_off not at 0":     {edit(func(b []byte) { b[at(KindStateSetOff)] = 1 }), ErrBounds},
		"set_off decreases":    {edit(func(b []byte) { le.PutUint32(b[at(KindStateSetOff)+8:], 9) }), ErrBounds},
		"origin past the file": {put64(good, stateHeaderSize+3*entrySize+2, uint64(len(good))), ErrBounds},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if st, err := loadStateBytes(tc.b); st != nil || !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := LoadState(ctx, bytes.NewReader(good), int64(len(good))); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

// A header claiming the most of everything, with lengths that agree, is
// refused by the size before anything big is allocated.
func TestStateHostileHeader(t *testing.T) {
	good := writeStateBytes(t, smallState(t), 7)
	b := bytes.Clone(good)
	le := binary.LittleEndian
	h := stateHeader{peers: reduce.MaxPeers, prefixes: MaxPrefixes, sets: 1 << 31, asns: 1<<32 - 1, cursorLen: MaxCursorFile}
	le.PutUint32(b[14:], h.peers)
	le.PutUint32(b[18:], h.prefixes)
	le.PutUint32(b[22:], h.sets)
	le.PutUint32(b[26:], h.asns)
	le.PutUint32(b[30:], h.cursorLen)
	for i, s := range h.lengths() {
		le.PutUint64(b[stateHeaderSize+i*entrySize+10:], s.Length)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	st, err := loadStateBytes(b)
	runtime.ReadMemStats(&after)
	if st != nil || !errors.Is(err, ErrBounds) {
		t.Errorf("err = %v, want ErrBounds", err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got >= 1<<20 {
		t.Errorf("allocated %d bytes, want < 1 MiB", got)
	}
}

// The state's peer cap: a header with 33 peers (and lengths that agree) is
// rejected by the count, naming the peers, before anything is allocated.
func TestStatePeersCap(t *testing.T) {
	good := writeStateBytes(t, smallState(t), 7)
	b := bytes.Clone(good)
	le := binary.LittleEndian
	h, err := parseStateHeader(b)
	if err != nil {
		t.Fatal(err)
	}
	h.peers = reduce.MaxPeers + 1
	le.PutUint32(b[14:], h.peers)
	for i, s := range h.lengths() {
		le.PutUint64(b[stateHeaderSize+i*entrySize+10:], s.Length)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	st, err := loadStateBytes(b)
	runtime.ReadMemStats(&after)
	if st != nil || !errors.Is(err, ErrBounds) || !strings.Contains(err.Error(), "33 peers") {
		t.Errorf("err = %v, want ErrBounds naming 33 peers", err)
	}
	if got := after.TotalAlloc - before.TotalAlloc; got >= 1<<20 {
		t.Errorf("allocated %d bytes, want < 1 MiB", got)
	}
}

func TestStateTruncated(t *testing.T) {
	good := writeStateBytes(t, smallState(t), 7)
	for n := range good {
		if st, err := loadStateBytes(good[:n]); st != nil || !errors.Is(err, ErrBounds) {
			t.Errorf("%d bytes: %v, want ErrBounds", n, err)
		}
	}
}

func TestWriteStateErrors(t *testing.T) {
	for name, mutate := range map[string]func(*reduce.State){
		"peer_up":     func(st *reduce.State) { st.PeerUp = st.PeerUp[1:] },
		"origin row":  func(st *reduce.State) { st.Origin[1] = st.Origin[1][1:] },
		"cur_set":     func(st *reduce.State) { st.CurSet = nil },
		"no sets":     func(st *reduce.State) { st.Sets = nil },
		"zone":        func(st *reduce.State) { st.Peers[0].Addr = netip.MustParseAddr("fe80::1%eth0") },
		"prefix bits": func(st *reduce.State) { st.Prefixes[0] = netip.MustParsePrefix("10.1.0.0/8") },
		"cursor file": func(st *reduce.State) { st.CursorFile = string(make([]byte, MaxCursorFile+1)) },
	} {
		st := smallState(t)
		mutate(st)
		if _, _, err := WriteState(&bytes.Buffer{}, st, 1); !errors.Is(err, ErrBounds) {
			t.Errorf("%s: %v, want ErrBounds", name, err)
		}
	}
}

// Restore refuses states no reducer could have had.
func TestRestoreErrors(t *testing.T) {
	for name, mutate := range map[string]func(*reduce.State){
		"set not the union":      func(st *reduce.State) { st.CurSet[0] = 2 },
		"set out of range":       func(st *reduce.State) { st.CurSet[0] = 99 },
		"origin changed":         func(st *reduce.State) { st.Origin[0][0] = 1 },
		"peers_seen of no set":   func(st *reduce.State) { st.CurPeers[1] = 1 },
		"peers_seen above peers": func(st *reduce.State) { st.CurPeers[0] = 3 },
		"set 0 not empty":        func(st *reduce.State) { st.Sets[0] = []uint32{1} },
		"unsorted set":           func(st *reduce.State) { st.Sets[1] = []uint32{2, 1} },
		"empty set":              func(st *reduce.State) { st.Sets = append(st.Sets, nil) },
		"same set twice":         func(st *reduce.State) { st.Sets = append(st.Sets, st.Sets[1]) },
		"same prefix twice":      func(st *reduce.State) { st.Prefixes[1] = st.Prefixes[0] },
		"same peer twice":        func(st *reduce.State) { st.Peers[1] = st.Peers[0] },
		"negative cursor":        func(st *reduce.State) { st.CursorTime = -1 },
		"short row":              func(st *reduce.State) { st.Origin[0] = st.Origin[0][1:] },
	} {
		st := smallState(t)
		mutate(st)
		if _, _, err := reduce.Restore(st, nil); !errors.Is(err, reduce.ErrState) {
			t.Errorf("%s: %v, want ErrState", name, err)
		}
	}
}

// FuzzLoadState loads the input as it is and with its checksums made right;
// what loads must write back to the same bytes, and Restore must not panic.
func FuzzLoadState(f *testing.F) {
	good := writeStateBytes(f, smallState(f), 7)
	f.Add(good)
	empty := &reduce.State{Sets: [][]uint32{nil}}
	f.Add(writeStateBytes(f, empty, 0))
	for _, n := range []int{0, 4, stateHeaderSize - 1, stateHeaderSize, stateHeaderSize + stateSections*entrySize, len(good) / 2, len(good) - 1} {
		f.Add(good[:n])
	}
	for _, at := range []int{4, 14, 18, 22, 26, 30, 34, 38, stateHeaderSize + 2, stateHeaderSize + 10, 240, 270, 300, 330, len(good) - 9} {
		b := bytes.Clone(good)
		b[at] ^= 0x81
		f.Add(b)
	}
	f.Add(put32(good, 18, MaxPrefixes))
	f.Add(append(bytes.Clone(good), "trailing"...))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			t.Skip()
		}
		fuzzLoadState(t, data)
		if len(data) >= stateHeaderSize+stateSections*entrySize {
			data = bytes.Clone(data)
			refreshStateCRC(data)
			fuzzLoadState(t, data)
		}
	})
}

func fuzzLoadState(t *testing.T, data []byte) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	st, err := loadStateBytes(data)
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > maxFuzzAlloc {
		t.Fatalf("allocated %d bytes for %d", got, len(data))
	}
	if err != nil {
		if st != nil {
			t.Fatalf("a state and %v", err)
		}
		return
	}
	var buf bytes.Buffer
	if _, _, err := WriteState(&buf, st, binary.LittleEndian.Uint64(data[6:])); err != nil {
		t.Fatalf("write what was loaded: %v", err)
	}
	again, err := loadStateBytes(buf.Bytes())
	if err != nil {
		t.Fatalf("load what was written: %v", err)
	}
	if err := sameState(st, again); err != nil {
		t.Fatalf("another state after a round trip: %v", err)
	}
	if r, in, err := reduce.Restore(st, nil); err == nil {
		if r == nil || in == nil || in.Len() != len(st.Sets) {
			t.Fatal("Restore returned no reducer or another interner")
		}
		bare := withCursor(st, "")
		bare.Pending = nil // the caller's, not the reducer's
		if err := sameState(r.Snapshot(), bare); err != nil {
			t.Fatalf("snapshot of the restored reducer: %v", err)
		}
	}
}

func withCursor(st *reduce.State, file string) *reduce.State {
	c := *st
	c.CursorFile = file
	return &c
}
