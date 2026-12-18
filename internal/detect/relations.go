package detect

// Relations are AS relationships from outside the collector's paths, for
// v2.3's Unrelated signal: provider-customer links (CAIDA AS Relationships,
// serial-1, "-1" lines) and organisations (CAIDA AS Organizations). Either
// source may be absent (no snapshot published before the window): it then
// relates nothing. Peer-to-peer links are not relationships here. The zero
// value relates nothing. Not safe for concurrent writes.
type Relations struct {
	p2c map[[2]uint32]struct{} // {provider, customer}
	org map[uint32]string
}

// AddP2C records that provider gives transit to customer.
func (r *Relations) AddP2C(provider, customer uint32) {
	if r.p2c == nil {
		r.p2c = make(map[[2]uint32]struct{})
	}
	r.p2c[[2]uint32{provider, customer}] = struct{}{}
}

// SetOrg records asn's organisation id.
func (r *Relations) SetOrg(asn uint32, org string) {
	if r.org == nil {
		r.org = make(map[uint32]string)
	}
	r.org[asn] = org
}

// Links and Orgs count the recorded links and AS-to-organisation entries.
func (r *Relations) Links() int { return len(r.p2c) }

// Orgs counts the AS-to-organisation entries.
func (r *Relations) Orgs() int { return len(r.org) }

// Related reports whether a and b are a provider and its customer (either
// way) or belong to the same organisation.
func (r *Relations) Related(a, b uint32) bool {
	if a == b {
		return false
	}
	if _, ok := r.p2c[[2]uint32{a, b}]; ok {
		return true
	}
	if _, ok := r.p2c[[2]uint32{b, a}]; ok {
		return true
	}
	oa, ok := r.org[a]
	return ok && oa != "" && oa == r.org[b]
}

// RelatedAny reports whether some x in xs is Related to some y in ys.
func (r *Relations) RelatedAny(xs, ys []uint32) bool {
	for _, x := range xs {
		for _, y := range ys {
			if r.Related(x, y) {
				return true
			}
		}
	}
	return false
}
