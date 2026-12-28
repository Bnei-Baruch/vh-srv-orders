package api

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
)

// testdata/error_path.golden pins what the global middleware does with a
// request's outcome: the access log line (its level, its fields, and the
// errors attached with c.Error, which only a 5xx logs), what reaches Sentry
// (a 5xx's attached errors, a panic) and what the client gets — including
// after a panic, where Recovery and the Sentry middleware share the work.
// Handlers attach errors and leave reporting to this chain, so a router
// replacement that dropped any of it would fail silently in production.
//
// The handlers behind each scenario live in the router's own file
// (errorPathHandler); this file sends the requests and records the results.

type errorPathScenario struct {
	name, method, target string
	header               map[string]string
}

func errorPathScenarios() []errorPathScenario {
	return []errorPathScenario{
		{name: "ok", method: "GET", target: "/ep/ok"},
		{name: "client error status", method: "GET", target: "/ep/not-found"},
		{name: "client error with an attached error", method: "POST", target: "/ep/bad-request-error"},
		{name: "server error with one attached error", method: "GET", target: "/ep/fail-one"},
		{name: "server error with two attached errors", method: "GET", target: "/ep/fail-two"},
		{name: "server error without an attached error", method: "GET", target: "/ep/fail-bare"},
		{name: "server error after the body", method: "GET", target: "/ep/fail-after-body"},
		{name: "AbortWithError", method: "GET", target: "/ep/abort-with-error"},
		{name: "panic with a string", method: "GET", target: "/ep/panic-string"},
		{name: "panic with an error", method: "GET", target: "/ep/panic-error"},
		{name: "panic with something else", method: "GET", target: "/ep/panic-int"},
		{name: "panic after the body", method: "GET", target: "/ep/panic-after-body"},
		{name: "path parameters and query", method: "GET", target: "/ep/params/7/kc-1?a=1&b=two"},
		{name: "caller's request id and user agent", method: "GET", target: "/ep/fail-one",
			header: map[string]string{"X-Request-ID": "caller-chosen-id", "User-Agent": "golden-agent/1.0"}},
		{name: "forwarded client address", method: "GET", target: "/ep/ok",
			header: map[string]string{"X-Forwarded-For": "203.0.113.9, 198.51.100.2"}},
		{name: "unknown path", method: "GET", target: "/ep/nope"},
	}
}

// captureTransport keeps the events Sentry would have sent.
type captureTransport struct {
	mu     sync.Mutex
	events []*sentry.Event
}

func (c *captureTransport) Flush(time.Duration) bool              { return true }
func (c *captureTransport) FlushWithContext(context.Context) bool { return true }
func (c *captureTransport) Configure(sentry.ClientOptions)        {}
func (c *captureTransport) Close()                                {}
func (c *captureTransport) SendEvent(e *sentry.Event) {
	c.mu.Lock()
	c.events = append(c.events, e)
	c.mu.Unlock()
}

func (c *captureTransport) take() []*sentry.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.events
	c.events = nil
	return out
}

var (
	logTime      = regexp.MustCompile(`time=\S+ `)
	logLatency   = regexp.MustCompile(`latency=\S+`)
	generatedRID = regexp.MustCompile(`request_id=[A-Za-z0-9]{22}\b`)
	logRoute     = regexp.MustCompile(`route=\S+`)
	ginParam     = regexp.MustCompile(`:(\w+)`)
	logErrs      = regexp.MustCompile(`errs="[^"]*"`)
	ginErrNumber = regexp.MustCompile(`Error #\d+: `)
)

// routerNeutral takes gin's own spelling out of a log line and keeps what it
// says: :id becomes {id}, as in the router snapshot, and errs lists the
// attached errors one per line, without "Error #01: " and the last newline.
// The replacement need not imitate either.
func routerNeutral(line string) string {
	line = logRoute.ReplaceAllStringFunc(line, func(route string) string {
		return ginParam.ReplaceAllString(route, "{$1}")
	})
	return logErrs.ReplaceAllStringFunc(line, func(errs string) string {
		errs = ginErrNumber.ReplaceAllString(errs, "")
		return strings.Replace(errs, `\n"`, `"`, 1)
	})
}

