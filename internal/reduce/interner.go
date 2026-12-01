// Package reduce turns per-peer BGP updates and session state changes into
// union-level origin-set changes per prefix.
package reduce

import (
	"encoding/binary"
	"slices"
)

// Interner assigns deterministic uint32 IDs to sorted, unique ASN sets in
// first-seen order. Set ID 0 is reserved for the empty set (withdrawn).
type Interner struct {
	sets  [][]uint32
	byKey map[string]uint32
}

// NewInterner returns an Interner with set ID 0 initialized as the empty set.
func NewInterner() *Interner {
	return &Interner{
		sets:  [][]uint32{nil},
		byKey: map[string]uint32{"": 0},
	}
}

// Intern returns the canonical ID for sortedASNs, assigning the next ID on
// first sight. sortedASNs must be sorted and unique (strictly increasing);
// Intern copies it before storing.
func (in *Interner) Intern(sortedASNs []uint32) uint32 {
	if len(sortedASNs) == 0 {
		return 0
	}
	for i := 1; i < len(sortedASNs); i++ {
		if sortedASNs[i] <= sortedASNs[i-1] {
			panic("reduce: Interner.Intern input must be sorted and unique")
		}
	}

	// Fast path avoids heap allocation on map lookup hits for small sets.
	var stack [16]byte
	var key []byte
	if len(sortedASNs) <= 4 {
		key = stack[:len(sortedASNs)*4]
	} else {
		key = make([]byte, len(sortedASNs)*4)
	}
	for i, asn := range sortedASNs {
		binary.LittleEndian.PutUint32(key[i*4:], asn)
	}
	if id, ok := in.byKey[string(key)]; ok {
		return id
	}

	id := uint32(len(in.sets)) //nolint:gosec // set count bounded well below 2^32
	in.sets = append(in.sets, slices.Clone(sortedASNs))
	in.byKey[string(key)] = id
	return id
}

// Set returns a copy of the ASNs for id, or nil for id 0 or an unknown id.
func (in *Interner) Set(id uint32) []uint32 {
	if int(id) >= len(in.sets) {
		return nil
	}
	return slices.Clone(in.sets[id])
}

// Len returns the number of interned sets, including set ID 0 (the empty set).
func (in *Interner) Len() int {
	return len(in.sets)
}
