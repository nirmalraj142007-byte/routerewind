package fetch

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCAIDAEntry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/2018/04/" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`<a href="?C=N;O=D">Name</a>
<a href="routeviews-rv2-20180423-1200.pfx2as.gz">x</a>
<a href="routeviews-rv6-20180424-1200.pfx2as.gz">x</a>
<a href="routeviews-rv2-20180424-1400.pfx2as.gz">x</a>
<a href="routeviews-rv2-20180425-1200.pfx2as.gz">x</a>`))
	}))
	defer srv.Close()

	got, err := CAIDAEntry(t.Context(), srv.Client(), srv.URL, ts("2018-04-24T00:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	want := Entry{
		URL:  srv.URL + "/2018/04/routeviews-rv2-20180424-1400.pfx2as.gz",
		Path: "caida/routeviews-rv2-20180424-1400.pfx2as.gz",
	}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}

	if _, err := CAIDAEntry(t.Context(), srv.Client(), srv.URL, ts("2018-04-26T00:00:00Z")); !errors.Is(err, ErrNoCAIDAFile) {
		t.Errorf("absent day: err = %v, want ErrNoCAIDAFile", err)
	}
	if _, err := CAIDAEntry(t.Context(), srv.Client(), srv.URL, ts("2018-05-01T00:00:00Z")); !errors.Is(err, ErrMissing) {
		t.Errorf("absent month: err = %v, want ErrMissing", err)
	}
}