func TestErrorPath(t *testing.T) {
	transport := &captureTransport{}
	if err := sentry.Init(sentry.ClientOptions{Dsn: "https://public@sentry.invalid/1", Transport: transport}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sentry.Init(sentry.ClientOptions{}) })

	var logs bytes.Buffer
	setDefaultLogger(t, slog.NewTextHandler(&logs, nil))

	h := errorPathHandler(t)
	var blocks []string
	for _, sc := range errorPathScenarios() {
		logs.Reset()
		transport.take()
		req := httptest.NewRequest(sc.method, sc.target, nil)
		for k, v := range sc.header {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		blocks = append(blocks, errorPathRecord(sc, w, logs.String(), transport.take()))
	}

	got := strings.Join(blocks, "\n\n") + "\n"
	if *updateSnapshot {
		if err := os.WriteFile("testdata/error_path.golden", []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile("testdata/error_path.golden")
	if err != nil {
		t.Fatalf("%v — run go test ./api -run TestErrorPath -update to create it", err)
	}
	if got != string(want) {
		t.Errorf("error path differs from testdata/error_path.golden:\n%s", lineDiff(string(want), got))
	}
}

func errorPathRecord(sc errorPathScenario, w *httptest.ResponseRecorder, logs string, events []*sentry.Event) string {
	var b strings.Builder
	fmt.Fprintf(&b, "== %s: %s %s\n", sc.name, sc.method, sc.target)
	fmt.Fprintf(&b, "  response: %d", w.Code)
	if ct := w.Header().Get("Content-Type"); ct != "" {
		fmt.Fprintf(&b, " | Content-Type: %s", ct)
	}
	if body := strings.TrimSpace(w.Body.String()); body != "" {
		fmt.Fprintf(&b, " | body: %s", strings.ReplaceAll(body, "\n", `\n`))
	}
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		line = logTime.ReplaceAllString(line, "")
		line = logLatency.ReplaceAllString(line, "latency=<d>")
		line = generatedRID.ReplaceAllString(line, "request_id=<generated>")
		line = sortedParams(routerNeutral(line))
		b.WriteString("\n  log: " + line)
	}
	for _, e := range events {
		b.WriteString("\n  sentry: " + describeEvent(e))
	}
	return b.String()
}

// sortedParams puts the params.* fields in name order: the logging middleware
// collects path parameters in a map, so the order it writes them in varies.
func sortedParams(line string) string {
	fields := strings.Split(line, " ")
	var params []string
	first := -1
	for i, f := range fields {
		if strings.HasPrefix(f, "params.") {
			if first < 0 {
				first = i
			}
			params = append(params, f)
		}
	}
	if len(params) < 2 {
		return line
	}
	slices.Sort(params)
	copy(fields[first:first+len(params)], params)
	return strings.Join(fields, " ")
}

func describeEvent(e *sentry.Event) string {
	var parts []string
	parts = append(parts, "level="+string(e.Level))
	if e.Message != "" {
		parts = append(parts, fmt.Sprintf("message=%q", e.Message))
	}
	for _, ex := range e.Exception {
		parts = append(parts, fmt.Sprintf("exception=%s:%q", ex.Type, ex.Value))
	}
	var tags []string
	for k, v := range e.Tags {
		if k == "request_id" && v != "caller-chosen-id" {
			v = "<generated>"
		}
		tags = append(tags, k+"="+v)
	}
	slices.Sort(tags)
	parts = append(parts, "tags=["+strings.Join(tags, " ")+"]")
	if e.Request != nil {
		parts = append(parts, "request="+e.Request.Method+" "+e.Request.URL)
	}
	return strings.Join(parts, " ")
}

var errEP = fmt.Errorf("ep: database unavailable")

// Statuses the scenarios use, named so the router files agree on them.
const (
	epOK          = http.StatusOK
	epServerError = http.StatusInternalServerError
)
