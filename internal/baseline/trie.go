package baseline

import (
	"net/netip"

	"github.com/gaissmai/bart"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/oracle"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
)

// Trie is baseline B0-trie (audit A9): the index's own way to the prefix, a
// bart table and then parent links, with each timeline a plain Go slice. It
// separates what the index owes to bart from what it owes to its flat layout.
//
// A node is 32 bytes: a lookup reads the trie, one node and the events. The
// prefix itself is not stored, since the address and the length give it back.
type Trie struct {
	setTable
	lpm       *bart.Table[uint32] // prefix -> node
	nodes     []trieNode          // in (family, address, length) order
	base, end int64
}

type trieNode struct {
	ev     []index.Event
	parent int32 // nearest strict cover, -1 at a root
	bits   uint8 // 0..128
}

// NewTrie builds a B0-trie over [base, end) from changes, whose Set values
// refer to sets.
func NewTrie(base, end int64, changes []reduce.Change, sets [][]uint32) *Trie {
	tls := timelines(base, end, changes)
	tr := &Trie{setTable: newSetTable(sets), lpm: new(bart.Table[uint32]), nodes: make([]trieNode, len(tls)), base: base, end: end}
	// In this order the covers of a prefix come before it, so the stack holds
	// the chain of prefixes around the current one, the innermost last.
	var stack []int32
	for i, tl := range tls {
		for len(stack) > 0 && !tls[stack[len(stack)-1]].pfx.Contains(tl.pfx.Addr()) {
			stack = stack[:len(stack)-1]
		}
		parent := int32(-1)
		if len(stack) > 0 {
			parent = stack[len(stack)-1]
		}
		stack = append(stack, int32(i))                                               //nolint:gosec // prefix count fits int32
		tr.nodes[i] = trieNode{ev: tl.ev, parent: parent, bits: uint8(tl.pfx.Bits())} //nolint:gosec // 0..128
		tr.lpm.Insert(tl.pfx, uint32(i))                                              //nolint:gosec // prefix count fits uint32
	}
	return tr
}

// Lookup returns the longest announced prefix covering ip at Unix second t.
func (tr *Trie) Lookup(ip netip.Addr, t int64) (oracle.Answer, error) {
	if t < tr.base || t >= tr.end {
		return oracle.Answer{}, index.ErrOutsideWindow
	}
	if !ip.IsValid() {
		return oracle.Answer{}, index.ErrInvalidAddr
	}
	ip = ip.Unmap()
	rel := uint32(t - tr.base) //nolint:gosec // verified in [base, end)
	id, ok := tr.lpm.Lookup(ip)
	if !ok {
		return oracle.Answer{}, nil
	}
	for n := int32(id); n >= 0; { //nolint:gosec // prefix count fits int32
		nd := &tr.nodes[n]
		if i := after(nd.ev, rel); i > 0 && nd.ev[i-1].Set != 0 {
			return answer(netip.PrefixFrom(ip, int(nd.bits)).Masked(), nd.ev, i, tr.base, tr.end), nil
		}
		n = nd.parent
	}
	return oracle.Answer{}, nil
}
