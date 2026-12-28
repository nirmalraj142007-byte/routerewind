package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFaultProxy(t *testing.T) {
	var reached int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		_, _ = io.WriteString(w, "upstream")
	}))
	defer up.Close()
	log := slog.New(slog.DiscardHandler)
	run := func(seed int64) []int {
		p, err := newFaultProxy(up.URL, time.Millisecond, 0.5, seed, "rib.", log)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(p)
		defer srv.Close()
		var out []int
		for _, path := range []string{"/a", "/a", "/a", "/b", "/b", "/b", "/x/rib.1", "/x/rib.1", "/x/rib.1"} {
			resp, err := http.Get(srv.URL + path)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode == http.StatusOK && string(body) != "upstream" {
				t.Fatalf("%s answered %q", path, body)
			}
			out = append(out, resp.StatusCode)
		}
		return out
	}
	first := run(1)
	forwarded := reached
	second := run(1)
	ok := 0
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("same seed, different answers: %v and %v", first, second)
		}
		if first[i] == http.StatusOK {
			ok++
		}
	}
	for _, s := range first[6:] {
		if s != http.StatusServiceUnavailable {
			t.Fatalf("a matching path was answered %d", s)
		}
	}
	if forwarded != ok {
		t.Fatalf("%d requests reached the upstream, %d were answered 200", forwarded, ok)
	}
}

func TestFaultProxyFlags(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	for _, c := range []struct {
		upstream string
		fail     float64
	}{{"ftp://x", 0.5}, {"nonsense", 0.5}, {"https://x", 1.5}} {
		if _, err := newFaultProxy(c.upstream, time.Second, c.fail, 1, "", log); err == nil {
			t.Errorf("%+v: no error", c)
		}
	}
}
