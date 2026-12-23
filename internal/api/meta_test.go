package api

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/testutil"
)

func TestMeta(t *testing.T) {
	testutil.NoLeaks(t)
	var holder serve.Holder
	h := NewHandler(testCfg(t), discard(), &holder, fstest.MapFS{}, WithClock(freshClock))
	if rec := request(h, "GET", "/v1/meta", "", ""); rec.Code != 503 || errorOf(t, rec).Code != "not_ready" {
		t.Fatalf("before load: %d %s", rec.Code, rec.Body.String())
	}

	holder.Store(buildTestIndex(t))
	rec := request(h, "GET", "/v1/meta", "", "")
	want := `{"collector":"route-views2","peers_total":17,"window_start":"2023-11-14T22:13:20Z","window_end":"2023-11-14T22:30:00Z",` +
		`"generation":7,"changes_indexed":3,"updates_processed":null,"freshness_lag_s":60,"stale":false,"swapping":false,"degraded":false,` +
		`"code_version":"","server_version":""}`
	if rec.Code != 200 || rec.Body.String() != want {
		t.Errorf("%d\n%s\nwant\n%s", rec.Code, rec.Body.String(), want)
	}

	const genSHA, srvSHA = "8f7435f0773ef87dc5b60700fa06dbfaced9014d", "08ab335900daafdd9630bb9c83d78450caf744b4"
	h = NewHandler(testCfg(t), discard(), &holder, fstest.MapFS{}, WithClock(freshClock), WithServerVersion(srvSHA))
	updates := int64(123)
	holder.Publish(serve.Snapshot{Index: buildTestIndex(t), Meta: serve.Meta{ChangesIndexed: 99, UpdatesProcessed: &updates, CodeVersion: genSHA}})
	holder.SetSwapping(true)
	holder.SetDegraded(true)
	rec = request(h, "GET", "/v1/meta", "", "")
	for _, part := range []string{`"changes_indexed":99`, `"updates_processed":123`, `"swapping":true`, `"degraded":true`,
		`"code_version":"` + genSHA + `"`, `"server_version":"` + srvSHA + `"`} {
		if !strings.Contains(rec.Body.String(), part) {
			t.Errorf("%s missing in %s", part, rec.Body.String())
		}
	}
}

// Every data answer says whether the data is older than the pipeline's worst
// case: lookup, enrich (answer and each result), meta and metrics.
func TestStale(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.AdminToken = testToken
	end := time.Unix(1_700_001_000, 0)
	for _, tc := range []struct {
		lag   time.Duration
		stale bool
	}{
		{time.Minute, false},
		{staleAfter, false},
		{staleAfter + time.Second, true},
		{30 * 24 * time.Hour, true},
	} {
		var holder serve.Holder
		holder.Store(buildTestIndex(t))
		h := NewHandler(cfg, discard(), &holder, fstest.MapFS{}, WithClock(func() time.Time { return end.Add(tc.lag) }))
		bodies := map[string]string{
			"lookup":  request(h, "GET", "/v1/lookup?ip=10.1.2.3&t=1700000100", "", "").Body.String(),
			"enrich":  request(h, "POST", "/v1/enrich", "", pairsBody(2, goodPair)).Body.String(),
			"meta":    request(h, "GET", "/v1/meta", "", "").Body.String(),
			"metrics": request(h, "GET", "/metrics", "Bearer "+testToken, "").Body.String(),
		}
		occurrences := map[string]int{"lookup": 1, "enrich": 3, "meta": 1, "metrics": 1}
		for name, b := range bodies {
			want := `"stale":false`
			if tc.stale {
				want = `"stale":true`
			}
			if got := strings.Count(b, want); got != occurrences[name] {
				t.Errorf("lag %v, %s: %d of %s, want %d: %s", tc.lag, name, got, want, occurrences[name], b)
			}
		}
	}
}

