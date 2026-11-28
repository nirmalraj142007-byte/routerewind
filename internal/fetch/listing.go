package fetch

import (
	"context"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"strings"
)

// maxListing bounds an index page; RouteViews month pages are about 700 KB.
const maxListing = 16 << 20

// ListDir fetches an Apache-style directory index and returns the relative
// href targets it links to, in page order without duplicates. Sort links
// ("?C=N;O=D"), fragments, the parent directory and absolute links are
// dropped. Transient failures are retried like downloads.
func ListDir(ctx context.Context, c *http.Client, url string) ([]string, error) {
	if c == nil {
		c = http.DefaultClient
	}
	var page []byte
	r := newRetrier(slog.New(slog.DiscardHandler))
	err := r.retry(ctx, url, func(ctx context.Context) error {
		resp, err := get(ctx, c, url)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }() // read-only body
		page, err = io.ReadAll(io.LimitReader(retryableReader{resp.Body}, maxListing))
		if err != nil {
			return fmt.Errorf("read %s: %w", url, err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", url, err)
	}
	return parseHrefs(page), nil
}

// parseHrefs extracts href attribute values from an HTML page without an
// HTML parser: it finds href (any case), an optional-whitespace '=', and a
// double-quoted, single-quoted or bare value.
func parseHrefs(page []byte) []string {
	s := string(page)
	var out []string
	seen := map[string]struct{}{}
	for i := 0; i < len(s); {
		j := indexFoldASCII(s[i:], "href")
		if j < 0 {
			break
		}
		k := skipSpace(s, i+j+len("href"))
		i = k
		if k >= len(s) || s[k] != '=' {
			continue
		}
		k = skipSpace(s, k+1)
		if k >= len(s) {
			break
		}
		var val string
		switch q := s[k]; q {
		case '"', '\'':
			end := strings.IndexByte(s[k+1:], q)
			if end < 0 {
				i = len(s)
				continue
			}
			val = s[k+1 : k+1+end]
			i = k + 1 + end + 1
		default:
			end := k
			for end < len(s) && !isSpace(s[end]) && s[end] != '>' {
				end++
			}
			val = s[k:end]
			i = end
		}
		val = strings.TrimSpace(html.UnescapeString(val))
		if !keepHref(val) {
			continue
		}
		if _, dup := seen[val]; dup {
			continue
		}
		seen[val] = struct{}{}
		out = append(out, val)
	}
	return out
}

func keepHref(v string) bool {
	switch {
	case v == "", v == ".", v == "./":
		return false
	case strings.HasPrefix(v, "?"), strings.HasPrefix(v, "#"), strings.HasPrefix(v, "/"):
		return false
	case v == "..", strings.HasPrefix(v, "../"):
		return false
	case strings.Contains(v, ":"): // scheme (http:, mailto:, javascript:)
		return false
	}
	return true
}

// indexFoldASCII is strings.Index with ASCII case folding of s; needle must
// be lower case. It never changes byte offsets, unlike strings.ToLower.
func indexFoldASCII(s, needle string) int {
	for i := 0; i+len(needle) <= len(s); i++ {
		match := true
		for j := 0; j < len(needle); j++ {
			c := s[i+j]
			if 'A' <= c && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

func skipSpace(s string, i int) int {
	for i < len(s) && isSpace(s[i]) {
		i++
	}
	return i
}
