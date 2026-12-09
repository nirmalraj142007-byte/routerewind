package segment

import (
	"context"
	"net/netip"
	"os"
	"testing"
	"time"
)

// samplePath is the one-day segment of real RouteViews data that `make
// sample` builds (data/store is gitignored, so CI skips this test).
const samplePath = "../../data/store/segments/local/sample.rrwd"

// The real-data check of peers seen: 8.8.8.8 (Google's 8.8.8.0/24) is
// announced all day, seen by at least 1 and at most the 17 listed peers of
// route-views2 (data/peers.json).
func TestSample_8888PeersSeen(t *testing.T) {
	f, err := os.Open(samplePath)
	if os.IsNotExist(err) {
		t.Skip("no sample segment: run make sample")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	ix, st, err := Load(context.Background(), f, fi.Size())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("sample: P=%d E=%d gaps=%d, validated in %v", len(ix.Prefixes), len(ix.Ev), len(ix.Gaps), st.Validate)
	ip := netip.MustParseAddr("8.8.8.8")
	for at := ix.Base; at < ix.End; at += int64(time.Hour / time.Second) {
		r, err := ix.Lookup(ip, at)
		if err != nil {
			t.Fatal(err)
		}
		if !r.Found {
			t.Fatalf("8.8.8.8 at %s: not announced", time.Unix(at, 0).UTC())
		}
		if r.PeersSeen < 1 || r.PeersSeen > 17 {
			t.Errorf("8.8.8.8 at %s: %v seen by %d peers, want 1..17", time.Unix(at, 0).UTC(), r.Prefix, r.PeersSeen)
		}
	}
}
