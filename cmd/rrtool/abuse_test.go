package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http/httptest"
	"net/netip"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/api"
	"github.com/nirmalraj142007-byte/routerewind/internal/config"
	"github.com/nirmalraj142007-byte/routerewind/internal/index"
	"github.com/nirmalraj142007-byte/routerewind/internal/reduce"
	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
)

// TestAbuse runs the F6 driver against the real handler.
func TestAbuse(t *testing.T) {
	ix, err := index.Build(1_700_000_000, 1_700_200_000, []reduce.Change{
		{T: 1_700_000_000, Prefix: netip.MustParsePrefix("10.0.0.0/8"), Set: 1, PeersSeen: 3},
	}, [][]uint32{nil, {64496}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	holder := &serve.Holder{}
	holder.Store(ix)
	cfg := config.Config{AdminToken: "test-token", RequestTimeout: 2 * time.Second, PeersTotal: 3}
	srv := httptest.NewServer(api.NewHandler(cfg, slog.New(slog.DiscardHandler), holder, fstest.MapFS{}))
	defer srv.Close()

	var out bytes.Buffer
	o := abuseOpts{url: srv.URL, token: cfg.AdminToken, concurrency: 20, pairs: 10_000, cancelAfter: time.Millisecond}
	rep, err := abuse(t.Context(), o, &out)
	// The goroutine bound is the script's to assert on the real service; the
	// requests and their answers are checked here.
	if rep == nil || len(rep.Checks) < 8 {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, c := range rep.Checks[:5] {
		if !c.Pass {
			t.Errorf("%s", c.What)
		}
	}
	total := 0
	for _, n := range rep.Outcomes {
		total += n
	}
	if total != o.concurrency || rep.Baseline == 0 || len(rep.Readings) < 6 {
		t.Fatalf("%d outcomes, baseline %d, %d readings: %v\n%s", total, rep.Baseline, len(rep.Readings), err, out.String())
	}
	t.Log(out.String())
}

func TestAbuseNeedsToken(t *testing.T) {
	t.Setenv("RR_ADMIN_TOKEN", "")
	if err := runAbuse(t.Context(), []string{"-url", "http://localhost:1"}, io.Discard); err == nil {
		t.Fatal("no error")
	}
}
