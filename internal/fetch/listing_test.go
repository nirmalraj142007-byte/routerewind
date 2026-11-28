package fetch

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestListDirParsesApacheIndex(t *testing.T) {
	page, err := os.ReadFile("testdata/apache_index.html")
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			http.Error(w, "busy", http.StatusServiceUnavailable) // retried
			return
		}
		if r.URL.Path != "/bgpdata/2018.04/UPDATES/" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(page)
	}))
	defer srv.Close()

	got, err := ListDir(t.Context(), srv.Client(), srv.URL+"/bgpdata/2018.04/UPDATES/")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"updates.20180401.0000.bz2",
		"updates.20180401.0015.bz2",
		"updates.20180401.0030.bz2",
		"updates.20180401.0045.bz2",
		"updates.20180401.0100.bz2",
		"updates.20180430.2345.bz2",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}

	if _, err := ListDir(t.Context(), srv.Client(), srv.URL+"/nope/"); !errors.Is(err, ErrMissing) {
		t.Errorf("404 listing: err = %v, want ErrMissing", err)
	}
}

func TestParseHrefs(t *testing.T) {
	tests := []struct {
		name, page string
		want       []string
	}{
		{"double quotes", `<a href="a.gz">a</a>`, []string{"a.gz"}},
		{"single quotes", `<a href='a.gz'>`, []string{"a.gz"}},
		{"bare value", `<a href=a.gz>x</a><a href=b.gz class=x>`, []string{"a.gz", "b.gz"}},
		{"case and spaces", `<A HREF = "a.gz">`, []string{"a.gz"}},
		{"entities", `<a href="a&amp;b.gz">`, []string{"a&b.gz"}},
		{"subdirectory", `<a href="2018/">`, []string{"2018/"}},
		{"drops sort, parent, absolute, fragment, scheme",
			`<a href="?C=N;O=D"><a href="../"><a href="/up/"><a href="#top"><a href="https://x/y"><a href="mailto:a@b">`, nil},
		{"dedupes", `<a href="a"><a href="a"><a href="b">`, []string{"a", "b"}},
		{"unterminated quote", `<a href="a.gz`, nil},
		{"href without value", `<a href>text href= `, nil},
		{"not an attribute", `hrefx="a"`, nil},
		{"non-ASCII before", `İİİ <a href="a.gz">`, []string{"a.gz"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseHrefs([]byte(tt.page)); !slices.Equal(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func FuzzParseHrefs(f *testing.F) {
	if page, err := os.ReadFile("testdata/apache_index.html"); err == nil {
		f.Add(page)
	}
	f.Add([]byte(`<a href="a.gz">`))
	f.Add([]byte(`<a HREF=b class=x><a href='c'>`))
	f.Add([]byte(`href=`))
	f.Fuzz(func(t *testing.T, page []byte) {
		got := parseHrefs(page)
		seen := map[string]bool{}
		for _, h := range got {
			if !keepHref(h) {
				t.Fatalf("returned dropped href %q", h)
			}
			if seen[h] {
				t.Fatalf("duplicate href %q", h)
			}
			seen[h] = true
			if strings.TrimSpace(h) != h {
				t.Fatalf("untrimmed href %q", h)
			}
		}
	})
}
