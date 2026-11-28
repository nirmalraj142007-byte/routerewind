package fetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"
)

// CAIDABase is the CAIDA RouteViews prefix2as dataset root.
const CAIDABase = "https://publicdata.caida.org/datasets/routing/routeviews-prefix2as"

// ErrNoCAIDAFile means the CAIDA month listing has no route-views2 file for
// the requested day.
var ErrNoCAIDAFile = errors.New("fetch: no CAIDA prefix2as file for day")

// CAIDAEntry finds routeviews-rv2-YYYYMMDD-*.pfx2as.gz for day by listing
// base/YYYY/MM/ and returns its entry, stored under caida/<file>. If the
// listing holds several snapshots for the day, the first in page order is
// used (CAIDA publishes one per day).
func CAIDAEntry(ctx context.Context, c *http.Client, base string, day time.Time) (Entry, error) {
	day = day.UTC()
	dir := base + "/" + day.Format("2006/01") + "/"
	names, err := ListDir(ctx, c, dir)
	if err != nil {
		return Entry{}, fmt.Errorf("caida listing: %w", err)
	}
	prefix := "routeviews-rv2-" + day.Format("20060102") + "-"
	for _, n := range names {
		if strings.HasPrefix(n, prefix) && strings.HasSuffix(n, ".pfx2as.gz") && !strings.Contains(n, "/") {
			return Entry{URL: dir + n, Path: path.Join("caida", n)}, nil
		}
	}
	return Entry{}, fmt.Errorf("%w %s in %s", ErrNoCAIDAFile, day.Format(time.DateOnly), dir)
}
