package main

// rrtool profilereport: results/profile.md, the CPU of service rewind split by
// step, from the profiles scripts/profile.sh took.
//
//	rrtool profilereport [-in results/raw/pprof/<date>-profile-cloud.json] [-out results/profile.md] [-go go]
//
// Each sample goes to exactly one step, decided by the functions on its stack
// (classify). The stacks are read with `go tool pprof -traces`.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The steps, in the order the report lists them.
const (
	stepDownload = iota
	stepCRC
	stepBart
	stepValidate
	stepBulkRead
	stepBulkDecode
	stepBulkLookup
	stepBulkEncode
	stepBulkWrite
	stepBulkOther
	stepPoint
	stepLog
	stepGC
	stepProfiler
	stepRest
	stepCount
)

var stepNames = [stepCount]string{
	stepDownload:   "Reload: download (TLS, HTTP/2, copy into the arrays)",
	stepCRC:        "Reload: CRC",
	stepBart:       "Reload: bart rebuild",
	stepValidate:   "Reload: validation",
	stepBulkRead:   "Bulk: reading the request from the socket",
	stepBulkDecode: "Bulk: JSON decoding",
	stepBulkLookup: "Bulk: the 10,000 lookups",
	stepBulkEncode: "Bulk: JSON encoding",
	stepBulkWrite:  "Bulk: response writing",
	stepBulkOther:  "Bulk: other",
	stepPoint:      "Point lookups, whole request",
	stepLog:        "Writing the request log lines",
	stepGC:         "Garbage collection",
	stepProfiler:   "The profiler itself",
	stepRest:       "Go scheduler, other requests and the rest",
}

// Where the stacks of the steps are recognised.
const (
	module   = "github.com/nirmalraj142007-byte/routerewind/internal/"
	fnLoad   = module + "segment.load"
	fnPoller = module + "serve.(*Poller)."
)

var gcFuncs = []string{
	"runtime.gcBgMarkWorker", "runtime.gcAssistAlloc", "runtime.gcStart", "runtime.gcMarkDone",
	"runtime.bgsweep", "runtime.bgscavenge", "runtime.wbBufFlush", "runtime.deductSweepCredit",
}

// classify names the step a stack, leaf first, belongs to.
func classify(stack []string) int {
	has := func(sub string) bool {
		return slices.ContainsFunc(stack, func(f string) bool { return strings.Contains(f, sub) })
	}
	switch {
	case slices.ContainsFunc(gcFuncs, has):
		return stepGC
	case has("runtime/pprof") || has("net/http/pprof"):
		return stepProfiler
	// The line logged after a request is outside the handler timer.
	case has("log/slog."):
		return stepLog
	case has(fnLoad) || has(fnPoller):
		switch {
		case has("hash/crc32"):
			return stepCRC
		case has("github.com/gaissmai/bart"):
			return stepBart
		case has(module + "index.(*Index).Validate"):
			return stepValidate
		}
		return stepDownload
	// The goroutines of the HTTP client's connections: the only calls the
	// service makes are to Cloud Storage.
	case has("http2.(*clientConnReadLoop)") || has("http2.(*ClientConn)") || has("http2.(*clientStream)") || has("http.(*persistConn)"):
		return stepDownload
	case has(module+"api.(*server).enrich") || has(module+"api.(*server).lookupAll"):
		switch {
		case has("net.(*conn).Read"):
			return stepBulkRead
		case has("net.(*conn).Write") || has("http.(*response).Write"):
			return stepBulkWrite
		case has(module + "api.parseEnrich"):
			return stepBulkDecode
		case has("encoding/json.Marshal") || has("encoding/json.(*Encoder)"):
			return stepBulkEncode
		case has(module + "api.(*server).lookupAll"):
			return stepBulkLookup
		}
		return stepBulkOther
	case has(module + "api.(*server).lookup"):
		return stepPoint
	}
	return stepRest
}

// cpuProfile is the CPU time of one profile by step, and the total.
type cpuProfile struct {
	step  [stepCount]time.Duration
	total time.Duration
}

func (p *cpuProfile) add(q cpuProfile) {
	for i := range p.step {
		p.step[i] += q.step[i]
	}
	p.total += q.total
}

