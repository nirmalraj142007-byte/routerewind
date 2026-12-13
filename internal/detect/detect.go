package detect

// The detector (DDR-11). For prefix p, its effective-ancestor timeline A(p)
// says, at each time, which origin set the nearest announced prefix among p
// and its covering prefixes has. A(p) = Overlay(Own(p), A(Parent[p])): p wins
// wherever it is announced. The ids are in forest preorder (sorted by family,
// address, length), so a sweep with a stack visits every parent before its
// children: A(p) is computed once, when p is pushed, and dropped when p is
// popped. A child c is in conflict wherever Own(c) and A(Parent[c]) are both
// announced and c's origins are not a subset of the ancestor's.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
)

// DefaultMaxConflicts is the output cap of a Detect run (blueprint §6, worst
// case protection).
const DefaultMaxConflicts = 1_000_000

// gallopRatio: Intersect gallops through one list when it is at least this
// many times longer than the other.
const gallopRatio = 8

// ctxEvery is how many prefixes Detect sweeps between context checks.
const ctxEvery = 4096

// Seg is [Start, End) in Unix seconds with origin set Set (never 0: only
// announced time is kept). A timeline is a sorted list of non-overlapping
// segments; touching segments have different sets or come from different
// prefixes.
type Seg struct {
	Start, End int64
	Set        uint32
}

// SetChecker reports whether origin set child is a subset of origin set anc.
type SetChecker func(child, anc uint32) bool

// Options tune Detect.
type Options struct {
	NoGallop     bool // plain two-pointer intersect only (tests and benchmarks)
	MaxConflicts int  // output cap; 0 means DefaultMaxConflicts. Truncation sets Stats.Truncated
}

// Stats describe a Detect run.
type Stats struct {
	Prefixes, Internal int   // prefixes swept; prefixes with a child (timelines memoized)
	Steps              int64 // intersect comparisons and gallop probes
	Conflicts          int   // conflicts returned
	Truncated          bool  // MaxConflicts was reached; the output is a prefix of the full one
	PeakStackSegs      int   // largest total of segments held on the stack at once
}

// ErrForest is returned (wrapped) when the index's Parent array is not a
// forest in preorder.
var ErrForest = errors.New("detect: parent not on the sweep stack")

// Own returns the announced segments of prefix id clipped to [from, to).
func Own(ix *index.Index, id int32, from, to int64) []Seg {
	return appendOwn(nil, ix, id, from, to)
}

func appendOwn(dst []Seg, ix *index.Index, id int32, from, to int64) []Seg {
	ev := ix.Ev[ix.Off[id]:ix.Off[id+1]]
	for k, e := range ev {
		if e.Set == 0 {
			continue
		}
		s, end := ix.Base+int64(e.T), ix.End
		if k+1 < len(ev) {
			end = ix.Base + int64(ev[k+1].T)
		}
		s, end = max(s, from), min(end, to)
		if s < end {
			dst = append(dst, Seg{Start: s, End: end, Set: e.Set})
		}
	}
	return dst
}

// Overlay returns own where it is announced and anc elsewhere: one linear
// merge, O(len(own) + len(anc)). Segments are not coalesced, so a change of
// the prefix that supplies the set always falls on a segment boundary.
func Overlay(own, anc []Seg) []Seg {
	return appendOverlay(nil, own, anc)
}

func appendOverlay(dst, own, anc []Seg) []Seg {
	j := 0
	// fill appends the parts of anc inside the gap [lo, hi).
	fill := func(lo, hi int64) {
		for j < len(anc) && anc[j].End <= lo {
			j++
		}
		for k := j; k < len(anc) && anc[k].Start < hi; k++ {
			s := anc[k]
			s.Start, s.End = max(s.Start, lo), min(s.End, hi)
			dst = append(dst, s)
		}
	}
	prev := int64(math.MinInt64)
	for _, o := range own {
		fill(prev, o.Start)
		dst = append(dst, o)
		prev = o.End
	}
	fill(prev, math.MaxInt64)
	return dst
}

