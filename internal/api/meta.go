package api

import (
	"net/http"
	"time"
)

type metaResponse struct {
	Collector        string `json:"collector"`
	PeersTotal       int    `json:"peers_total"`
	WindowStart      string `json:"window_start"`
	WindowEnd        string `json:"window_end"`
	Generation       uint64 `json:"generation"`
	ChangesIndexed   int64  `json:"changes_indexed"`
	UpdatesProcessed *int64 `json:"updates_processed"` // null when unknown
	FreshnessLagS    int64  `json:"freshness_lag_s"`
	Stale            bool   `json:"stale"`
	Swapping         bool   `json:"swapping"`
	Degraded         bool   `json:"degraded"`
	CodeVersion      string `json:"code_version"`   // git SHA that built the generation; "" when unknown
	ServerVersion    string `json:"server_version"` // git SHA of this server binary; "" when unknown
}

func (s *server) meta(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	g, ok := s.ready.(generations)
	snap := s.snapshot()
	if !ok || snap == nil {
		setServerTiming(w, start)
		writeError(w, http.StatusServiceUnavailable, "not_ready", "index is not loaded", "")
		return
	}
	ix := snap.Index
	info(r).generation = ix.Gen
	_, degraded, _ := s.ready.Ready()
	writeTimed(w, start, http.StatusOK, metaResponse{
		Collector:        s.cfg.Collector,
		PeersTotal:       s.peersTotal(snap),
		WindowStart:      rfc3339(ix.Base),
		WindowEnd:        rfc3339(ix.End),
		Generation:       ix.Gen,
		ChangesIndexed:   snap.Meta.ChangesIndexed,
		UpdatesProcessed: snap.Meta.UpdatesProcessed,
		FreshnessLagS:    int64(s.freshnessLag(ix) / time.Second),
		Stale:            s.stale(ix),
		Swapping:         g.Swapping(),
		Degraded:         degraded,
		CodeVersion:      snap.Meta.CodeVersion,
		ServerVersion:    s.serverVersion,
	})
}
