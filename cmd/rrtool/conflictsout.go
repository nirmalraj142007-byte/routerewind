package main

// The conflicts file the server serves (GET /v1/conflicts): written to the
// directory store as conflicts/<dataset>/gen-<N>.json (revision 0) or
// gen-<N>.r<R>.json (revision R) and uploaded to the bucket under the same
// name. N is the index generation the conflicts were found in. A file is
// created once; an existing one with other bytes is an error, so no file is
// ever replaced: a new ranking or triage of the same generation is a new
// revision.

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	"github.com/nirmalraj142007-byte/routerewind/internal/store"
)

// rankingV23Commit is the registration commit of ranking v2.3 (DDR-14).
const rankingV23Commit = "8174bbe"

type servedItem struct {
	Rank            int      `json:"rank"`
	Child           string   `json:"child"`
	ChildOrigins    []uint32 `json:"child_origins"`
	Ancestor        string   `json:"ancestor"`
	AncestorOrigins []uint32 `json:"ancestor_origins"`
	Start           string   `json:"start"`
	End             string   `json:"end"`
	PeersSeen       uint8    `json:"peers_seen"`
	Addresses       uint64   `json:"addresses"`
	Novel           bool     `json:"novel"`
	Spread60        uint8    `json:"spread_60s"`
	Unrelated       bool     `json:"unrelated"`
	Evidence        any      `json:"evidence,omitempty"`
}

type servedConflicts struct {
	Dataset       string       `json:"dataset"`
	Generation    uint64       `json:"generation"`
	Revision      uint64       `json:"revision,omitempty"`
	Ranking       string       `json:"ranking"`
	RankingCommit string       `json:"ranking_commit"`
	From          string       `json:"from"`
	To            string       `json:"to"`
	NRanked       int          `json:"n_ranked"` // conflicts that began in the window; Items may be the top of them
	Total         int          `json:"total"`    // len(Items)
	Items         []servedItem `json:"items"`
}

type conflictsDest struct {
	st     store.Store
	bucket string
	upload bool
}

// writeServedConflicts writes doc to the store and, when asked, the bucket,
// and returns the object locations.
func (d conflictsDest) write(ctx context.Context, storeDir string, doc servedConflicts) ([]string, error) {
	doc.Total = len(doc.Items)
	b, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		return nil, fmt.Errorf("conflicts: %w", err)
	}
	b = append(b, '\n')
	name := conflictsObject(doc.Dataset, doc.Generation, doc.Revision)
	if err := createOnce(ctx, d.st, name, b); err != nil {
		return nil, err
	}
	out := []string{path.Join(storeDir, name)}
	if d.upload {
		dst, err := uploadConflicts(ctx, d.bucket, name, b)
		if err != nil {
			return out, err
		}
		out = append(out, dst)
	}
	return out, nil
}

func (d conflictsDest) String() string { return strings.TrimSpace(d.bucket) }

// conflictsObject is the object name of revision rev of the conflicts of
// generation gen.
func conflictsObject(dataset string, gen, rev uint64) string {
	if rev == 0 {
		return path.Join("conflicts", dataset, fmt.Sprintf("gen-%d.json", gen))
	}
	return path.Join("conflicts", dataset, fmt.Sprintf("gen-%d.r%d.json", gen, rev))
}