// Intersect walks child and anc together (the LeetCode 986 two-pointer) and
// emits a Conflict with ChildSet, AncSet, Start and End set for every overlap
// where the child's set is not a subset of the ancestor's. When gallop is set
// and one list is at least 8 times longer than the other, it skips through the
// long one with an exponential then binary search for the first segment ending
// after the current short segment's start: O(s log(l/s)) instead of O(s + l).
// Every comparison and probe adds to st.Steps.
func Intersect(child, anc []Seg, sets SetChecker, emit func(Conflict), st *Stats, gallop bool) {
	if len(child) == 0 || len(anc) == 0 {
		return
	}
	gallopChild := gallop && len(child) >= gallopRatio*len(anc)
	gallopAnc := gallop && len(anc) >= gallopRatio*len(child)
	i, j := 0, 0
	for i < len(child) && j < len(anc) {
		if gallopAnc {
			if j = seek(anc, j, child[i].Start, st); j == len(anc) {
				return
			}
		}
		if gallopChild {
			if i = seek(child, i, anc[j].Start, st); i == len(child) {
				return
			}
		}
		st.Steps++
		c, a := child[i], anc[j]
		if lo, hi := max(c.Start, a.Start), min(c.End, a.End); lo < hi && c.Set != a.Set && !sets(c.Set, a.Set) {
			emit(Conflict{ChildSet: c.Set, AncSet: a.Set, Start: lo, End: hi})
		}
		if c.End <= a.End {
			i++
		} else {
			j++
		}
	}
}

// seek returns the first k >= j with s[k].End > t, or len(s). The check of
// s[j] is the comparison the two-pointer walk makes anyway; each further
// probe counts as a step.
func seek(s []Seg, j int, t int64, st *Stats) int {
	if s[j].End > t {
		return j
	}
	// s[lo].End <= t; find hi with s[hi].End > t or hi = len(s).
	lo, step := j, 1
	hi := j + step
	for hi < len(s) {
		st.Steps++
		if s[hi].End > t {
			break
		}
		lo, step = hi, step*2
		hi = j + step
	}
	hi = min(hi, len(s))
	// Invariant: s[lo].End <= t; hi == len(s) or s[hi].End > t.
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		st.Steps++
		if s[mid].End > t {
			hi = mid
		} else {
			lo = mid
		}
	}
	return hi
}

// IndexSets returns a SetChecker over ix's interned origin sets: a merge
// compare of two sorted lists, O(|child| + |anc|).
func IndexSets(ix *index.Index) SetChecker {
	return func(child, anc uint32) bool {
		if child == anc {
			return true
		}
		c := ix.ASNs[ix.SetOff[child]:ix.SetOff[child+1]]
		a := ix.ASNs[ix.SetOff[anc]:ix.SetOff[anc+1]]
		k := 0
		for _, x := range c {
			for k < len(a) && a[k] < x {
				k++
			}
			if k == len(a) || a[k] != x {
				return false
			}
			k++
		}
		return true
	}
}

// Addresses is the size of prefix id: 2^(32-len) for IPv4; for IPv6
// 2^min(64, 128-len), capped at the largest uint64.
func Addresses(ix *index.Index, id int32) uint64 {
	p := ix.Prefix(uint32(id)) //nolint:gosec // id >= 0
	if p.Addr().Is4() {
		return 1 << (32 - p.Bits())
	}
	host := 128 - p.Bits()
	if host >= 64 {
		return math.MaxUint64
	}
	return 1 << host
}

// frame is one stack entry of the sweep: a prefix with a child and its
// effective-ancestor timeline A(id).
type frame struct {
	id int32
	a  []Seg
}

