package fetch

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func ts(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func paths(es []Entry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.Path
	}
	return out
}

func TestPlan(t *testing.T) {
	const rv2 = "route-views2/2018.04/"
	tests := []struct {
		name          string
		collector     string
		from, to      string
		updates, ribs bool
		want          []string
	}{
		{
			name: "two hours from an odd hour: 8 updates, RIB before from and the even hour inside",
			from: "2018-04-24T09:00:00Z", to: "2018-04-24T11:00:00Z", updates: true, ribs: true,
			want: []string{
				rv2 + "UPDATES/updates.20180424.0900.bz2", rv2 + "UPDATES/updates.20180424.0915.bz2",
				rv2 + "UPDATES/updates.20180424.0930.bz2", rv2 + "UPDATES/updates.20180424.0945.bz2",
				rv2 + "UPDATES/updates.20180424.1000.bz2", rv2 + "UPDATES/updates.20180424.1015.bz2",
				rv2 + "UPDATES/updates.20180424.1030.bz2", rv2 + "UPDATES/updates.20180424.1045.bz2",
				rv2 + "RIBS/rib.20180424.0800.bz2", rv2 + "RIBS/rib.20180424.1000.bz2",
			},
		},
		{
			name: "two hours on even hours: RIB at to closes the window",
			from: "2018-04-24T08:00:00Z", to: "2018-04-24T10:00:00Z", ribs: true,
			want: []string{rv2 + "RIBS/rib.20180424.0800.bz2", rv2 + "RIBS/rib.20180424.1000.bz2"},
		},
		{
			name: "from is inclusive, to is exclusive for updates",
			from: "2018-04-24T08:00:00Z", to: "2018-04-24T08:15:00Z", updates: true,
			want: []string{rv2 + "UPDATES/updates.20180424.0800.bz2"},
		},
		{
			name: "unaligned from rounds up, file at to excluded",
			from: "2018-04-24T08:07:00Z", to: "2018-04-24T08:30:00Z", updates: true, ribs: true,
			want: []string{rv2 + "UPDATES/updates.20180424.0815.bz2", rv2 + "RIBS/rib.20180424.0800.bz2"},
		},
		{
			name: "one second past a boundary excludes it",
			from: "2018-04-24T08:00:01Z", to: "2018-04-24T08:30:00Z", updates: true,
			want: []string{rv2 + "UPDATES/updates.20180424.0815.bz2"},
		},
		{
			name: "month rollover 2018.04 -> 2018.05",
			from: "2018-04-30T23:30:00Z", to: "2018-05-01T00:30:00Z", updates: true, ribs: true,
			want: []string{
				rv2 + "UPDATES/updates.20180430.2330.bz2", rv2 + "UPDATES/updates.20180430.2345.bz2",
				"route-views2/2018.05/UPDATES/updates.20180501.0000.bz2", "route-views2/2018.05/UPDATES/updates.20180501.0015.bz2",
				rv2 + "RIBS/rib.20180430.2200.bz2", "route-views2/2018.05/RIBS/rib.20180501.0000.bz2",
			},
		},
		{
			name: "non-UTC input is converted",
			from: "2018-04-24T10:00:00+02:00", to: "2018-04-24T10:15:00+02:00", updates: true,
			want: []string{rv2 + "UPDATES/updates.20180424.0800.bz2"},
		},
		{
			name:      "other collector",
			collector: "route-views.linx",
			from:      "2018-04-24T08:00:00Z", to: "2018-04-24T08:15:00Z", updates: true,
			want: []string{"route-views.linx/2018.04/UPDATES/updates.20180424.0800.bz2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.collector
			if c == "" {
				c = DefaultCollector
			}
			got, err := Plan(c, ts(tt.from), ts(tt.to), tt.updates, tt.ribs)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(paths(got), tt.want) {
				t.Errorf("paths:\n got %q\nwant %q", paths(got), tt.want)
			}
		})
	}
}

func TestPlanURLs(t *testing.T) {
	tests := []struct {
		collector, want string
	}{
		{DefaultCollector, "https://archive.routeviews.org/bgpdata/2018.04/UPDATES/updates.20180424.0800.bz2"},
		{"route-views.linx", "https://archive.routeviews.org/route-views.linx/bgpdata/2018.04/UPDATES/updates.20180424.0800.bz2"},
	}
	for _, tt := range tests {
		got, err := Plan(tt.collector, ts("2018-04-24T08:00:00Z"), ts("2018-04-24T08:15:00Z"), true, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].URL != tt.want {
			t.Errorf("%s: got %+v, want URL %s", tt.collector, got, tt.want)
		}
	}
	got, err := Plan(DefaultCollector, ts("2018-04-24T08:00:00Z"), ts("2018-04-24T08:15:00Z"), false, true)
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://archive.routeviews.org/bgpdata/2018.04/RIBS/rib.20180424.0800.bz2"; got[0].URL != want {
		t.Errorf("rib URL %s, want %s", got[0].URL, want)
	}
}

func TestPlanIncidentWindow(t *testing.T) {
	got, err := Plan(DefaultCollector, ts("2018-04-24T08:00:00Z"), ts("2018-04-24T16:00:00Z"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	var updates, ribs int
	for _, e := range got {
		if e.Path[len("route-views2/2018.04/"):][0] == 'U' {
			updates++
		} else {
			ribs++
		}
	}
	if updates != 32 || ribs != 5 {
		t.Errorf("incident window: %d updates, %d RIBs; want 32 and 5", updates, ribs)
	}
}

func TestPlanErrors(t *testing.T) {
	from, to := ts("2018-04-24T08:00:00Z"), ts("2018-04-24T10:00:00Z")
	tests := []struct {
		name          string
		collector     string
		from, to      time.Time
		updates, ribs bool
	}{
		{"empty collector", "", from, to, true, true},
		{"path traversal collector", "../etc", from, to, true, true},
		{"slash in collector", "a/b", from, to, true, true},
		{"from equals to", DefaultCollector, from, from, true, true},
		{"from after to", DefaultCollector, to, from, true, true},
		{"nothing selected", DefaultCollector, from, to, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Plan(tt.collector, tt.from, tt.to, tt.updates, tt.ribs)
			if !errors.Is(err, ErrBadPlan) {
				t.Errorf("err = %v, want ErrBadPlan", err)
			}
		})
	}
}
