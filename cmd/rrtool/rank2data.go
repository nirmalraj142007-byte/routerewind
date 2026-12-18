package main

// Inputs of rrtool rank2 beyond the window itself: the Novel lookback
// (History), the CAIDA relationship sources (v2.3) and the DDR-14 victim
// space. Every file read here must be in the lock with a matching SHA-256.

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/nirmalraj142007-byte/routerewind/internal/detect"
	"github.com/nirmalraj142007-byte/routerewind/internal/fetch"
	"github.com/nirmalraj142007-byte/routerewind/internal/ingest"
	"github.com/nirmalraj142007-byte/routerewind/internal/mrt"
)

// lockedBytes reads root/rel and checks it against the lock entry for rel.
func lockedBytes(sums map[string]fetch.Entry, root, rel string) ([]byte, string, error) {
	e, ok := sums[rel]
	if !ok {
		return nil, "", fmt.Errorf("rank2: %s is not in the lock", rel)
	}
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel))) //nolint:gosec // operator-supplied data root
	if err != nil {
		return nil, "", fmt.Errorf("rank2: %w", err)
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); got != e.SHA256 {
		return nil, "", fmt.Errorf("rank2: %s: SHA-256 %s, lock says %s", rel, got, e.SHA256)
	}
	return b, e.SHA256, nil
}

type historyInfo struct {
	Days    int    `json:"days"`
	Dump    string `json:"table_dump"`
	Until   string `json:"until"`
	Files   int    `json:"files"`
	Pairs   int    `json:"prefix_origin_pairs"`
	Errors  int    `json:"records_failed_to_decode"`
	Comment string `json:"comment"`
}

// readHistory collects the (prefix, origin) pairs the selected peers
// announced for IPv4 prefixes in [dump, from), where dump is the last table
// dump at or before from minus days: that dump plus every update file
// starting in [dump, from). Later dumps are not read (each incident has only
// the first one). Files are decoded in parallel: the result is a set, so
// order does not matter.
func readHistory(ctx context.Context, src ingest.DirSource, sums map[string]fetch.Entry, root, collector string,
	from time.Time, days int, peers []mrt.PeerKey,
) (*detect.History, historyInfo, error) {
	info := historyInfo{Days: days, Until: from.UTC().Format(time.RFC3339),
		Comment: "Novel lookback: origins the selected peers announced, from the last table dump at or before (window start - days) to the window start"}
	hfrom := from.Add(-time.Duration(days) * 24 * time.Hour)
	files, err := src.Files(ctx, hfrom.Add(-3*time.Hour), from)
	if err != nil {
		return nil, info, fmt.Errorf("rank2: history: %w", err)
	}
	var dump ingest.FileRef
	for _, f := range files {
		if f.Kind == ingest.KindRIB && !f.Start.After(hfrom) {
			dump = f
		}
	}
	if dump.Name == "" {
		return nil, info, fmt.Errorf("rank2: history: no table dump at or before %s", hfrom.UTC().Format(time.RFC3339))
	}
	info.Dump = dump.Name
	use := []ingest.FileRef{dump}
	for _, f := range files {
		if f.Kind == ingest.KindUpdates && !f.Start.Before(dump.Start) && f.Start.Before(from) {
			use = append(use, f)
		}
	}
	for _, f := range use { // every file must be locked
		if _, _, err := lockedBytes(sums, root, path.Join(collector, f.Name)); err != nil {
			return nil, info, err
		}
	}
	info.Files = len(use)
	want := make(map[mrt.PeerKey]bool, len(peers))
	for _, p := range peers {
		want[p] = true
	}
	lo, hi := dump.Start.Unix(), from.Unix()

	h := detect.NewHistory()
	var mu sync.Mutex
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(runtime.NumCPU()/2, 1))
	for _, f := range use {
		g.Go(func() error {
			local := detect.NewHistory()
			rc, err := src.Open(gctx, f)
			if err != nil {
				return fmt.Errorf("rank2: history: %w", err)
			}
			defer func() { _ = rc.Close() }() // read-only
			var st mrt.Stats
			if f.Kind == ingest.KindRIB {
				st, err = mrt.ReadRIB(gctx, rc, func(e mrt.RIBEntry) error {
					if want[e.Peer] && e.Prefix.Addr().Is4() {
						local.Add(e.Prefix, e.Origin)
					}
					return nil
				})
			} else {
				st, err = mrt.ReadUpdates(gctx, rc, func(u mrt.Update) error {
					if t := int64(u.T); !u.Withdraw && want[u.Peer] && u.Prefix.Addr().Is4() && t >= lo && t < hi {
						local.Add(u.Prefix, u.Origin)
					}
					return nil
				}, nil)
			}
			if err != nil {
				return fmt.Errorf("rank2: history: %s: %w", f.Name, err)
			}
			mu.Lock()
			h.Merge(local)
			info.Errors += st.Errors
			mu.Unlock()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, info, err
	}
	h.Seal()
	info.Pairs = h.Len()
	return h, info, nil
}

type caidaInfo struct {
	ASRel       string `json:"as_rel_file,omitempty"`
	ASRelSHA256 string `json:"as_rel_sha256,omitempty"`
	P2CLinks    int    `json:"p2c_links"`
	AS2Org      string `json:"as2org_file,omitempty"`
	AS2OrgSHA   string `json:"as2org_sha256,omitempty"`
	OrgASes     int    `json:"as2org_ases"`
	Comment     string `json:"comment"`
	Attribution string `json:"attribution"`
}

// loadRelations reads the CAIDA AS Relationships (serial-1, bz2) and AS
// Organizations (txt.gz) snapshots named by asrel and as2org (paths under
// root/caida; "" = the source is absent). Only provider-customer ("-1")
// links are kept.
func loadRelations(ctx context.Context, sums map[string]fetch.Entry, root, asrel, as2org string) (*detect.Relations, caidaInfo, error) {
	r := &detect.Relations{}
	info := caidaInfo{
		Comment: "latest snapshot whose archive timestamp precedes the window; absent when none (DDR-14)",
		Attribution: "The CAIDA AS Relationships Dataset, https://www.caida.org/catalog/datasets/as-relationships/ ; " +
			"The CAIDA AS Organizations Dataset, https://www.caida.org/catalog/datasets/as-organizations , doi:10.21986/CAIDA.DATA.AS-TO-ORG-MAPPING",
	}
	if asrel != "" {
		b, sum, err := lockedBytes(sums, root, path.Join("caida", asrel))
		if err != nil {
			return nil, info, err
		}
		info.ASRel, info.ASRelSHA256 = asrel, sum
		err = eachLine(ctx, bzip2.NewReader(bytes.NewReader(b)), func(f []string) error {
			if len(f) >= 3 && f[2] == "-1" {
				p, err1 := strconv.ParseUint(f[0], 10, 32)
				c, err2 := strconv.ParseUint(f[1], 10, 32)
				if err1 != nil || err2 != nil {
					return fmt.Errorf("rank2: %s: bad line %q", asrel, strings.Join(f, "|"))
				}
				r.AddP2C(uint32(p), uint32(c))
			}
			return nil
		})
		if err != nil {
			return nil, info, err
		}
		info.P2CLinks = r.Links()
	}
	if as2org != "" {
		b, sum, err := lockedBytes(sums, root, path.Join("caida", as2org))
		if err != nil {
			return nil, info, err
		}
		info.AS2Org, info.AS2OrgSHA = as2org, sum
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			return nil, info, fmt.Errorf("rank2: %s: %w", as2org, err)
		}
		aut := false
		err = eachLineRaw(ctx, zr, func(line string) error {
			if strings.HasPrefix(line, "# format:") {
				aut = strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(line, "# format:")), "aut|")
				return nil
			}
			if !aut || strings.HasPrefix(line, "#") {
				return nil
			}
			f := strings.Split(line, "|")
			if len(f) < 4 {
				return nil
			}
			a, err := strconv.ParseUint(f[0], 10, 32)
			if err != nil {
				return fmt.Errorf("rank2: %s: bad aut line %q", as2org, line)
			}
			r.SetOrg(uint32(a), f[3])
			return nil
		})
		if err != nil {
			return nil, info, err
		}
		info.OrgASes = r.Orgs()
	}
	return r, info, nil
}

