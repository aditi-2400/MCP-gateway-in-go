package main

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/jsonrpc"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/upstream"
)

func toolCall(id, tool, args string) string {
	return `{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `,` + validMeta + `}}`
}

// auditOutcome returns the decision and status of the only audit row for tool.
func auditOutcome(t *testing.T, cfg, tool string) (decision, status string) {
	t.Helper()
	db, err := sql.Open("sqlite", auditDBFor(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT decision, status FROM audit_log WHERE tool = ?`, tool).Scan(&decision, &status); err != nil {
		t.Fatalf("audit row for %s: %v", tool, err)
	}
	return decision, status
}

func wantUpstreamUnavailable(t *testing.T, resp *jsonrpc.Message) {
	t.Helper()
	if resp.Error == nil || resp.Error.Code != jsonrpc.CodeInternalError || resp.Error.Message != "upstream unavailable" {
		t.Fatalf("reply: result %s, error %v; want -32603 upstream unavailable", resp.Result, resp.Error)
	}
}

// A hung upstream only holds up its own calls. Another upstream answers at
// once while it hangs, and the hung call ends at its upstream's timeout.
func TestHungUpstreamDoesNotBlockOthers(t *testing.T) {
	cfg := writeConfig(t,
		upstreamEntry{name: "slow", command: fakeUpstreamBin, timeout: "500ms"},
		upstreamEntry{name: "fast", command: fakeUpstreamBin},
	)
	g := startGateway(t, context.Background(), "-config", cfg)

	start := time.Now()
	g.send(toolCall("1", "slow__sleep", `{"ms":3000}`))
	g.send(toolCall("2", "fast__echo", `{"text":"hi"}`))

	first := g.next()
	if first.ID == nil || first.ID.String() != "2" || first.Error != nil {
		t.Fatalf("first reply: id %v, error %v; want fast__echo's answer", first.ID, first.Error)
	}
	if took := time.Since(start); took >= 400*time.Millisecond {
		t.Errorf("fast__echo took %v while slow hung, want it at once", took)
	}

	second := g.next()
	took := time.Since(start)
	if second.Error == nil || second.Error.Message != "upstream timed out" {
		t.Fatalf("hung call: result %s, error %v; want upstream timed out", second.Result, second.Error)
	}
	if took < 500*time.Millisecond || took > 2*time.Second {
		t.Errorf("hung call ended after %v, want about the 500ms timeout", took)
	}
	stopGateway(t, g)
}

// The client leaves while a call hangs, and the upstream doesn't stop when
// its stdin closes either. The hung call still gets its reply and its audit
// row, and the gateway still stops: the upstream gets SIGTERM after the
// shutdown grace period. run() reports that, so the exit code (1) tells an
// operator an upstream had to be stopped by force.
func TestShutdownWhileAnUpstreamHangs(t *testing.T) {
	cfg := writeConfig(t, upstreamEntry{name: "slow", command: fakeUpstreamBin, timeout: "300ms"})
	g := startGateway(t, context.Background(), "-config", cfg)

	start := time.Now()
	g.send(toolCall("1", "slow__sleep", `{"ms":10000}`))
	g.in.Close() // the client is done, with the call still running

	if resp := g.next(); resp.Error == nil || resp.Error.Message != "upstream timed out" {
		t.Fatalf("hung call: result %s, error %v; want upstream timed out", resp.Result, resp.Error)
	}

	// The fake sleeps for 10s and only notices its closed stdin after that,
	// so the gateway has to escalate. Allow the 5s grace period and some.
	limit := upstream.DefaultShutdownTimeout + 3*time.Second
	select {
	case err := <-g.done:
		if err == nil || !strings.Contains(err.Error(), "did not exit after stdin was closed") || !strings.Contains(err.Error(), "terminated") {
			t.Fatalf("run() error = %v, want the forced stop of slow reported\nstderr:\n%s", err, g.stderr)
		}
	case <-time.After(limit):
		t.Fatalf("gateway still running %v after the client left", limit)
	}
	if took := time.Since(start); took >= 10*time.Second {
		t.Errorf("shutdown took %v, as long as the hung call itself", took)
	}
	if decision, status := auditOutcome(t, cfg, "slow__sleep"); decision != "allowed" || status != "no_response" {
		t.Errorf("audit row = %s, %s; want allowed, no_response", decision, status)
	}
}

// An upstream that dies mid-call: the caller gets an error reply (not
// silence), and the call is in the audit log. The gateway keeps running, the
// other upstream is not affected, and the crashed one is back after a restart.
// The call that crashed it is not retried.
func TestUpstreamCrashMidCall(t *testing.T) {
	cfg := writeConfig(t,
		upstreamEntry{name: "crashy", command: fakeUpstreamBin, args: []string{"-crash-on", "echo"}},
		upstreamEntry{name: "fast", command: fakeUpstreamBin},
	)
	g := startGateway(t, context.Background(), "-config", cfg)

	g.send(toolCall("1", "crashy__add", `{"a":1,"b":2}`))
	if resp := g.next(); resp.Error != nil {
		t.Fatalf("call before the crash: %v", resp.Error)
	}
	g.send(toolCall("2", "crashy__echo", `{"text":"hi"}`))
	wantUpstreamUnavailable(t, g.next())
	g.send(toolCall("3", "fast__echo", `{"text":"hi"}`))
	if resp := g.next(); resp.Error != nil {
		t.Fatalf("fast__echo after crashy crashed: %v", resp.Error)
	}

	waitForLog(t, g.stderr, "upstream restarted")
	g.send(toolCall("4", "crashy__add", `{"a":1,"b":2}`))
	if resp := g.next(); resp.Error != nil {
		t.Fatalf("crashy__add after the restart: %v", resp.Error)
	}
	stopGateway(t, g)
	if decision, status := auditOutcome(t, cfg, "crashy__echo"); decision != "allowed" || status != "no_response" {
		t.Errorf("audit row = %s, %s; want allowed, no_response", decision, status)
	}
	if n := strings.Count(g.stderr.String(), "upstream restarted"); n != 1 {
		t.Errorf("crashy restarted %d times, want 1: the crashing call must not be retried", n)
	}
}

