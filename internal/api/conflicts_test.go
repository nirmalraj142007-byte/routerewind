package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/nirmalraj142007-byte/routerewind/internal/serve"
	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

func conflictsDoc(gen uint64, ranking string, n int) []byte {
	var items []string
	for i := 1; i <= n; i++ {
		items = append(items, fmt.Sprintf(`{"rank":%d,"child":"10.%d.0.0/24","child_origins":[64500],"ancestor":"10.0.0.0/8","ancestor_origins":[64501],"start":"2018-04-24T11:05:41Z","end":"2018-04-24T13:01:42Z","peers_seen":3,"addresses":256}`, i, i))
	}
	return fmt.Appendf(nil, `{"generation":%d,"ranking":%q,"total":%d,"items":[%s]}`, gen, ranking, n, strings.Join(items, ","))
}

func putConflicts(t *testing.T, st store.Store, name string, b []byte) {
	t.Helper()
	if _, err := st.Create(context.Background(), name, bytes.NewReader(b)); err != nil {
		t.Fatal(err)
	}
}

func TestConflicts(t *testing.T) {
	st, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	putConflicts(t, st, "conflicts/incident-2018/gen-1.json", conflictsDoc(1, "v1", 3))
	putConflicts(t, st, "conflicts/incident-2018/gen-2.json", conflictsDoc(2, "v2.3", 250))
	var holder serve.Holder
	h := NewHandler(testCfg(t), discard(), &holder, fstest.MapFS{}, WithConflicts(NewConflicts(st)))

	get := func(q string) (int, conflictsResponse, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/conflicts"+q, nil))
		var r conflictsResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &r)
		return rec.Code, r, rec.Body.String()
	}

	// The highest generation is served; paging by rank offset.
	code, r, body := get("?dataset=incident-2018&limit=5")
	if code != 200 || r.Generation != 2 || r.Ranking != "v2.3" || r.Total != 250 || len(r.Items) != 5 || r.Items[0].Rank != 1 {
		t.Fatalf("first page: %d %s", code, body)
	}
	if r.NextCursor == nil || *r.NextCursor != "5" {
		t.Fatalf("next_cursor = %v, want 5", r.NextCursor)
	}
	_, r, _ = get("?dataset=incident-2018&limit=100&cursor=200")
	if len(r.Items) != 50 || r.Items[0].Rank != 201 || r.NextCursor != nil {
		t.Fatalf("last page: %d items, first rank %d, next %v", len(r.Items), r.Items[0].Rank, r.NextCursor)
	}
	_, r, _ = get("?dataset=incident-2018&cursor=250")
	if len(r.Items) != 0 || r.NextCursor != nil {
		t.Fatalf("cursor at total: %+v", r)
	}
	// Default limit.
	if _, r, _ = get("?dataset=incident-2018"); len(r.Items) != defaultConflictsLimit {
		t.Fatalf("default limit gave %d items", len(r.Items))
	}

	for _, q := range []string{
		"?dataset=incident-2018&limit=0", "?dataset=incident-2018&limit=101", "?dataset=incident-2018&limit=x",
		"?dataset=incident-2018&cursor=-1", "?dataset=incident-2018&cursor=abc", "?dataset=incident-2018&cursor=251",
	} {
		if code, _, body := get(q); code != http.StatusBadRequest || !strings.Contains(body, `"error"`) {
			t.Errorf("%s: %d %s, want 400", q, code, body)
		}
	}
	if code, _, body := get("?dataset=nope"); code != http.StatusNotFound || !strings.Contains(body, "unknown_dataset") {
		t.Errorf("unknown dataset: %d %s, want 404", code, body)
	}
	// current has no file yet.
	if code, _, _ := get(""); code != http.StatusServiceUnavailable {
		t.Errorf("current without a file: %d, want 503", code)
	}
	// Cached: a file removed after the first read is still served.
	if err := st.Delete(context.Background(), "conflicts/incident-2018/gen-2.json"); err != nil {
		t.Fatal(err)
	}
	if code, r, _ := get("?dataset=incident-2018&limit=1"); code != 200 || r.Generation != 2 {
		t.Errorf("cached read: %d gen %d", code, r.Generation)
	}
}

