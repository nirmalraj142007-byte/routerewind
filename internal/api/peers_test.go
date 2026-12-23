package api

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/index/indextest"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

// incidentTestIndex is a 32-peer index like the incident-2018 dataset: the
// hijacked /24 seen by 1 peer under a /23 seen by all 32.
func incidentTestIndex(t *testing.T) *index.Index {
	t.Helper()
	const base, end = int64(1524556800), int64(1524585600) // 2018-04-24 08:00 to 16:00 UTC
	ix, err := index.Build(base, end, []reduce.Change{
		{T: uint32(base + 60), Prefix: netip.MustParsePrefix("205.251.192.0/23"), Set: 1, PeersSeen: 32},
		{T: uint32(base + 3941), Prefix: netip.MustParsePrefix("205.251.192.0/24"), Set: 2, PeersSeen: 1},
	}, indextest.Sets(), nil)
	if err != nil {
		t.Fatal(err)
	}
	ix.Gen = 1
	return ix
}

// TestPeersTotalPerDataset: peers_total and the semantics line come from
// each dataset's own peer count (current 17, from its manifest; incident-2018
// 32, from its index), not from RR_PEERS_TOTAL, which is set to 5 here.
func TestPeersTotalPerDataset(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.PeersTotal = 5
	var cur serve.Holder
	// As the poller publishes a generation whose manifest lists 17 peers.
	cur.Publish(serve.Snapshot{Index: buildTestIndex(t), Meta: serve.Meta{PeersTotal: 17}})
	inc := &serve.Holder{}
	inc.Store(incidentTestIndex(t)) // as the server loads the incident segment
	h := NewHandler(cfg, discard(), &cur, fstest.MapFS{}, WithClock(freshClock), WithIncident(inc))

	for _, tc := range []struct {
		dataset, ip, t string
		seen, total    int
	}{
		{"current", "10.1.2.3", "1700000100", 3, 17},
		{"current", "10.9.9.9", "1700000100", 17, 17},
		{"incident-2018", "205.251.192.1", "2018-04-24T11:30:00Z", 1, 32},
		{"incident-2018", "205.251.193.1", "2018-04-24T11:30:00Z", 32, 32},
	} {
		t.Run(tc.dataset+"/"+tc.ip, func(t *testing.T) {
			check := func(where string, got lookupResponse) {
				t.Helper()
				want := "announced as seen by " + strconv.Itoa(tc.seen) + " of " + strconv.Itoa(tc.total) + " peers"
				if got.PeersTotal != tc.total || got.PeersSeen == nil || *got.PeersSeen != tc.seen || !strings.HasPrefix(got.Semantics, want) {
					t.Errorf("%s: peers_seen %v, peers_total %d, semantics %q; want %d of %d", where, got.PeersSeen, got.PeersTotal, got.Semantics, tc.seen, tc.total)
				}
			}
			r := do(t, h, "/v1/lookup?ip="+tc.ip+"&t="+tc.t+"&dataset="+tc.dataset)
			defer func() { _ = r.Body.Close() }()
			if r.StatusCode != http.StatusOK {
				t.Fatalf("lookup status %d", r.StatusCode)
			}
			var got lookupResponse
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Fatal(err)
			}
			check("lookup", got)

			rec := post(h, "/v1/enrich", "application/json", strings.NewReader(
				`{"dataset":"`+tc.dataset+`","pairs":[{"ip":"`+tc.ip+`","t":"`+tc.t+`"}]}`))
			if rec.Code != http.StatusOK {
				t.Fatalf("enrich status %d: %s", rec.Code, rec.Body)
			}
			var er enrichResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &er); err != nil || len(er.Results) != 1 {
				t.Fatalf("enrich body %s: %v", rec.Body, err)
			}
			check("enrich", er.Results[0])
		})
	}

	// A miss in the incident dataset is "none of 32".
	r := do(t, h, "/v1/lookup?ip=8.8.8.8&t=2018-04-24T11:30:00Z&dataset=incident-2018")
	defer func() { _ = r.Body.Close() }()
	var miss lookupResponse
	if err := json.NewDecoder(r.Body).Decode(&miss); err != nil {
		t.Fatal(err)
	}
	if miss.PeersTotal != 32 || !strings.HasPrefix(miss.Semantics, "no announcement seen by any of 32 peers") {
		t.Errorf("incident miss: peers_total %d, semantics %q", miss.PeersTotal, miss.Semantics)
	}

	// /v1/meta describes current: 17.
	mr := do(t, h, "/v1/meta")
	defer func() { _ = mr.Body.Close() }()
	var meta metaResponse
	if err := json.NewDecoder(mr.Body).Decode(&meta); err != nil {
		t.Fatal(err)
	}
	if meta.PeersTotal != 17 {
		t.Errorf("meta peers_total %d, want 17", meta.PeersTotal)
	}
}

// TestPeersTotalFallback: a segment without peers_seen and no manifest peer
// list falls back to RR_PEERS_TOTAL.
func TestPeersTotalFallback(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.PeersTotal = 5
	ix := buildTestIndex(t)
	ix.PeersSeen = make([]uint8, len(ix.Ev)) // as Load gives a version-2 segment
	var old serve.Holder
	old.Store(ix)
	r := do(t, NewHandler(cfg, discard(), &old, fstest.MapFS{}, WithClock(freshClock)), "/v1/lookup?ip=10.1.2.3&t=1700000100")
	defer func() { _ = r.Body.Close() }()
	var got lookupResponse
	if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.PeersTotal != 5 {
		t.Errorf("peers_total %d, want the configured 5", got.PeersTotal)
	}
}
