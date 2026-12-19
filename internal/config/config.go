// Package config loads RouteRewind server configuration from environment
// variables.
package config

import (
	"errors"
	"fmt"
	"strconv"
	"time"
)

// ErrInvalid is returned (wrapped) when an environment variable holds an
// invalid value. The wrapping message names the variable.
var ErrInvalid = errors.New("invalid configuration")

// Environments.
const (
	EnvLocal = "local"
	EnvProd  = "prod"
)

// Store backends.
const (
	StoreDir = "dir"
	StoreGCS = "gcs"
)

// Config is the server configuration.
type Config struct {
	Addr, Env, Store, Dir, Bucket, Prefix, Collector, AdminToken string
	// IncidentSegment is the store object of the incident-2018 dataset,
	// loaded once at startup (RR_INCIDENT_SEGMENT).
	IncidentSegment              string
	PeersTotal                   int
	PollInterval, RequestTimeout time.Duration
}

// Load reads configuration through getenv (typically os.Getenv), applying
// defaults for unset variables. Any invalid value yields an error that names
// the offending variable and wraps ErrInvalid.
func Load(getenv func(string) string) (Config, error) {
	get := func(key, def string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return def
	}

	var cfg Config

	port := get("PORT", "8080")
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return Config{}, invalid("PORT", port, "must be an integer in 1..65535")
	}
	cfg.Addr = ":" + port

	cfg.Env = get("RR_ENV", EnvLocal)
	if cfg.Env != EnvLocal && cfg.Env != EnvProd {
		return Config{}, invalid("RR_ENV", cfg.Env, "allowed: local, prod")
	}

	cfg.Store = get("RR_STORE", StoreDir)
	if cfg.Store != StoreDir && cfg.Store != StoreGCS {
		return Config{}, invalid("RR_STORE", cfg.Store, "allowed: dir, gcs")
	}

	cfg.Dir = get("RR_DIR", "./data/store")
	cfg.Bucket = getenv("RR_BUCKET")
	if cfg.Store == StoreGCS && cfg.Bucket == "" {
		return Config{}, invalid("RR_BUCKET", "", "required when RR_STORE=gcs")
	}
	cfg.Prefix = get("RR_PREFIX", "prod")
	cfg.Collector = get("RR_COLLECTOR", "route-views2")
	cfg.IncidentSegment = get("RR_INCIDENT_SEGMENT", "segments/incident/2018-04-24.rrwd")

	peersRaw := get("RR_PEERS_TOTAL", "17")
	peers, err := strconv.Atoi(peersRaw)
	if err != nil || peers < 1 {
		return Config{}, invalid("RR_PEERS_TOTAL", peersRaw, "must be a positive integer")
	}
	cfg.PeersTotal = peers

	cfg.AdminToken = getenv("RR_ADMIN_TOKEN")

	if cfg.PollInterval, err = duration(get, "RR_POLL_INTERVAL", "5m"); err != nil {
		return Config{}, err
	}
	if cfg.RequestTimeout, err = duration(get, "RR_REQUEST_TIMEOUT", "2s"); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func duration(get func(string, string) string, key, def string) (time.Duration, error) {
	raw := get(key, def)
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, invalid(key, raw, "must be a positive Go duration such as 2s or 5m")
	}
	return d, nil
}

func invalid(key, val, why string) error {
	return fmt.Errorf("config: %s=%q: %s: %w", key, val, why, ErrInvalid)
}
