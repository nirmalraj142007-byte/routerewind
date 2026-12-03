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
	at    int64
	t     *bart.Table[uint32]
	bytes int64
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

// Bytes returns the retained heap bytes measured across construction.
func (s *Snapshot) Bytes() int64 { return s.bytes }

// SnapshotFromRIB builds a Snapshot at Unix second at by taking the union of
// the chosen peers' origins per prefix and interning each origin set in in.
func SnapshotFromRIB(at int64, entries []mrt.RIBEntry, peers []mrt.PeerKey, in *reduce.Interner) *Snapshot {
	if in == nil {
		panic("baseline: nil interner")
	}
	snap, bytes := MeasureBytes(func() *Snapshot {
		tbl := new(bart.Table[uint32])
		if len(peers) == 0 {
			return &Snapshot{at: at, t: tbl}
		}
		peerSlot := make(map[mrt.PeerKey]int, len(peers))
		for i, p := range peers {
			peerSlot[p] = i
		}
		numPeers := len(peers)

		prefixID := make(map[netip.Prefix]uint32)
		var prefixes []netip.Prefix
		var origins []uint32

		for i := range entries {
			e := &entries[i]
			slot, ok := peerSlot[e.Peer]
			if !ok || !e.Prefix.IsValid() || e.Origin == 0 {
				continue
			}
			p := e.Prefix.Masked()
			id, seen := prefixID[p]
			if !seen {
				id = uint32(len(prefixes)) //nolint:gosec // prefix count fits uint32
				prefixID[p] = id
				prefixes = append(prefixes, p)
				origins = slices.Grow(origins, numPeers)[:len(origins)+numPeers]
			}
			origins[int(id)*numPeers+slot] = e.Origin
		}

		scratch := make([]uint32, 0, numPeers)
		for id, p := range prefixes {
			row := origins[id*numPeers : (id+1)*numPeers]
			buf := scratch[:0]
			for _, o := range row {
				if o != 0 {
					buf = append(buf, o)
				}
			}
			if len(buf) == 0 {
				continue
			}
			slices.Sort(buf)
			uniq := buf[:1]
			for _, v := range buf[1:] {
				if v != uniq[len(uniq)-1] {
					uniq = append(uniq, v)
				}
			}
			if setID := in.Intern(uniq); setID != 0 {
				tbl.Insert(p, setID)
			}
		}

		return &Snapshot{at: at, t: tbl}
	})
	snap.bytes = bytes
	return snap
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
	mode  Mode
	snaps []*Snapshot     // TwoHourly: sorted by at ascending
	daily []dailySnapshot // Daily: sorted by day ascending
	bytes int64
}

// NewSeries constructs a Series over snaps in the given mode.
func NewSeries(snaps []*Snapshot, mode Mode) *Series {
	sr, ownBytes := MeasureBytes(func() *Series {
		var valid []*Snapshot
		for _, s := range snaps {
			if s != nil {
				valid = append(valid, s)
			}
		}
		slices.SortStableFunc(valid, func(a, b *Snapshot) int {
			return cmp.Compare(a.at, b.at)
		})

		s := &Series{mode: mode}
		if mode == TwoHourly {
			s.snaps = valid
			return s
		}

		// Group by UTC day and pick the snapshot with the median prefix count.
		byDay := make(map[int64][]*Snapshot)
		var days []int64
		for _, snap := range valid {
			day := utcDay(snap.at)
			if _, ok := byDay[day]; !ok {
				days = append(days, day)
			}
			byDay[day] = append(byDay[day], snap)
		}
		slices.Sort(days)
		s.daily = make([]dailySnapshot, len(days))
		for i, day := range days {
			group := byDay[day]
			slices.SortFunc(group, func(a, b *Snapshot) int {
				if c := cmp.Compare(a.Len(), b.Len()); c != 0 {
					return c
				}
				return cmp.Compare(a.at, b.at)
			})
			chosen := group[len(group)/2]
			s.daily[i] = dailySnapshot{day: day, snap: chosen}
		}
		return s
	})

	total := ownBytes
	switch mode {
	case TwoHourly:
		for _, snap := range sr.snaps {
			total += snap.bytes
		}
	case Daily:
		for _, d := range sr.daily {
			total += d.snap.bytes
		}
	}
	sr.bytes = total
	return sr
}

// Bytes returns the retained heap bytes of the series and its active snapshots.
func (s *Series) Bytes() int64 { return s.bytes }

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