func TestNoCORSAndNoStore(t *testing.T) {
	testutil.NoLeaks(t)
	cfg := testCfg(t)
	cfg.AdminToken = testToken
	var holder serve.Holder
	holder.Store(buildTestIndex(t))
	built := fstest.MapFS{"index.html": {Data: []byte("<html></html>")}}
	noToken := testCfg(t)
	paths := []string{
		"/", "/healthz", "/readyz", "/missing",
		"/v1/lookup?ip=10.1.2.3&t=1700000100", "/v1/lookup?ip=x&t=1", "/v1/enrich", "/v1/meta", "/v1/nope",
		"/metrics", "/debug/pprof/", "/debug/pprof/heap", "/admin/swap", "/admin/crash", "/admin/nope",
	}
	for name, h := range map[string]http.Handler{
		"admin on":  NewHandler(cfg, discard(), &holder, built, WithExit(func(int) {})),
		"admin off": NewHandler(noToken, discard(), &holder, built),
	} {
		for _, path := range paths {
			for _, method := range []string{"GET", "HEAD", "POST", "OPTIONS", "PUT"} {
				for _, auth := range []string{"", "Bearer " + testToken} {
					if strings.Contains(path, "crash") && auth != "" {
						continue
					}
					rec := request(h, method, path, auth, pairsBody(1, goodPair))
					for header := range rec.Header() {
						if strings.HasPrefix(header, "Access-Control-") {
							t.Errorf("%s: %s %s sets %s", name, method, path, header)
						}
					}
					api := strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/admin/") ||
						strings.HasPrefix(path, "/debug/") || path == "/metrics"
					if cc := rec.Header().Get("Cache-Control"); api && cc != "no-store" {
						t.Errorf("%s: %s %s (%d) Cache-Control = %q, want no-store", name, method, path, rec.Code, cc)
					}
				}
			}
		}
	}
}

func TestRequestLogFields(t *testing.T) {
	testutil.NoLeaks(t)
	var logs syncBuffer
	cfg := testCfg(t)
	cfg.AdminToken = testToken
	var holder serve.Holder
	h := NewHandler(cfg, jsonLogger(&logs), &holder, fstest.MapFS{}, WithClock(freshClock))
	idRE := regexp.MustCompile(`^[0-9a-f]{16}$`)

	check := func(route string, status int, generation float64, rec interface{ Header() http.Header }) {
		t.Helper()
		line := logs.requestLine(t, route)
		id, _ := line["request_id"].(string)
		if !idRE.MatchString(id) || id != rec.Header().Get("X-Request-ID") {
			t.Errorf("%s: request_id %q, header %q", route, id, rec.Header().Get("X-Request-ID"))
		}
		if d, ok := line["duration_ms"].(float64); !ok || d < 0 {
			t.Errorf("%s: duration_ms %v", route, line["duration_ms"])
		}
		if line["status"] != float64(status) || line["generation"] != generation {
			t.Errorf("%s: status %v generation %v, want %d %v", route, line["status"], line["generation"], status, generation)
		}
	}

	check("/v1/lookup", 503, 0, request(h, "GET", "/v1/lookup?ip=10.1.2.3&t=1700000100", "", ""))
	holder.Store(buildTestIndex(t))
	check("/v1/lookup", 200, 7, request(h, "GET", "/v1/lookup?ip=10.1.2.3&t=1700000100", "", ""))
	check("/v1/enrich", 200, 7, request(h, "POST", "/v1/enrich", "", pairsBody(1, goodPair)))
	check("/v1/meta", 200, 7, request(h, "GET", "/v1/meta", "", ""))
	check("/healthz", 200, 7, request(h, "GET", "/healthz", "", ""))
	check("/readyz", 200, 7, request(h, "GET", "/readyz", "", ""))
	check("/metrics", 401, 7, request(h, "GET", "/metrics", "", ""))
	check("/debug/pprof/", 200, 7, request(h, "GET", "/debug/pprof/", "Bearer "+testToken, ""))
	check("/", 404, 7, request(h, "GET", "/nothing-here", "", ""))
	check(unmatchedRoute, 405, 7, request(h, "PUT", "/v1/lookup", "", ""))

	var line map[string]any
	for l := range strings.Lines(logs.String()) {
		if err := json.Unmarshal([]byte(l), &line); err != nil {
			t.Fatalf("not JSON: %q", l)
		}
	}
}
