package baseline

import (
	"cmp"
	"net/netip"
	"slices"
	"time"

	"github.com/gaissmai/bart"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// Snapshot is one point-in-time routing table dump at Unix second at.
type Snapshot struct {
	at int64
	t  *bart.Table[uint32]
}

// At returns the snapshot timestamp in Unix seconds.
func (s *Snapshot) At() int64 { return s.at }

// Len returns the number of prefixes in the snapshot.
func (s *Snapshot) Len() int {
	if s.t == nil {
		return 0
	}
	return s.t.Size()
}

// SnapshotFromRIB builds a Snapshot at Unix second at by taking the union of
// the chosen peers' origins per prefix and interning each origin set in in.
func SnapshotFromRIB(at int64, entries []mrt.RIBEntry, peers []mrt.PeerKey, in *reduce.Interner) *Snapshot {
	if in == nil {
		panic("baseline: nil interner")
	}
	sb := NewSnapshotBuilder(peers)
	for i := range entries {
		sb.Add(entries[i])
	}
	prefixes, sets := sb.Table(in)
	return SnapshotFromTable(at, prefixes, sets)
}

// SnapshotFromTable builds a Snapshot at Unix second at holding prefixes[i]
// with origin set sets[i]; a prefix with set 0 is left out.
func SnapshotFromTable(at int64, prefixes []netip.Prefix, sets []uint32) *Snapshot {
	tbl := new(bart.Table[uint32])
	for i, p := range prefixes {
		if sets[i] != 0 {
			tbl.Insert(p, sets[i])
		}
	}
	return &Snapshot{at: at, t: tbl}
}

// SnapshotBuilder collects one dump's entries, one at a time, into the union
// of the chosen peers' origins per prefix: the streaming form of
// SnapshotFromRIB, so a dump need not be held decoded.
type SnapshotBuilder struct {
	peerSlot map[mrt.PeerKey]int
	numPeers int
	prefixID map[netip.Prefix]uint32
	prefixes []netip.Prefix
	origins  []uint32 // numPeers per prefix ID, 0 when a peer has none
}

// NewSnapshotBuilder returns a builder that keeps the entries of peers.
func NewSnapshotBuilder(peers []mrt.PeerKey) *SnapshotBuilder {
	sb := &SnapshotBuilder{
		peerSlot: make(map[mrt.PeerKey]int, len(peers)),
		numPeers: len(peers),
		prefixID: make(map[netip.Prefix]uint32),
	}
	for i, p := range peers {
		sb.peerSlot[p] = i
	}
	return sb
}

// Add records one entry; entries of other peers, invalid prefixes and origin
// 0 are ignored.
func (sb *SnapshotBuilder) Add(e mrt.RIBEntry) {
	slot, ok := sb.peerSlot[e.Peer]
	if !ok || !e.Prefix.IsValid() || e.Origin == 0 {
		return
	}
	p := e.Prefix.Masked()
	id, seen := sb.prefixID[p]
	if !seen {
		id = uint32(len(sb.prefixes)) //nolint:gosec // prefix count fits uint32
		sb.prefixID[p] = id
		sb.prefixes = append(sb.prefixes, p)
		sb.origins = slices.Grow(sb.origins, sb.numPeers)[:len(sb.origins)+sb.numPeers]
	}
	sb.origins[int(id)*sb.numPeers+slot] = e.Origin
}

// Len returns the number of prefixes with at least one origin: the size of
// the snapshot the builder makes, which the Daily rule ranks dumps by.
func (sb *SnapshotBuilder) Len() int { return len(sb.prefixes) }

// Table returns every prefix with its origin set, interned in in.
func (sb *SnapshotBuilder) Table(in *reduce.Interner) (prefixes []netip.Prefix, sets []uint32) {
	scratch := make([]uint32, 0, sb.numPeers)
	for id, p := range sb.prefixes {
		row := sb.origins[id*sb.numPeers : (id+1)*sb.numPeers]
		buf := scratch[:0]
		for _, o := range row {
			if o != 0 {
				buf = append(buf, o)
			}
		}
		slices.Sort(buf)
		buf = slices.Compact(buf)
		if setID := in.Intern(buf); setID != 0 {
			prefixes = append(prefixes, p)
			sets = append(sets, setID)
		}
	}
	return prefixes, sets
}

// Mode controls how Series selects a snapshot for a query timestamp.
type Mode uint8

const (
	// TwoHourly selects the latest snapshot at or before t.
	TwoHourly Mode = iota
	// Daily selects, per UTC day, the snapshot whose prefix count is the median
	// of that day's dumps (the CAIDA prefix2as rule).
	Daily
)

type dailySnapshot struct {
	day  int64
	snap *Snapshot
}

// Series is baseline B3: a sequence of periodic RIB snapshots queried under
// Daily (CAIDA median-per-UTC-day) or TwoHourly (latest at or before t) mode.
type Series struct {
	setTable
	mode  Mode
	snaps []*Snapshot     // TwoHourly: sorted by at ascending
	daily []dailySnapshot // Daily: sorted by day ascending
}

// NewSeries constructs a Series over snaps in the given mode. sets are the
// origin sets of the interner the snapshots were built with.
func NewSeries(snaps []*Snapshot, mode Mode, sets [][]uint32) *Series {
	var valid []*Snapshot
	for _, s := range snaps {
		if s != nil {
			valid = append(valid, s)
		}
	}
	slices.SortStableFunc(valid, func(a, b *Snapshot) int {
		return cmp.Compare(a.at, b.at)
	})

	s := &Series{setTable: newSetTable(sets), mode: mode}
	if mode == TwoHourly {
		s.snaps = valid
		return s
	}

	sizes := make([]DumpSize, len(valid))
	byAt := make(map[int64]*Snapshot, len(valid))
	for i, snap := range valid {
		sizes[i] = DumpSize{At: snap.at, Prefixes: snap.Len()}
		byAt[snap.at] = snap
	}
	for _, at := range ChooseDaily(sizes) {
		s.daily = append(s.daily, dailySnapshot{day: utcDay(at), snap: byAt[at]})
	}
	return s
}

// DumpSize is a dump's time (Unix seconds) and its snapshot's prefix count.
type DumpSize struct {
	At       int64
	Prefixes int
}

// ChooseDaily applies the Daily rule (CAIDA prefix2as): per UTC day, the dump
// whose prefix count is the median of that day's dumps; with an even number,
// the upper median; ties by time. It returns the chosen times, by day.
func ChooseDaily(dumps []DumpSize) []int64 {
	byDay := make(map[int64][]DumpSize)
	var days []int64
	for _, d := range dumps {
		day := utcDay(d.At)
		if _, ok := byDay[day]; !ok {
			days = append(days, day)
		}
		byDay[day] = append(byDay[day], d)
	}
	slices.Sort(days)
	out := make([]int64, len(days))
	for i, day := range days {
		group := byDay[day]
		slices.SortFunc(group, func(a, b DumpSize) int {
			if c := cmp.Compare(a.Prefixes, b.Prefixes); c != 0 {
				return c
			}
			return cmp.Compare(a.At, b.At)
		})
		out[i] = group[len(group)/2].At
	}
	return out
}

// SnapshotAt returns the timestamp of the snapshot that answers for Unix second t,
// or (0, false) if no snapshot applies.
func (s *Series) SnapshotAt(t int64) (int64, bool) {
	snap := s.pick(t)
	if snap == nil {
		return 0, false
	}
	return snap.at, true
}

// Lookup chooses the snapshot for t according to the Series mode and performs
// an LPM lookup for ip, ignoring t otherwise. Since is set to the chosen
// snapshot's timestamp and End is 0 because snapshots carry no interval bounds.
func (s *Series) Lookup(ip netip.Addr, t int64) (oracle.Answer, error) {
	if !ip.IsValid() {
		return oracle.Answer{}, index.ErrInvalidAddr
	}
	snap := s.pick(t)
	if snap == nil || snap.t == nil {
		return oracle.Answer{}, nil
	}
	ip = ip.Unmap().WithZone("")
	pfx, setID, ok := snap.t.LookupPrefixLPM(netip.PrefixFrom(ip, ip.BitLen()))
	if !ok || setID == 0 {
		return oracle.Answer{}, nil
	}
	return oracle.Answer{
		Found:  true,
		Prefix: pfx,
		Set:    setID,
		Since:  snap.at,
	}, nil
}

func (s *Series) pick(t int64) *Snapshot {
	if s.mode == Daily {
		day := utcDay(t)
		lo, hi := 0, len(s.daily)
		for lo < hi {
			mid := lo + (hi-lo)/2
			if s.daily[mid].day < day {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		if lo < len(s.daily) && s.daily[lo].day == day {
			return s.daily[lo].snap
		}
		return nil
	}
	// TwoHourly: latest snapshot at or before t.
	lo, hi := 0, len(s.snaps)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if s.snaps[mid].at <= t {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo == 0 {
		return nil
	}
	return s.snaps[lo-1]
}

func utcDay(t int64) int64 {
	return time.Unix(t, 0).UTC().Truncate(24 * time.Hour).Unix()
}
