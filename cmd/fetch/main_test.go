package main

import (
	"testing"
	"time"
)

func TestResolveWindow(t *testing.T) {
	now := time.Date(2026, 11, 28, 15, 4, 5, 0, time.UTC)
	tests := []struct {
		name               string
		opts               options
		wantName, from, to string
		wantCAIDA          string
		wantErr            bool
	}{
		{"incident preset", options{window: "incident"}, "incident",
			"2018-04-24T08:00:00Z", "2018-04-24T16:00:00Z", "2018-04-24", false},
		{"day2 is yesterday UTC", options{window: "day2"}, "day2",
			"2026-11-27T00:00:00Z", "2026-11-28T00:00:00Z", "", false},
		{"pinned preset", options{window: "pinned"}, "pinned",
			"2026-11-07T00:00:00Z", "2026-12-05T00:00:00Z", "", false},
		{"custom range", options{from: "2018-04-24T08:00:00Z", to: "2018-04-24T09:00:00Z"}, "custom",
			"2018-04-24T08:00:00Z", "2018-04-24T09:00:00Z", "", false},
		{"named custom range", options{window: "w", from: "2018-04-24T08:00:00Z", to: "2018-04-24T09:00:00Z"}, "w",
			"2018-04-24T08:00:00Z", "2018-04-24T09:00:00Z", "", false},
		{"preset with explicit range", options{window: "incident", from: "2018-04-24T08:00:00Z", to: "2018-04-24T09:00:00Z"}, "", "", "", "", true},
		{"nothing given", options{}, "", "", "", "", true},
		{"bad time", options{from: "yesterday", to: "2018-04-24T09:00:00Z"}, "", "", "", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := tt.opts
			name, w, err := resolveWindow(&o, now)
			if tt.wantErr {
				if err == nil {
					t.Fatal("want error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if name != tt.wantName || w.From.Format(time.RFC3339) != tt.from || w.To.Format(time.RFC3339) != tt.to || o.caidaDay != tt.wantCAIDA {
				t.Errorf("got %s %s..%s caida %q", name, w.From.Format(time.RFC3339), w.To.Format(time.RFC3339), o.caidaDay)
			}
		})
	}
}