// parseTraces reads the output of `go tool pprof -traces -unit=ms`: blocks
// separated by dashed lines, each a value beside the leaf function and then the
// callers, one a line.
func parseTraces(r io.Reader) (cpuProfile, error) {
	var out cpuProfile
	var stack []string
	var value time.Duration
	flush := func() {
		if len(stack) > 0 {
			out.step[classify(stack)] += value
			out.total += value
		}
		stack, value = nil, 0
	}
	lines := bufio.NewScanner(r)
	lines.Buffer(nil, 1<<20)
	inBlocks := false
	for lines.Scan() {
		line := lines.Text()
		if strings.HasPrefix(line, "-----------+") {
			flush()
			inBlocks = true
			continue
		}
		fields := strings.Fields(line)
		if !inBlocks || len(fields) == 0 || strings.HasSuffix(fields[0], ":") {
			continue // the header, or a sample label
		}
		if len(stack) == 0 {
			d, err := time.ParseDuration(fields[0])
			if err != nil || len(fields) < 2 {
				return out, fmt.Errorf("sample value in %q", line)
			}
			value, fields = d, fields[1:]
		}
		stack = append(stack, strings.TrimSuffix(strings.Join(fields, " "), " (inline)"))
	}
	if err := lines.Err(); err != nil {
		return out, fmt.Errorf("read traces: %w", err)
	}
	flush()
	if out.total == 0 {
		return out, errors.New("no samples")
	}
	return out, nil
}

type profileCapture struct {
	Name    string    `json:"name"`
	Reload  bool      `json:"reload"`
	Begin   time.Time `json:"begin"`
	Seconds float64   `json:"seconds"`
	Swaps   int       `json:"forced_swaps_ok"`
}

type profileRun struct {
	Label     string           `json:"label"`
	Traffic   string           `json:"traffic"`
	Execution string           `json:"execution"`
	Captures  []profileCapture `json:"captures"`
}

// captured is one capture with its CPU and the traffic that arrived during it.
type captured struct {
	profileCapture
	cpu           cpuProfile
	points, bulks int
	pointMs       []float64
	loading       float64 // seconds of it during which a reload was running
}

func runProfileReport(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("profilereport", flag.ContinueOnError)
	in := fs.String("in", "", "the <date>-profile-cloud.json that scripts/profile.sh wrote")
	out := fs.String("out", "results/profile.md", "report to write")
	goBin := fs.String("go", "go", "the go command, for go tool pprof")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" {
		return errors.New("profilereport: -in is required")
	}
	var run profileRun
	if err := readJSONFile(*in, &run); err != nil {
		return fmt.Errorf("profilereport: %w", err)
	}
	dir := filepath.Dir(*in)
	prefix := strings.TrimSuffix(*in, "-profile-cloud.json")
	requests, err := readRequestCSV(prefix + "-profile-requestlog-cloud.csv.gz")
	if err != nil {
		return fmt.Errorf("profilereport: %w", err)
	}
	swaps, err := readSwaps(prefix + "-profile-instances-cloud.jsonl")
	if err != nil {
		return fmt.Errorf("profilereport: %w", err)
	}
	var all []captured
	for _, c := range run.Captures {
		file := prefix + "-" + c.Name + "-cloud.pprof"
		cmd := exec.CommandContext(ctx, *goBin, "tool", "pprof", "-traces", "-unit=ms", file) //nolint:gosec // the operator's go and files
		raw, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("profilereport: go tool pprof %s: %w", file, err)
		}
		cpu, err := parseTraces(bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("profilereport: %s: %w", file, err)
		}
		all = append(all, captureOf(c, cpu, requests, swaps))
	}
	report := profileMarkdown(run, all, filepath.ToSlash(dir), filepath.Base(prefix))
	if err := os.WriteFile(*out, report, 0o644); err != nil { //nolint:gosec // a public report
		return fmt.Errorf("profilereport: %w", err)
	}
	if _, err := fmt.Fprintf(stdout, "wrote %s from %d profiles\n", *out, len(all)); err != nil {
		return fmt.Errorf("profilereport: %w", err)
	}
	return nil
}

// captureOf counts the queries that arrived during c, and how long reloads ran
// in it.
func captureOf(c profileCapture, cpu cpuProfile, requests []loggedRequest, swaps []loggedSwap) captured {
	out := captured{profileCapture: c, cpu: cpu}
	from := unixSeconds(c.Begin)
	to := from + c.Seconds
	for _, r := range requests {
		if r.start < from || r.start >= to {
			continue
		}
		switch r.path {
		case routeLookup:
			out.points++
			out.pointMs = append(out.pointMs, r.latencyMs)
		case routeEnrich:
			out.bulks++
		}
	}
	for _, s := range swaps {
		out.loading += max(min(s.at, to)-max(s.at-s.loadMs/1000, from), 0)
	}
	return out
}

