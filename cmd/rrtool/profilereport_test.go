package main

import (
	"strings"
	"testing"
	"time"
)

func TestParseTraces(t *testing.T) {
	const sep = "-----------+-------------------------------------------------------\n"
	block := func(value string, stack ...string) string {
		out := sep + "      " + value + "   " + stack[0] + "\n"
		for _, f := range stack[1:] {
			out += "             " + f + "\n"
		}
		return out
	}
	const mod = "github.com/nirmalraj142007-byte/routerewind/internal/"
	enrich, load := mod+"api.(*server).enrich", mod+"segment.load (inline)"
	in := "File: server\nType: cpu\n" +
		block("10ms", "runtime.scanObject", "runtime.gcAssistAlloc", "encoding/json.Marshal", enrich) +
		block("20ms", "hash/crc32.update", load, mod+"serve.(*Poller).load") +
		block("30ms", "github.com/gaissmai/bart.(*Table[go.shape.uint32]).Insert", load) +
		block("40ms", mod+"index.(*Index).validatePrefixes", mod+"index.(*Index).Validate", load) +
		block("50ms", "crypto/tls.(*Conn).Read", "net/http/internal/http2.(*clientConnReadLoop).run") +
		block("60ms", "syscall.Syscall", "net.(*conn).Read", "encoding/json.(*Decoder).Decode", mod+"api.parseEnrich", enrich) +
		block("70ms", "encoding/json.(*Decoder).Decode", mod+"api.parseEnrich", enrich) +
		block("80ms", mod+"index.(*Index).Lookup", mod+"api.(*server).lookupAll.func1", "golang.org/x/sync/errgroup.(*Group).Go.func1") +
		block("90ms", "encoding/json.Marshal (inline)", mod+"api.writeTimed", enrich) +
		block("100ms", "syscall.Syscall", "net.(*conn).Write", "net/http.(*response).Write", enrich) +
		block("110ms", mod+"index.(*Index).Lookup", mod+"api.(*server).lookup", "net/http.HandlerFunc.ServeHTTP") +
		block("120ms", "syscall.Syscall", "log/slog.(*JSONHandler).Handle", mod+"api.(*server).accessLog.func1") +
		block("1010ms", "runtime.findRunnable", "runtime.mcall") + sep

	got, err := parseTraces(strings.NewReader(in))
	if err != nil {
		t.Fatal(err)
	}
	want := [stepCount]int{
		stepGC: 10, stepCRC: 20, stepBart: 30, stepValidate: 40, stepDownload: 50, stepBulkRead: 60,
		stepBulkDecode: 70, stepBulkLookup: 80, stepBulkEncode: 90, stepBulkWrite: 100, stepPoint: 110,
		stepLog: 120, stepRest: 1010,
	}
	for i, ms := range want {
		if got.step[i] != time.Duration(ms)*time.Millisecond {
			t.Errorf("%s: %v, want %d ms", stepNames[i], got.step[i], ms)
		}
	}
	if got.total != 1790*time.Millisecond {
		t.Errorf("total %v, want 1.79s", got.total)
	}
}

func TestCaptureOf(t *testing.T) {
	begin := time.Unix(1000, 0).UTC()
	got := captureOf(profileCapture{Begin: begin, Seconds: 25}, cpuProfile{},
		[]loggedRequest{{start: 999, path: routeLookup}, {start: 1001, path: routeLookup, latencyMs: 4},
			{start: 1002, path: routeEnrich}, {start: 1025, path: routeEnrich}},
		[]loggedSwap{{at: 1001, loadMs: 3000}, {at: 1010, loadMs: 2000}, {at: 1026, loadMs: 2000}})
	// Of the loads, 1 s of the first, 2 s of the second and 1 s of the third fall inside.
	if got.points != 1 || got.bulks != 1 || got.loading != 4 {
		t.Errorf("points %d, bulks %d, loading %v; want 1, 1, 4", got.points, got.bulks, got.loading)
	}
}
