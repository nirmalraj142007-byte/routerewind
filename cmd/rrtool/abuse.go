package main

// rrtool abuse: the injection and the assertions of failure test F6.
//
//	rrtool abuse -url https://service [-out report.json]
//
// It sends a body over the size cap, one pair over the pair cap, a wrong
// Content-Type and a bad address, then -concurrency bulk requests of
// -pairs pairs at once, each cancelled -cancel-after after its body has been
// written (so that the server has the request: a cancel before that would
// test nothing). It reads the goroutine count from /metrics before the flood,
// during it and every 200 ms after it, and requires it to be back within 2 of
// the baseline within 1 s of the last request ending.
//
// The admin token for /metrics comes from RR_ADMIN_TOKEN; it is never printed.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

type abuseOpts struct {
	url, token  string
	concurrency int
	pairs       int
	cancelAfter time.Duration
}

// reading is one look at /metrics.
type reading struct {
	Phase      string    `json:"phase"` // baseline, flood, after
	At         time.Time `json:"at"`    // when the answer arrived
	MsAfterEnd int64     `json:"ms_after_end,omitempty"`
	Goroutines uint64    `json:"goroutines"`
	RequestID  string    `json:"request_id"` // to find the instance in the logs
	Enrich     uint64    `json:"enrich_count"`
}

type abuseReport struct {
	URL      string            `json:"url"`
	Started  time.Time         `json:"started"`
	Checks   []abuseCheck      `json:"checks"`
	Outcomes map[string]int    `json:"flood_outcomes"`
	Baseline uint64            `json:"baseline_goroutines"`
	Peak     uint64            `json:"peak_goroutines"`
	BackAtMs int64             `json:"back_within_2_after_ms"` // -1: never
	Readings []reading         `json:"readings"`
	Notes    map[string]string `json:"notes"`
}

type abuseCheck struct {
	What string `json:"what"`
	Pass bool   `json:"pass"`
}

func runAbuse(ctx context.Context, args []string, stdout io.Writer) error {
	o := abuseOpts{token: os.Getenv("RR_ADMIN_TOKEN")}
	var out string
	fs := flag.NewFlagSet("abuse", flag.ContinueOnError)
	fs.StringVar(&o.url, "url", "", "service to abuse (required)")
	fs.IntVar(&o.concurrency, "concurrency", 200, "bulk requests at once")
	fs.IntVar(&o.pairs, "pairs", 10_000, "pairs in each")
	fs.DurationVar(&o.cancelAfter, "cancel-after", 20*time.Millisecond, "cancel this long after the body is written")
	fs.StringVar(&out, "out", "", "also write the report as JSON here")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 || o.url == "" || o.concurrency <= 0 || o.pairs <= 0 || o.cancelAfter < 0 {
		return errors.New("usage: rrtool abuse -url <service> [-concurrency 200] [-pairs 10000] [-cancel-after 20ms] [-out file]")
	}
	if o.token == "" {
		return errors.New("abuse: RR_ADMIN_TOKEN is not set: /metrics cannot be read")
	}
	o.url = strings.TrimRight(o.url, "/")
	rep, err := abuse(ctx, o, stdout)
	if out != "" && rep != nil {
		b, merr := json.MarshalIndent(rep, "", "  ")
		if merr == nil {
			merr = os.WriteFile(out, append(b, '\n'), 0o600)
		}
		err = errors.Join(err, merr)
	}
	return err
}

type abuser struct {
	o   abuseOpts
	out io.Writer
	rep *abuseReport
	// Separate connections: a reading must not queue behind the flood.
	load, watch *http.Client
}

func newClient(timeout time.Duration) *http.Client {
	tr, _ := http.DefaultTransport.(*http.Transport)
	return &http.Client{Transport: tr.Clone(), Timeout: timeout}
}

func (a *abuser) check(pass bool, format string, args ...any) {
	what := fmt.Sprintf(format, args...)
	a.rep.Checks = append(a.rep.Checks, abuseCheck{what, pass})
	word := "PASS"
	if !pass {
		word = "FAIL"
	}
	_, _ = fmt.Fprintf(a.out, "%s: %s\n", word, what)
}

