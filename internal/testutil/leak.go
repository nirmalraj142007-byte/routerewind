// Package testutil has helpers shared by the tests of several packages. Only
// tests import it.
package testutil

import (
	"bytes"
	"context"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"
	"time"
)

const (
	// leakLabel is the goroutine label that says which NoLeaks a goroutine
	// belongs to.
	leakLabel = "noleaks"
	// leakWait is how long goroutines get to finish after the test has.
	leakWait = time.Second
	// leakPoll is how often they are looked at meanwhile: the runtime has no
	// event for "this goroutine has exited".
	leakPoll = time.Millisecond
)

// NoLeaks fails t if a goroutine the test started is still there one second
// after the test and its other cleanups are done, and prints the stack of each.
// Call it first in a test: cleanups run last in, first out, so the check then
// runs after everything the test closes. Call it with the outer t of a
// synctest.Test, whose clock is real.
//
// It compares goroutines, not their number, and it is safe in parallel tests.
// NoLeaks labels the calling goroutine (runtime/pprof labels), every goroutine
// inherits the labels of the one that starts it, and stack dumps print them:
// so the goroutines with this test's label are exactly the test's, its
// subtests' and their servers' and clients', whatever else runs in the
// process. A subtest that calls NoLeaks itself answers for its own.
//
// The runtime starts the function of a time.AfterFunc without labels. Such a
// goroutine is nobody's, so it is reported only when it is new since NoLeaks
// was called and the runtime's goroutine-leak profile (Go 1.27) proves that
// it can never wake up: what it waits for is unreachable. With parallel tests
// the leak is then certain, but it may be another test's.
func NoLeaks(t testing.TB) {
	t.Helper()
	at := goroutines()
	before := make(map[string]bool, len(at))
	for _, g := range at {
		before[g.id] = true
	}
	// The id of the calling goroutine, which comes first in a dump. Ids are
	// never reused, so the label is unique in the process, also under -count.
	mine := at[0].id
	pprof.SetGoroutineLabels(pprof.WithLabels(context.Background(), pprof.Labels(leakLabel, mine)))
	if !goroutines()[0].has(mine) {
		t.Fatal("testutil: stack dumps do not show goroutine labels (GODEBUG=tracebacklabels=0?), so NoLeaks would see nothing")
	}

	t.Cleanup(func() {
		t.Helper()
		var left []goroutine
		for deadline := time.Now().Add(leakWait); ; time.Sleep(leakPoll) {
			left = left[:0]
			for i, g := range goroutines() {
				if i > 0 && g.has(mine) && !g.harness() {
					left = append(left, g)
				}
			}
			if len(left) == 0 || time.Now().After(deadline) {
				break
			}
		}
		for _, g := range leaked() {
			if !g.labelled() && !before[g.id] && !g.harness() {
				left = append(left, g)
			}
		}
		if len(left) == 0 {
			return
		}
		var stacks strings.Builder
		for _, g := range left {
			stacks.WriteString("\n\n")
			stacks.WriteString(g.stack)
		}
		t.Errorf("%d goroutines left %v after the test:%s", len(left), leakWait, stacks.String())
	})
}

// goroutine is one entry of a stack dump.
type goroutine struct {
	id     string // "12"
	header string // "goroutine 12 [select] {noleaks: 7}:"
	stack  string // the whole entry, header included
}

func (g goroutine) labelled() bool { return strings.Contains(g.header, leakLabel+": ") }

func (g goroutine) has(id string) bool {
	l := leakLabel + ": " + id
	return strings.Contains(g.header, l+"}") || strings.Contains(g.header, l+",")
}

// harness reports whether the testing package or the runtime started g: the
// goroutines that run (sub)tests and synctest bubbles, and the one os/signal
// keeps for the life of the process. What a test starts is created by the
// test's own function or by the code it calls.
func (g goroutine) harness() bool {
	for l := range strings.SplitSeq(g.stack, "\n") {
		for _, own := range []string{"testing.", "testing/synctest.", "runtime.", "os/signal."} {
			if strings.HasPrefix(l, "created by "+own) {
				return true
			}
		}
	}
	return false
}

// goroutines returns every goroutine but the runtime's internal ones, the
// calling one first.
func goroutines() []goroutine {
	buf := make([]byte, 64<<10)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return parseStacks(string(buf[:n]))
		}
		buf = make([]byte, 2*len(buf))
	}
}

// leaked returns the goroutines the runtime can prove will never run again. It
// runs a garbage collection.
func leaked() []goroutine {
	p := pprof.Lookup("goroutineleak")
	if p == nil {
		return nil // a toolchain without the profile: the labels still count
	}
	var buf bytes.Buffer
	if err := p.WriteTo(&buf, 2); err != nil { // 2: every goroutine, the leaked ones marked
		return nil
	}
	var out []goroutine
	for _, g := range parseStacks(buf.String()) {
		if strings.Contains(g.header, " (leaked)") {
			out = append(out, g)
		}
	}
	return out
}

func parseStacks(dump string) []goroutine {
	var out []goroutine
	for s := range strings.SplitSeq(dump, "\n\n") {
		header, _, _ := strings.Cut(s, "\n")
		rest, ok := strings.CutPrefix(header, "goroutine ")
		if !ok {
			continue
		}
		id, _, _ := strings.Cut(rest, " ")
		out = append(out, goroutine{id: id, header: header, stack: s})
	}
	return out
}