// eachLine calls fn with the |-separated fields of each non-comment line.
func eachLine(ctx context.Context, r io.Reader, fn func([]string) error) error {
	return eachLineRaw(ctx, r, func(line string) error {
		if line == "" || strings.HasPrefix(line, "#") {
			return nil
		}
		return fn(strings.Split(line, "|"))
	})
}

func eachLineRaw(ctx context.Context, r io.Reader, fn func(string) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for n := 0; sc.Scan(); n++ {
		if n%100000 == 0 {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("rank2: %w", err)
			}
		}
		if err := fn(sc.Text()); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("rank2: %w", err)
	}
	return nil
}

// victimSpec is one incident of results/raw/detector/v2-victims.json.
type victimSpec struct {
	ID       string   `json:"id"`
	Hijacker uint32   `json:"hijacker"`
	Prefixes []string `json:"prefixes"`
	ASNs     []uint32 `json:"victim_asns"`
}

// victimSpace is DDR-14's victim space for one incident: listed prefixes
// and the prefixes the victim ASNs originated in the window's first table
// dump (selected peers).
type victimSpace struct {
	hijacker uint32
	asns     map[uint32]bool
	pfx      map[netip.Prefix]bool
}

func loadVictims(p, id string) (*victimSpace, error) {
	b, err := os.ReadFile(p) //nolint:gosec // operator-supplied path
	if err != nil {
		return nil, fmt.Errorf("rank2: %w", err)
	}
	var doc struct {
		Incidents []victimSpec `json:"incidents"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("rank2: %s: %w", p, err)
	}
	for _, s := range doc.Incidents {
		if s.ID != id {
			continue
		}
		v := &victimSpace{hijacker: s.Hijacker, asns: map[uint32]bool{}, pfx: map[netip.Prefix]bool{}}
		for _, a := range s.ASNs {
			v.asns[a] = true
		}
		for _, x := range s.Prefixes {
			q, err := netip.ParsePrefix(x)
			if err != nil {
				return nil, fmt.Errorf("rank2: %s: %w", p, err)
			}
			v.pfx[q.Masked()] = true
		}
		return v, nil
	}
	return nil, fmt.Errorf("rank2: %s has no incident %q", p, id)
}

// contains reports whether c equals or lies inside a victim prefix.
func (v *victimSpace) contains(c netip.Prefix) bool {
	for bits := c.Bits(); bits >= 0; bits-- {
		if v.pfx[netip.PrefixFrom(c.Addr(), bits).Masked()] {
			return true
		}
	}
	return false
}