func profileMarkdown(run profileRun, all []captured, dir, date string) []byte {
	var b bytes.Buffer
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	seconds := func(d time.Duration) string { return num(d.Seconds(), 2) }

	var quiet, reload captured
	sum := func(into *captured, c captured) {
		into.cpu.add(c.cpu)
		into.Seconds += c.Seconds
		into.points += c.points
		into.bulks += c.bulks
		into.pointMs = append(into.pointMs, c.pointMs...)
		into.loading += c.loading
		into.Swaps += c.Swaps
	}
	for _, c := range all {
		if c.Reload {
			sum(&reload, c)
		} else {
			sum(&quiet, c)
		}
	}

	w("# CPU of the service by step, with and without reloads\n\n")
	w("`cloud`: Cloud Run service `rewind` (1 vCPU, 1 GiB) in us-central1; traffic from %s\n(execution `%s`); profiles from `/debug/pprof/profile` (100 samples a CPU-second), %s.\nFiles: `%s/%s-*`. Written by `go run ./cmd/rrtool profilereport`.\n\n",
		run.Traffic, run.Execution, date, dir, date)
	w("## The captures\n\n")
	w("| Capture | Forced swaps | Reload running (s) | Point lookups | Bulk requests | CPU (s) | Share of one vCPU | Point p99, Cloud Run (ms) |\n")
	w("| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	for _, c := range all {
		w("| `%s` | %d | %s of %.0f | %d | %d | %s | %s%% | %s |\n", c.Name, c.Swaps, num(c.loading, 1), c.Seconds, c.points, c.bulks,
			seconds(c.cpu.total), num(100*c.cpu.total.Seconds()/c.Seconds, 0), ms(statsOf(c.pointMs).p99))
	}

	w("\n## Where the CPU went\n\n")
	w("Both captures of a kind together: %.0f s each kind. Every sample is in exactly one row.\n\n", quiet.Seconds)
	w("| Step | No reload (CPU s) | Share | With reloads (CPU s) | Share |\n| --- | --- | --- | --- | --- |\n")
	share := func(d, total time.Duration) string {
		if total == 0 {
			return "n/a"
		}
		return num(100*d.Seconds()/total.Seconds(), 1) + "%"
	}
	for i := range stepNames {
		w("| %s | %s | %s | %s | %s |\n", stepNames[i], seconds(quiet.cpu.step[i]), share(quiet.cpu.step[i], quiet.cpu.total),
			seconds(reload.cpu.step[i]), share(reload.cpu.step[i], reload.cpu.total))
	}
	w("| **Total** | **%s** | 100%% | **%s** | 100%% |\n", seconds(quiet.cpu.total), seconds(reload.cpu.total))

	bulkCPU := func(c captured) time.Duration {
		var d time.Duration
		for i := stepBulkRead; i <= stepBulkOther; i++ {
			d += c.cpu.step[i]
		}
		return d
	}
	reloadCPU := func(c captured) time.Duration {
		return c.cpu.step[stepDownload] + c.cpu.step[stepCRC] + c.cpu.step[stepBart] + c.cpu.step[stepValidate]
	}
	if quiet.bulks > 0 {
		w("\n## One bulk request (10,000 pairs), from the no-reload captures\n\n")
		w("| Step | CPU (ms) | Share |\n| --- | --- | --- |\n")
		perBulk := func(d time.Duration) string { return num(d.Seconds()*1000/float64(quiet.bulks), 0) }
		for i := stepBulkRead; i <= stepBulkOther; i++ {
			w("| %s | %s | %s |\n", strings.TrimPrefix(stepNames[i], "Bulk: "), perBulk(quiet.cpu.step[i]), share(quiet.cpu.step[i], bulkCPU(quiet)))
		}
		w("| **Total, without garbage collection** | **%s** | 100%% |\n", perBulk(bulkCPU(quiet)))
	}
	if quiet.points > 0 {
		w("\nOne point lookup request took %s ms of CPU.\n", num(quiet.cpu.step[stepPoint].Seconds()*1000/float64(quiet.points), 2))
	}
	if reload.Swaps > 0 {
		w("\n## One reload, from the captures with reloads\n\n")
		w("| Step | CPU (s) | Share |\n| --- | --- | --- |\n")
		perReload := func(d time.Duration) string { return num(d.Seconds()/float64(reload.Swaps), 2) }
		for i := stepDownload; i <= stepValidate; i++ {
			w("| %s | %s | %s |\n", strings.TrimPrefix(stepNames[i], "Reload: "), perReload(reload.cpu.step[i]), share(reload.cpu.step[i], reloadCPU(reload)))
		}
		w("| **Total, without garbage collection** | **%s** | 100%% |\n", perReload(reloadCPU(reload)))
		w("\nGarbage collection, with reloads less without: %s s per reload.\n", perReload(reload.cpu.step[stepGC]-quiet.cpu.step[stepGC]))
	}
	w("\n## Reading these numbers\n\n")
	w("- The traffic is a fifth of the load test's. Reloads were forced back to back in the reload captures (%d of them);\n  in production there is one every 6 hours.\n", reload.Swaps)
	w("- A sample counts CPU in use, not time waited. A request that waits while another step holds the CPU shows up only\n  as the other step's samples.\n")
	w("- Two captures of each kind, 25 s each: read the shares as rough.\n")
	return b.Bytes()
}