// send posts body to path and returns the status.
func (a *abuser) send(ctx context.Context, path, contentType string, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.o.url+path, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := a.load.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func (a *abuser) getJSON(ctx context.Context, path string, auth bool, v any) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.o.url+path, nil)
	if err != nil {
		return "", err
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+a.o.token)
	}
	resp, err := a.watch.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return "", fmt.Errorf("GET %s: %s", path, resp.Status)
	}
	return resp.Header.Get("X-Request-ID"), json.NewDecoder(resp.Body).Decode(v)
}

// read takes one reading of /metrics and keeps it.
func (a *abuser) read(ctx context.Context, phase string, end time.Time) (reading, error) {
	var m struct {
		Routes map[string]struct {
			Count uint64 `json:"count"`
		} `json:"routes"`
		Runtime struct {
			Goroutines uint64 `json:"goroutines"`
		} `json:"runtime"`
	}
	id, err := a.getJSON(ctx, "/metrics", true, &m)
	if err != nil {
		return reading{}, err
	}
	r := reading{Phase: phase, At: time.Now().UTC(), Goroutines: m.Runtime.Goroutines, RequestID: id, Enrich: m.Routes["/v1/enrich"].Count}
	if !end.IsZero() {
		r.MsAfterEnd = time.Since(end).Milliseconds()
	}
	a.rep.Readings = append(a.rep.Readings, r)
	a.rep.Peak = max(a.rep.Peak, r.Goroutines)
	return r, nil
}

