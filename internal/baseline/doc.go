// Package baseline implements comparison baselines for RouteRewind: B0'
// (map of sorted slices, mapslices.go), its two stronger forms B0-map32 (one
// uint32-keyed map per length, map32.go) and B0-trie (the index's bart trie
// over plain slices, trie.go), B3 (periodic snapshots, snapshot.go),
// B2b (checkpoint-plus-replay over persistent bart tables, checkpoint.go), and
// B2 (one persistent bart version per event, with a memory guard,
// perevent.go). B2b and B2 share one event log (eventlog.go), and every
// structure resolves set IDs through its own copy of the set table (sets.go).
package baseline
