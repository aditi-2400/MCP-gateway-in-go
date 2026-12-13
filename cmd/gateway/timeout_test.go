package main

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/audit"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/breaker"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/config"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/jsonrpc"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/metrics"
)

// An upstream's own timeout ends its slow calls early, and leaves other
// upstreams alone.
func TestUpstreamTimeoutFromConfig(t *testing.T) {
	cfg := writeConfig(t,
		upstreamEntry{name: "slow", command: fakeUpstreamBin, timeout: "100ms"},
		upstreamEntry{name: "fast", command: fakeUpstreamBin},
	)
	g := startGateway(t, context.Background(), "-config", cfg)

	start := time.Now()
	g.send(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow__sleep","arguments":{"ms":1000},` + validMeta + `}}`)
	resp := g.next()
	if resp.Error == nil || resp.Error.Code != jsonrpc.CodeInternalError || resp.Error.Message != "upstream timed out" {
		t.Fatalf("slow call: result %s, error %v; want upstream timed out", resp.Result, resp.Error)
	}
	if took := time.Since(start); took >= time.Second {
		t.Errorf("slow call took %v, want it to stop at the 100ms timeout", took)
	}

	// No timeout of its own, so only -call-timeout (60s) applies.
	g.send(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fast__sleep","arguments":{"ms":300},` + validMeta + `}}`)
	if resp := g.next(); resp.Error != nil || !strings.Contains(string(resp.Result), "slept 300ms") {
		t.Fatalf("fast call: result %s, error %v; want slept 300ms", resp.Result, resp.Error)
	}

	g.in.Close()
	if err := g.wait(); err != nil {
		t.Fatalf("run() error = %v\nstderr:\n%s", err, g.stderr)
	}
	if !strings.Contains(g.stderr.String(), `msg="upstream started" upstream=slow command=`) || !strings.Contains(g.stderr.String(), "timeout=100ms") {
		t.Errorf("stderr does not log slow's timeout:\n%s", g.stderr)
	}
}

// After enough timeouts in a row, an upstream's breaker opens: its calls
// are refused at once, its tools leave tools/list, and other upstreams
// carry on.
func TestBreakerOpensAfterTimeouts(t *testing.T) {
	cfg := writeConfig(t,
		upstreamEntry{name: "slow", command: fakeUpstreamBin, timeout: "100ms", breaker: "{failures: 2, open_for: 1m}"},
		upstreamEntry{name: "fast", command: fakeUpstreamBin},
	)
	g := startGateway(t, context.Background(), "-config", cfg, "-metrics", "127.0.0.1:0")
	base := waitForMetrics(t, g.stderr)

	for id := 1; id <= 2; id++ {
		g.send(`{"jsonrpc":"2.0","id":` + strconv.Itoa(id) + `,"method":"tools/call","params":{"name":"slow__sleep","arguments":{"ms":300},` + validMeta + `}}`)
		if resp := g.next(); resp.Error == nil || resp.Error.Message != "upstream timed out" {
			t.Fatalf("call %d: result %s, error %v; want upstream timed out", id, resp.Result, resp.Error)
		}
	}

	// echo would answer at once, so a fast refusal can only come from the
	// breaker.
	start := time.Now()
	g.send(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"slow__echo","arguments":{"text":"hi"},` + validMeta + `}}`)
	resp := g.next()
	if resp.Error == nil || resp.Error.Code != jsonrpc.CodeInternalError || resp.Error.Message != "upstream unavailable" {
		t.Fatalf("call 3: result %s, error %v; want upstream unavailable", resp.Result, resp.Error)
	}
	if took := time.Since(start); took >= 100*time.Millisecond {
		t.Errorf("refusal took %v, want it at once", took)
	}

	g.send(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"fast__echo","arguments":{"text":"hi"},` + validMeta + `}}`)
	if resp := g.next(); resp.Error != nil {
		t.Fatalf("fast call: error %v", resp.Error)
	}

	// Scraped before tools/list, which would be one more refusal.
	_, text := scrape(t, http.MethodGet, base+"/metrics")
	for _, want := range []string{
		`mcpgw_upstream_breaker_state{state="open",upstream="slow"} 1`,
		`mcpgw_upstream_breaker_state{state="closed",upstream="fast"} 1`,
		`mcpgw_upstream_breaker_opened_total{upstream="slow"} 1`,
		`mcpgw_upstream_breaker_opened_total{upstream="fast"} 0`,
		`mcpgw_upstream_breaker_refused_total{upstream="slow"} 1`,
	} {
		if !strings.Contains(text, want+"\n") {
			t.Errorf("metrics have no line %q", want)
		}
	}

	g.send(`{"jsonrpc":"2.0","id":5,"method":"tools/list","params":{` + validMeta + `}}`)
	list := string(g.next().Result)
	if !strings.Contains(list, `"fast__echo"`) || strings.Contains(list, `"slow__`) {
		t.Errorf("tools/list = %s; want fast's tools and none of slow's", list)
	}

	g.in.Close()
	if err := g.wait(); err != nil {
		t.Fatalf("run() error = %v\nstderr:\n%s", err, g.stderr)
	}
	if want := `level=WARN msg="circuit breaker opened" component=breaker upstream=slow failures=2 open_for=1m0s`; !strings.Contains(g.stderr.String(), want) {
		t.Errorf("stderr has no %q:\n%s", want, g.stderr)
	}

	// The refused call is in the audit log as allowed but unanswered, with a
	// reason that tells it apart from a timeout, and no upstream time.
	db, err := sql.Open("sqlite", auditDBFor(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var decision, status, reason string
	var latency int64
	if err := db.QueryRow(`SELECT decision, status, reason, latency_us FROM audit_log WHERE tool = 'slow__echo'`).Scan(&decision, &status, &reason, &latency); err != nil {
		t.Fatal(err)
	}
	if decision != "allowed" || status != "no_response" || !strings.HasSuffix(reason, "; "+audit.BreakerOpenReason) || latency != 0 {
		t.Errorf("audit row = %s, %s, %q, %dus; want allowed, no_response, reason ending in the breaker reason, 0us", decision, status, reason, latency)
	}
}

func TestBreakerSettings(t *testing.T) {
	three, minute := 3, time.Minute
	tests := []struct {
		breaker *config.Breaker
		want    breaker.Settings
	}{
		{nil, breaker.DefaultSettings()},
		{&config.Breaker{}, breaker.DefaultSettings()},
		{&config.Breaker{Failures: &three}, breaker.Settings{Failures: 3, OpenFor: breaker.DefaultOpenFor}},
		{&config.Breaker{OpenFor: &minute}, breaker.Settings{Failures: breaker.DefaultFailures, OpenFor: time.Minute}},
	}
	for _, tt := range tests {
		if got := breakerSettings(config.Upstream{Breaker: tt.breaker}); got != tt.want {
			t.Errorf("breakerSettings(%+v) = %+v, want %+v", tt.breaker, got, tt.want)
		}
	}
}

func TestLogBreakerChange(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
	onChange := logBreakerChange(logger, breaker.Settings{Failures: 3, OpenFor: time.Minute})
	onChange(breaker.Closed, breaker.Open)
	onChange(breaker.Open, breaker.HalfOpen)
	onChange(breaker.HalfOpen, breaker.Open)
	onChange(breaker.Open, breaker.HalfOpen)
	onChange(breaker.HalfOpen, breaker.Closed)

	want := `level=WARN msg="circuit breaker opened" failures=3 open_for=1m0s
level=INFO msg="circuit breaker half open: letting one trial call through"
level=WARN msg="circuit breaker opened again: the trial call failed" open_for=1m0s
level=INFO msg="circuit breaker half open: letting one trial call through"
level=INFO msg="circuit breaker closed: calls flow again"
`
	if got := buf.String(); got != want {
		t.Errorf("log =\n%s\nwant\n%s", got, want)
	}
}

// With metrics, "opened" counts only changes into open (a failed trial
// opens it again, so that counts too), and refusals are counted. Without
// metrics, changes are still logged.
func TestBreakerOptions(t *testing.T) {
	m := metrics.New(func(string) bool { return true }, func(string) bool { return true })
	b, err := breaker.New(breaker.Settings{Failures: 1, OpenFor: time.Hour}, breaker.Options{})
	if err != nil {
		t.Fatal(err)
	}
	m.WatchBreakers(map[string]*breaker.Breaker{"gh": b})
	opts := breakerOptions("gh", breaker.DefaultSettings(), slog.New(slog.DiscardHandler), m)
	for _, c := range [][2]breaker.State{
		{breaker.Closed, breaker.Open},
		{breaker.Open, breaker.HalfOpen},
		{breaker.HalfOpen, breaker.Open},
		{breaker.Open, breaker.HalfOpen},
		{breaker.HalfOpen, breaker.Closed},
	} {
		opts.OnChange(c[0], c[1])
	}
	opts.OnRefuse()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, want := range []string{
		`mcpgw_upstream_breaker_opened_total{upstream="gh"} 2`,
		`mcpgw_upstream_breaker_refused_total{upstream="gh"} 1`,
	} {
		if !strings.Contains(rec.Body.String(), want+"\n") {
			t.Errorf("metrics have no line %q", want)
		}
	}

	var buf bytes.Buffer
	noMetrics := breakerOptions("gh", breaker.DefaultSettings(), slog.New(slog.NewTextHandler(&buf, nil)), nil)
	noMetrics.OnChange(breaker.Closed, breaker.Open)
	if !strings.Contains(buf.String(), `msg="circuit breaker opened" component=breaker upstream=gh`) {
		t.Errorf("without metrics, log = %q; want the opened line", buf.String())
	}
	if noMetrics.OnRefuse != nil {
		noMetrics.OnRefuse() // must not panic on nil metrics
	}
}