// enrichBody is a valid request of n pairs at time t.
func enrichBody(n int, t int64) []byte {
	var b bytes.Buffer
	b.WriteString(`{"pairs":[`)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"ip":"` + strconv.Itoa(1+i%200) + "." + strconv.Itoa(i%251) + `.1.1","t":` + strconv.FormatInt(t, 10) + `}`)
	}
	b.WriteString(`]}`)
	return b.Bytes()
}

// cancelled sends one bulk request and cancels it a moment after it has been
// written; it says how the request ended.
func (a *abuser) cancelled(ctx context.Context, body []byte) string {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var timer *time.Timer
	wrote := false
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			mu.Lock()
			defer mu.Unlock()
			if info.Err == nil && timer == nil {
				wrote = true
				timer = time.AfterFunc(a.o.cancelAfter, cancel)
			}
		},
	})
	status, err := a.send(ctx, "/v1/enrich", "application/json", body)
	mu.Lock()
	defer mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	switch {
	case status != 0:
		return "answered_" + strconv.Itoa(status)
	case errors.Is(err, context.Canceled) && wrote:
		return "cancelled_after_body_sent"
	case errors.Is(err, context.Canceled):
		return "cancelled_before_body_sent"
	default:
		return "transport_error"
	}
}

func abuse(ctx context.Context, o abuseOpts, out io.Writer) (*abuseReport, error) {
	a := &abuser{
		o: o, out: out, load: newClient(60 * time.Second), watch: newClient(15 * time.Second),
		rep: &abuseReport{URL: o.url, Started: time.Now().UTC(), Outcomes: map[string]int{}, BackAtMs: -1, Notes: map[string]string{}},
	}
	var meta struct {
		WindowEnd time.Time `json:"window_end"`
	}
	if _, err := a.getJSON(ctx, "/v1/meta", false, &meta); err != nil {
		return a.rep, fmt.Errorf("abuse: %w", err)
	}
	t := meta.WindowEnd.Add(-24 * time.Hour).Unix()
	body := enrichBody(o.pairs, t)

	status := func(what string, want int, contentType string, b []byte) error {
		got, err := a.send(ctx, "/v1/enrich", contentType, b)
		if err != nil {
			return fmt.Errorf("abuse: %s: %w", what, err)
		}
		a.check(got == want, "%s: want %d, got %d", what, want, got)
		return nil
	}
	big := append([]byte(`{"pairs":[`), bytes.Repeat([]byte(" "), 2<<20)...)
	bad := []byte(`{"pairs":[{"ip":"not-an-ip","t":` + strconv.FormatInt(t, 10) + `}]}`)
	for _, c := range []struct {
		what, contentType string
		want              int
		body              []byte
	}{
		{"2 MiB body", "application/json", http.StatusRequestEntityTooLarge, big},
		{"10,001 pairs", "application/json", http.StatusUnprocessableEntity, enrichBody(10_001, t)},
		{"Content-Type text/plain", "text/plain", http.StatusUnsupportedMediaType, bad},
		{"bad IP", "application/json", http.StatusBadRequest, bad},
		{fmt.Sprintf("control, a valid body of %d pairs (%d bytes)", o.pairs, len(body)), "application/json", http.StatusOK, body},
	} {
		if err := status(c.what, c.want, c.contentType, c.body); err != nil {
			return a.rep, err
		}
	}

	// The baseline: the median of 5 readings, the earlier requests over and
	// their connections closed, so that no idle one is counted in it and then
	// seen to vanish. They are closed again after the flood.
	a.load.CloseIdleConnections()
	var base []uint64
	var last reading
	for range 5 {
		if err := wait(ctx, 200*time.Millisecond); err != nil {
			return a.rep, err
		}
		r, err := a.read(ctx, "baseline", time.Time{})
		if err != nil {
			return a.rep, fmt.Errorf("abuse: baseline: %w", err)
		}
		base, last = append(base, r.Goroutines), r
	}
	slices.Sort(base)
	a.rep.Baseline, a.rep.Peak = base[len(base)/2], 0
	enrichBefore := last.Enrich
	_, _ = fmt.Fprintf(out, "baseline goroutines %d (readings %v)\n", a.rep.Baseline, base)

	var mu sync.Mutex
	var wg sync.WaitGroup
	for range o.concurrency {
		wg.Go(func() {
			outcome := a.cancelled(ctx, body)
			mu.Lock()
			a.rep.Outcomes[outcome]++
			mu.Unlock()
		})
	}
	done := make(chan struct{})
	wg.Go(func() {
		// Readings during the flood show that the work reached the server.
		// Errors here (a 429 at capacity) are counted, not fatal.
		for {
			if err := wait(ctx, 200*time.Millisecond); err != nil {
				return
			}
			select {
			case <-done:
				return
			default:
			}
			if _, err := a.read(ctx, "flood", time.Time{}); err != nil {
				a.rep.Notes["last_flood_reading_error"] = err.Error()
			}
		}
	})
	for {
		mu.Lock()
		n := 0
		for _, c := range a.rep.Outcomes {
			n += c
		}
		mu.Unlock()
		if n == o.concurrency || ctx.Err() != nil {
			break
		}
		if err := wait(ctx, 2*time.Millisecond); err != nil {
			break
		}
	}
	end := time.Now()
	close(done)
	a.load.CloseIdleConnections()
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return a.rep, err
	}
	_, _ = fmt.Fprintf(out, "%d requests, outcomes %v\n", o.concurrency, a.rep.Outcomes)

	for next := end; time.Since(end) < 5*time.Second; next = time.Now().Add(200 * time.Millisecond) {
		if err := wait(ctx, time.Until(next)); err != nil {
			return a.rep, err
		}
		r, err := a.read(ctx, "after", end)
		if err != nil {
			a.rep.Notes["last_after_reading_error"] = err.Error()
			_, _ = fmt.Fprintf(out, "reading failed: %v\n", err)
			continue
		}
		last = r
		_, _ = fmt.Fprintf(out, "  +%d ms: %d goroutines\n", r.MsAfterEnd, r.Goroutines)
		if a.rep.BackAtMs < 0 && r.Goroutines+2 >= a.rep.Baseline && r.Goroutines <= a.rep.Baseline+2 {
			a.rep.BackAtMs = r.MsAfterEnd
		}
	}
	_, _ = fmt.Fprintf(out, "429 answers: %d\n", a.rep.Outcomes["answered_429"])
	reached := last.Enrich - enrichBefore
	a.check(reached > 0, "the flood reached the server: its /v1/enrich count rose by %d (peak %d goroutines)", reached, a.rep.Peak)
	a.check(a.rep.BackAtMs >= 0 && a.rep.BackAtMs <= 1000,
		"goroutines back to %d +/- 2 within 1 s of the last request ending (first such reading at %d ms; -1: never)",
		a.rep.Baseline, a.rep.BackAtMs)
	if got, err := a.send(ctx, "/v1/enrich", "application/json", body); err != nil {
		a.check(false, "a full request after the flood: %v", err)
	} else {
		a.check(got == http.StatusOK, "a full request after the flood: want 200, got %d", got)
	}
	for _, c := range a.rep.Checks {
		if !c.Pass {
			return a.rep, errors.New("abuse: assertions failed")
		}
	}
	return a.rep, nil
}

func wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