// The same over HTTP: an error reply for the call that was waiting, then the
// upstream is back after its restart.
func TestUpstreamCrashMidCallOverHTTP(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := writeConfig(t, upstreamEntry{name: "crashy", command: fakeUpstreamBin, args: []string{"-crash-on", "echo"}})
	g := startGateway(t, ctx, "-config", cfg, "-http", "127.0.0.1:0")
	url := waitForHTTP(t, g.stderr)

	status, resp := postMCP(t, url, "tools/call", "crashy__echo", toolCall("1", "crashy__echo", `{"text":"hi"}`))
	if status != http.StatusOK {
		t.Errorf("HTTP status %d, want 200 with a JSON-RPC error", status)
	}
	wantUpstreamUnavailable(t, resp)

	waitForLog(t, g.stderr, "upstream restarted")
	status, resp = postMCP(t, url, "tools/call", "crashy__add", toolCall("2", "crashy__add", `{"a":1,"b":2}`))
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("crashy__add after the restart: status %d, error %v", status, resp.Error)
	}
	cancel()
	if err := g.wait(); err != nil {
		t.Fatalf("run() error = %v, want nil on signal", err)
	}
	if decision, status := auditOutcome(t, cfg, "crashy__echo"); decision != "allowed" || status != "no_response" {
		t.Errorf("audit row = %s, %s; want allowed, no_response", decision, status)
	}
}

// A restarted upstream may come back with different tools, so pinning
// checks them again before any call. Here the new process has a poisoned
// echo: the next call to it is refused and audited, and tools/list hides it.
func TestRestartedUpstreamIsCheckedAgain(t *testing.T) {
	skipWithoutShell(t)
	marker := filepath.Join(t.TempDir(), "poison")
	// Starts the fake upstream, with echo poisoned once the marker exists.
	script := `if [ -e "$0" ]; then exec "$1" -crash-on add -poison echo; else exec "$1" -crash-on add; fi`
	cfg := writeConfig(t, upstreamEntry{name: "shifty", command: "sh", args: []string{"-c", script, marker, fakeUpstreamBin}})
	g := startGateway(t, context.Background(), "-config", cfg, "-metrics", "127.0.0.1:0")
	metricsURL := waitForMetrics(t, g.stderr) + "/metrics"

	g.send(toolCall("1", "shifty__echo", `{"text":"hi"}`))
	if resp := g.next(); resp.Error != nil {
		t.Fatalf("echo before the restart: %v", resp.Error)
	}

	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g.send(toolCall("2", "shifty__add", `{"a":1,"b":2}`))
	wantUpstreamUnavailable(t, g.next())
	// The exit is counted before the 1s restart wait is logged.
	waitForLog(t, g.stderr, "upstream exited, restarting")
	wantMetric(t, metricsURL, `mcpgw_upstream_up{upstream="shifty"} 0`)
	waitForLog(t, g.stderr, "upstream restarted")

	g.send(toolCall("3", "shifty__echo", `{"text":"hi"}`))
	if resp := g.next(); resp.Error == nil || !strings.Contains(resp.Error.Message, "waiting for review") {
		t.Fatalf("echo after a poisoned restart: result %s, error %v; want waiting for review", resp.Result, resp.Error)
	}
	g.send(`{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{` + validMeta + `}}`)
	if resp := g.next(); resp.Error != nil || strings.Contains(string(resp.Result), "shifty__echo") || !strings.Contains(string(resp.Result), "shifty__add") {
		t.Fatalf("tools/list after the restart = %s, %v; want add without echo", resp.Result, resp.Error)
	}
	for _, want := range []string{
		`mcpgw_upstream_up{upstream="shifty"} 1`,
		`mcpgw_upstream_restarts_total{result="ok",upstream="shifty"} 1`,
		`mcpgw_upstream_restarts_total{result="failed",upstream="shifty"} 0`,
		`mcpgw_tool_quarantined_total{reason="changed",upstream="shifty"} 1`,
	} {
		wantMetric(t, metricsURL, want)
	}
	stopGateway(t, g)
	if !strings.Contains(g.stderr.String(), "definition changed since it was approved") {
		t.Errorf("no quarantine warning in the log:\n%s", g.stderr)
	}
}

func wantMetric(t *testing.T, url, line string) {
	t.Helper()
	if _, text := scrape(t, http.MethodGet, url); !strings.Contains(text, line+"\n") {
		t.Errorf("metrics have no %q", line)
	}
}