func TestConflictsCurrentFollowsGeneration(t *testing.T) {
	st, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	putConflicts(t, st, "conflicts/current/gen-7.json", conflictsDoc(7, "v2.3", 2))
	var holder serve.Holder
	holder.Store(buildTestIndex(t)) // generation 7
	h := NewHandler(testCfg(t), discard(), &holder, fstest.MapFS{}, WithConflicts(NewConflicts(st)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/conflicts?dataset=current", nil))
	var r conflictsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || rec.Code != 200 || r.Generation != 7 || len(r.Items) != 2 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	// A new generation re-reads the store and picks the newer file.
	putConflicts(t, st, "conflicts/current/gen-8.json", conflictsDoc(8, "v2.3", 1))
	next := buildTestIndex(t)
	next.Gen = 8
	holder.Store(next)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/conflicts", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || r.Generation != 8 || len(r.Items) != 1 {
		t.Fatalf("after swap: %d %s", rec.Code, rec.Body.String())
	}
}

func TestIncidentDataset(t *testing.T) {
	var cur, inc serve.Holder
	cur.Store(buildTestIndex(t))
	ixInc := buildTestIndex(t)
	ixInc.Gen = 1
	inc.Store(ixInc)
	const q = "/v1/lookup?ip=10.1.2.3&t=1700000100&dataset=incident-2018"

	// Without an incident holder the dataset is unknown.
	h := NewHandler(testCfg(t), discard(), &cur, fstest.MapFS{}, WithClock(freshClock))
	r0 := do(t, h, q)
	_ = r0.Body.Close()
	if r0.StatusCode != http.StatusNotFound {
		t.Fatalf("no incident holder: %d, want 404", r0.StatusCode)
	}

	h = NewHandler(testCfg(t), discard(), &cur, fstest.MapFS{}, WithClock(freshClock), WithIncident(&inc))
	r := do(t, h, q)
	defer func() { _ = r.Body.Close() }()
	var got lookupResponse
	if err := json.NewDecoder(r.Body).Decode(&got); err != nil || r.StatusCode != 200 {
		t.Fatalf("lookup: %d %v", r.StatusCode, err)
	}
	if got.Dataset != "incident-2018" || got.Generation != 1 || len(got.Origins) != 1 || got.Stale {
		t.Fatalf("lookup answer = %+v", got)
	}
	// current still answers from its own generation.
	r2 := do(t, h, "/v1/lookup?ip=10.1.2.3&t=1700000100")
	defer func() { _ = r2.Body.Close() }()
	var cg lookupResponse
	if err := json.NewDecoder(r2.Body).Decode(&cg); err != nil || cg.Generation != 7 {
		t.Fatalf("current: %+v %v", cg, err)
	}
	// enrich takes the dataset too.
	body := `{"dataset":"incident-2018","pairs":[{"ip":"10.1.2.3","t":1700000100}]}`
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/enrich", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	var er enrichResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &er); err != nil || rec.Code != 200 || er.Generation != 1 || len(er.Results) != 1 || er.Results[0].Dataset != "incident-2018" {
		t.Fatalf("enrich: %d %s", rec.Code, rec.Body.String())
	}
	// An unknown dataset is still 404.
	r3 := do(t, h, "/v1/lookup?ip=10.1.2.3&t=1700000100&dataset=x")
	_ = r3.Body.Close()
	if r3.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown dataset: %d", r3.StatusCode)
	}
}

// The newest file is served whatever the serving generation is, with the
// file's own generation and window in the answer (live gen 48, file gen 1).
func TestConflictsCurrentOlderFile(t *testing.T) {
	st, err := store.NewDir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	doc := bytes.Replace(conflictsDoc(1, "v2.3", 3), []byte(`"ranking":"v2.3",`), []byte(`"ranking":"v2.3","from":"2026-11-07T00:00:00Z","to":"2026-12-05T00:00:00Z",`), 1)
	putConflicts(t, st, "conflicts/current/gen-1.json", doc)
	var holder serve.Holder
	ix := buildTestIndex(t)
	ix.Gen = 48
	holder.Store(ix)
	h := NewHandler(testCfg(t), discard(), &holder, fstest.MapFS{}, WithConflicts(NewConflicts(st)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/conflicts?dataset=current&limit=2", nil))
	var r conflictsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if r.Generation != 1 || r.From != "2026-11-07T00:00:00Z" || r.To != "2026-12-05T00:00:00Z" || len(r.Items) != 2 || r.Total != 3 {
		t.Fatalf("answer = %+v, want generation 1 with its own window", r)
	}
	// A newer file than the serving generation is served too.
	putConflicts(t, st, "conflicts/current/gen-49.json", conflictsDoc(49, "v2.3", 1))
	next := buildTestIndex(t)
	next.Gen = 49
	holder.Store(next)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/conflicts?dataset=current", nil))
	if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || r.Generation != 49 {
		t.Fatalf("after swap: %d %s", rec.Code, rec.Body.String())
	}
}
