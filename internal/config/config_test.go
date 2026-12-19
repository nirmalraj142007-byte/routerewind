package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(envFrom(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := Config{
		Addr:            ":8080",
		Env:             "local",
		Store:           "dir",
		Dir:             "./data/store",
		Prefix:          "prod",
		Collector:       "route-views2",
		IncidentSegment: "segments/incident/2018-04-24.rrwd",
		PeersTotal:      17,
		PollInterval:    5 * time.Minute,
		RequestTimeout:  2 * time.Second,
	}
	if cfg != want {
		t.Fatalf("got %+v, want %+v", cfg, want)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := Load(envFrom(map[string]string{
		"PORT":                "9090",
		"RR_ENV":              "prod",
		"RR_STORE":            "gcs",
		"RR_BUCKET":           "b",
		"RR_PREFIX":           "p",
		"RR_COLLECTOR":        "route-views.eqix",
		"RR_PEERS_TOTAL":      "10",
		"RR_POLL_INTERVAL":    "30s",
		"RR_REQUEST_TIMEOUT":  "500ms",
		"RR_ADMIN_TOKEN":      "t",
		"RR_INCIDENT_SEGMENT": "segments/x.rrwd",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Addr != ":9090" || cfg.Env != "prod" || cfg.Store != "gcs" || cfg.Bucket != "b" ||
		cfg.Prefix != "p" ||
		cfg.Collector != "route-views.eqix" || cfg.PeersTotal != 10 ||
		cfg.PollInterval != 30*time.Second ||
		cfg.RequestTimeout != 500*time.Millisecond || cfg.AdminToken != "t" ||
		cfg.IncidentSegment != "segments/x.rrwd" {
		t.Fatalf("unexpected config %+v", cfg)
	}
}

func TestLoadInvalid(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantVar string
	}{
		{"bad port", map[string]string{"PORT": "abc"}, "PORT"},
		{"port out of range", map[string]string{"PORT": "70000"}, "PORT"},
		{"bad env", map[string]string{"RR_ENV": "staging"}, "RR_ENV"},
		{"store s3", map[string]string{"RR_STORE": "s3"}, "RR_STORE"},
		{"gcs without bucket", map[string]string{"RR_STORE": "gcs"}, "RR_BUCKET"},
		{"bad poll interval", map[string]string{"RR_POLL_INTERVAL": "soon"}, "RR_POLL_INTERVAL"},
		{"negative poll interval", map[string]string{"RR_POLL_INTERVAL": "-1m"}, "RR_POLL_INTERVAL"},
		{"bad request timeout", map[string]string{"RR_REQUEST_TIMEOUT": "2"}, "RR_REQUEST_TIMEOUT"},
		{"bad peers total", map[string]string{"RR_PEERS_TOTAL": "ten"}, "RR_PEERS_TOTAL"},
		{"zero peers total", map[string]string{"RR_PEERS_TOTAL": "0"}, "RR_PEERS_TOTAL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(envFrom(tt.env))
			if err == nil {
				t.Fatal("expected error")
			}
			if !errors.Is(err, ErrInvalid) {
				t.Errorf("error %v does not wrap ErrInvalid", err)
			}
			if !strings.Contains(err.Error(), tt.wantVar) {
				t.Errorf("error %q does not name %s", err, tt.wantVar)
			}
		})
	}
}
