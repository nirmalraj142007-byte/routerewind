// Package oracle is the reference the index is checked against: a flat list
// of announced intervals, scanned in full for every query. It is written to be
// obviously right, not fast, and shares no code with the index: it must not
// import internal/index.
package oracle

import (
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// Interval says that a prefix was announced with origin set Set (never 0)
// during [Start, End), Unix seconds, by PeersSeen peers when it began. Addr
// holds the 4 or 16 address bytes left-aligned, the rest zero.
type Interval struct {
	Addr       [16]byte
	Bits       uint8
	V6         bool
	PeersSeen  uint8
	Start, End int64
	Set        uint32
}

func (iv *Interval) prefix() netip.Prefix {
	if iv.V6 {
		return netip.PrefixFrom(netip.AddrFrom16(iv.Addr), int(iv.Bits))
	}
	return netip.PrefixFrom(netip.AddrFrom4([4]byte(iv.Addr[:4])), int(iv.Bits))
}

// FromChanges turns changes into the announced intervals of a window that
// stops at end, prefixes in first-seen order, each prefix's intervals in time
// order. Consecutive changes of a prefix to the same set are one interval, as
// nothing changed between them; the interval has the first one's PeersSeen.
func FromChanges(end int64, changes []reduce.Change) []Interval {
	type point struct {
		t, set uint32
		peers  uint8
	}
	groups := make(map[netip.Prefix][]point)
	var order []netip.Prefix
	for _, c := range changes {
		if _, ok := groups[c.Prefix]; !ok {
			order = append(order, c.Prefix)
		}
		groups[c.Prefix] = append(groups[c.Prefix], point{c.T, c.Set, c.PeersSeen})
	}

	var out []Interval
	for _, p := range order {
		g := groups[p]
		slices.SortStableFunc(g, func(a, b point) int { return cmp.Compare(a.t, b.t) })
		g = slices.CompactFunc(g, func(a, b point) bool { return a.set == b.set }) // keeps the first
		iv := Interval{Bits: uint8(p.Bits()), V6: p.Addr().Is6()}                  //nolint:gosec // valid prefix: 0..128
		copy(iv.Addr[:], p.Addr().AsSlice())
		for i, pt := range g {
			iv.Start, iv.End, iv.Set, iv.PeersSeen = int64(pt.t), end, pt.set, pt.peers
			if i+1 < len(g) {
				iv.End = min(end, int64(g[i+1].t))
			}
			if iv.Set != 0 && iv.Start < iv.End {
				out = append(out, iv)
			}
		}
	}
	return out
}

// Query asks who announced IP at Unix second T. An IPv4-mapped IPv6 address is
// taken as IPv4; a zone is ignored.
type Query struct {
	IP netip.Addr
	T  int64
}

// Answer is the longest announced prefix containing the query's address, with
// the interval [Since, End) it has had Set; the zero Answer when there is none.
type Answer struct {
	Found      bool
	Prefix     netip.Prefix
	Set        uint32
	Since, End int64
	PeersSeen  uint8
}

func (iv *Interval) answer() Answer {
	return Answer{Found: true, Prefix: iv.prefix(), Set: iv.Set, Since: iv.Start, End: iv.End, PeersSeen: iv.PeersSeen}
}

// Lookup is the obvious scan: of all intervals containing the query, the one
// with the longest prefix.
func Lookup(iv []Interval, q Query) Answer {
	ip := q.IP.Unmap().WithZone("")
	best := -1
	for i := range iv {
		if iv[i].Start <= q.T && q.T < iv[i].End && iv[i].prefix().Contains(ip) &&
			(best < 0 || iv[i].Bits > iv[best].Bits) {
			best = i
		}
	}
	if best < 0 {
		return Answer{}
	}
	return iv[best].answer()
}

const (
	queryBlock    = 1024
	intervalBlock = 4096 // 4096 * 48 B = 192 KiB, inside an L2 cache
)

// LookupBatch gives the answers of Lookup for all queries: every query is
// still tested against every interval, but a block of intervals is tested
// against a whole block of queries while it is in cache. It stops early, with
// ctx's error, when ctx is cancelled.
func LookupBatch(ctx context.Context, iv []Interval, qs []Query, workers int) ([]Answer, error) {
	if workers < 1 {
		return nil, fmt.Errorf("oracle: %d workers", workers)
	}
	out := make([]Answer, len(qs))
	blocks := (len(qs) + queryBlock - 1) / queryBlock
	var next atomic.Int64 // the next query block to take
	var wg sync.WaitGroup
	for range min(workers, blocks) {
		wg.Go(func() {
			for ctx.Err() == nil {
				b := int(next.Add(1)) - 1
				if b >= blocks {
					return
				}
				lo, hi := b*queryBlock, min((b+1)*queryBlock, len(qs))
				scanBlock(ctx, iv, qs[lo:hi], out[lo:hi])
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("oracle: %w", err)
	}
	return out, nil
}

// probe is a query prepared for the scan: the address as two big-endian
// words, left-aligned, and the best interval so far.
type probe struct {
	hi, lo uint64
	t      int64
	v6, ok bool
	best   int // index of the interval, -1 if none
	bits   int // its prefix length, -1 if none
}

// scanBlock answers at most queryBlock queries; it returns early, leaving out
// incomplete, when ctx is cancelled.
func scanBlock(ctx context.Context, iv []Interval, qs []Query, out []Answer) {
	var probes [queryBlock]probe
	for i, q := range qs {
		p := probe{t: q.T, best: -1, bits: -1}
		if ip := q.IP.Unmap(); ip.IsValid() {
			var b [16]byte
			copy(b[:], ip.AsSlice())
			p.hi, p.lo = binary.BigEndian.Uint64(b[:8]), binary.BigEndian.Uint64(b[8:])
			p.v6, p.ok = ip.Is6(), true
		}
		probes[i] = p
	}
	for start := 0; start < len(iv); start += intervalBlock {
		if ctx.Err() != nil {
			return
		}
		block := iv[start:min(start+intervalBlock, len(iv))]
		for i := range qs {
			if p := &probes[i]; p.ok {
				p.scan(block, start)
			}
		}
	}
	for i := range qs {
		if best := probes[i].best; best >= 0 {
			out[i] = iv[best].answer()
		}
	}
}

// scan tests the query against one block of intervals; start is the block's
// index in the whole list.
func (p *probe) scan(block []Interval, start int) {
	hi, lo, t, v6 := p.hi, p.lo, p.t, p.v6
	for j := range block {
		v := &block[j]
		// The first Bits bits of the address must match (a shift by 64 gives 0).
		diff := binary.BigEndian.Uint64(v.Addr[:8]) ^ hi
		if v.Bits <= 64 {
			if diff>>(64-v.Bits) != 0 {
				continue
			}
		} else if diff != 0 || (binary.BigEndian.Uint64(v.Addr[8:])^lo)>>(128-v.Bits) != 0 {
			continue
		}
		if v.V6 == v6 && v.Start <= t && t < v.End && int(v.Bits) > p.bits {
			p.best, p.bits = start+j, int(v.Bits)
		}
	}
}