// Detect finds every conflict in [from, to) (clipped to the index's window),
// ordered by child id, then start. Conflicts of one child with the same
// ancestor and sets whose intervals touch are merged into one.
//
// One sweep over the ids in forest preorder with a stack of (id, A(id)) for
// the prefixes that have a child: pop until the top is Parent[id]; intersect
// Own(id) with the top's timeline; if id has a child, push Overlay(Own(id),
// top's timeline). The stack holds only the chain of covering prefixes of the
// current id, so peak memory is the timelines along one root-to-leaf path
// (Stats.PeakStackSegs), not over all prefixes. ctx is checked every 4,096
// prefixes.
func Detect(ctx context.Context, ix *index.Index, from, to int64, opt Options) ([]Conflict, Stats, error) {
	var st Stats
	from, to = max(from, ix.Base), min(to, ix.End)
	if from >= to {
		return nil, st, nil
	}
	maxOut := opt.MaxConflicts
	if maxOut <= 0 {
		maxOut = DefaultMaxConflicts
	}
	n := len(ix.Prefixes)
	hasChild := make([]bool, n)
	for _, p := range ix.Parent {
		if p >= 0 {
			hasChild[p] = true
		}
	}
	sets := IndexSets(ix)

	var (
		out       []Conflict
		stack     []frame
		free      [][]Seg // timelines of popped frames, reused
		stackSegs int
		own       []Seg
		id        int32
		par       int32
		full      bool
	)
	emit := func(c Conflict) {
		if full {
			return
		}
		c.Child = id
		c.Ancestor = ancestorAt(ix, par, c.Start)
		c.PeersSeen = peersAt(ix, id, c.Start)
		c.Addresses = Addresses(ix, id)
		if k := len(out) - 1; k >= 0 {
			l := &out[k]
			if l.Child == c.Child && l.Ancestor == c.Ancestor && l.ChildSet == c.ChildSet &&
				l.AncSet == c.AncSet && l.End == c.Start {
				l.End = c.End
				return
			}
		}
		if len(out) == maxOut {
			full = true
			st.Truncated = true
			return
		}
		out = append(out, c)
	}

	for i := range n {
		if i%ctxEvery == 0 {
			if err := ctx.Err(); err != nil {
				return nil, st, fmt.Errorf("detect: %w", err)
			}
		}
		id, par = int32(i), ix.Parent[i] //nolint:gosec // ids fit int32 (index.MaxPrefixes)
		st.Prefixes++
		for len(stack) > 0 && stack[len(stack)-1].id != par {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			stackSegs -= len(top.a)
			free = append(free, top.a[:0])
		}
		if par >= 0 && len(stack) == 0 {
			return nil, st, fmt.Errorf("%w: prefix %d, parent %d", ErrForest, id, par)
		}
		var anc []Seg
		if len(stack) > 0 {
			anc = stack[len(stack)-1].a
		}
		own = appendOwn(own[:0], ix, id, from, to)
		if par >= 0 {
			Intersect(own, anc, sets, emit, &st, !opt.NoGallop)
			if full {
				break
			}
		}
		if hasChild[i] {
			st.Internal++
			var buf []Seg
			if k := len(free); k > 0 {
				buf, free = free[k-1], free[:k-1]
			}
			a := appendOverlay(buf, own, anc)
			stack = append(stack, frame{id: id, a: a})
			stackSegs += len(a)
			st.PeakStackSegs = max(st.PeakStackSegs, stackSegs)
		}
	}
	st.Conflicts = len(out)
	return out, st, nil
}

// eventAt returns the index in ix.Ev of the last event of id at or before t,
// or -1.
func eventAt(ix *index.Index, id int32, t int64) int {
	first, end := int(ix.Off[id]), int(ix.Off[id+1])
	rel := t - ix.Base
	k, _ := slices.BinarySearchFunc(ix.Ev[first:end], rel, func(e index.Event, r int64) int {
		if int64(e.T) <= r {
			return -1
		}
		return 1
	})
	return first + k - 1
}

// ancestorAt is the nearest prefix among q and its covers announced at t: the
// one that supplied A(q) at t. O(depth log m).
func ancestorAt(ix *index.Index, q int32, t int64) int32 {
	for ; q >= 0; q = ix.Parent[q] {
		if k := eventAt(ix, q, t); k >= int(ix.Off[q]) && ix.Ev[k].Set != 0 {
			return q
		}
	}
	return -1
}

// peersAt is the PeersSeen of id's event in force at t.
func peersAt(ix *index.Index, id int32, t int64) uint8 {
	if k := eventAt(ix, id, t); k >= int(ix.Off[id]) {
		return ix.PeersSeen[k]
	}
	return 0
}
