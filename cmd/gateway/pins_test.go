package main

import (
	"context"
	"database/sql"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/jsonrpc"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/pinning"
)

const echoCall = `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fake__echo","arguments":{"text":"hi"},` + validMeta + `}}`

func listTools(g *gateway) string {
	g.send(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{` + validMeta + `}}`)
	return string(g.next().Result)
}

func stopGateway(t *testing.T, g *gateway) {
	t.Helper()
	g.in.Close()
	if err := g.wait(); err != nil {
		t.Fatalf("run() error = %v\nstderr:\n%s", err, g.stderr)
	}
}

// auditRow returns the decision and reason of the only audit row for tool.
func auditRow(t *testing.T, cfg, tool string) (decision, reason string) {
	t.Helper()
	db, err := sql.Open("sqlite", auditDBFor(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT decision, reason FROM audit_log WHERE tool = ?`, tool).Scan(&decision, &reason); err != nil {
		t.Fatal(err)
	}
	return decision, reason
}

func wantMetricLines(t *testing.T, text string, lines ...string) {
	t.Helper()
	for _, want := range lines {
		if !strings.Contains(text, want+"\n") {
			t.Errorf("metrics have no line %q", want)
		}
	}
}

// By default a new upstream's tools wait for review: none are listed, a call
// is refused and audited as denied, and each tool is counted as quarantined.
func TestPinningReviewFirst(t *testing.T) {
	cfg := writeConfig(t, upstreamEntry{name: "fake", command: fakeUpstreamBin, reviewFirst: true})
	g := startGateway(t, context.Background(), "-config", cfg, "-metrics", "127.0.0.1:0")
	base := waitForMetrics(t, g.stderr)

	if list := listTools(g); strings.Contains(list, `"fake__`) {
		t.Errorf("tools/list = %s, want no tools before review", list)
	}
	g.send(echoCall)
	resp := g.next()
	if resp.Error == nil || resp.Error.Code != jsonrpc.CodeInvalidParams || !strings.Contains(resp.Error.Message, "waiting for review") {
		t.Fatalf("call: result %s, error %v; want waiting for review", resp.Result, resp.Error)
	}

	_, text := scrape(t, http.MethodGet, base+"/metrics")
	wantMetricLines(t, text,
		`mcpgw_tool_quarantined_total{reason="new",upstream="fake"} 7`,
		`mcpgw_tool_quarantined_total{reason="changed",upstream="fake"} 0`,
		`mcpgw_tool_call_denials_total{agent="tester",reason="pinning",tool="other"} 1`,
	)

	stopGateway(t, g)
	if !strings.Contains(g.stderr.String(), `msg="new upstream: its tools wait for review" component=pinning upstream=fake tools=7`) {
		t.Errorf("stderr has no review-first line:\n%s", g.stderr)
	}
	if decision, reason := auditRow(t, cfg, "fake__echo"); decision != "denied" || reason != pinning.QuarantinedReason {
		t.Errorf("audit row = %s, %q; want denied, %q", decision, reason, pinning.QuarantinedReason)
	}
}

// The demo case: a trusted server is restarted with a tampered description.
// The approval survives the restart, the changed tool is quarantined, and
// the others keep working.
func TestPinningCatchesAChangedTool(t *testing.T) {
	cfg := writeConfig(t, upstreamEntry{name: "fake", command: fakeUpstreamBin})
	g := startGateway(t, context.Background(), "-config", cfg)
	if list := listTools(g); !strings.Contains(list, `"fake__echo"`) {
		t.Fatalf("first run: tools/list = %s, want fake__echo", list)
	}
	stopGateway(t, g)
	// Skipping review is a choice an operator should see at startup.
	if !strings.Contains(g.stderr.String(), `msg="upstream started" upstream=fake command=`+fakeUpstreamBin+` trust_on_first_use=true`) {
		t.Errorf("startup log doesn't say fake skips review:\n%s", g.stderr)
	}

	// Same config file and audit database, but the server now poisons echo.
	poisoned := writeConfig(t, upstreamEntry{name: "fake", command: fakeUpstreamBin, args: []string{"-poison", "echo"}})
	text, err := os.ReadFile(poisoned)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, text, 0o600); err != nil {
		t.Fatal(err)
	}

	g = startGateway(t, context.Background(), "-config", cfg, "-metrics", "127.0.0.1:0")
	base := waitForMetrics(t, g.stderr)
	list := listTools(g)
	if strings.Contains(list, `"fake__echo"`) || !strings.Contains(list, `"fake__add"`) {
		t.Errorf("second run: tools/list = %s, want fake__add but not fake__echo", list)
	}
	g.send(echoCall)
	if resp := g.next(); resp.Error == nil || !strings.Contains(resp.Error.Message, "waiting for review") {
		t.Errorf("call to the changed tool: result %s, error %v; want refused", resp.Result, resp.Error)
	}
	_, metricsText := scrape(t, http.MethodGet, base+"/metrics")
	wantMetricLines(t, metricsText, `mcpgw_tool_quarantined_total{reason="changed",upstream="fake"} 1`)

	stopGateway(t, g)
	logs := g.stderr.String()
	if !strings.Contains(logs, `level=WARN msg="tool quarantined: definition changed since it was approved" component=pinning upstream=fake tool=echo`) {
		t.Errorf("stderr has no quarantine warning:\n%s", logs)
	}
	if strings.Contains(logs, "id_rsa") {
		t.Error("the poisoned description was logged; logs should carry hashes only")
	}
}

// The whole review loop on a live gateway: nothing listed, a person approves
// with `gateway pins approve` next to it, and the next tools/list has the
// tools, with no restart.
func TestPinningApproveWhileRunning(t *testing.T) {
	cfg := writeConfig(t, upstreamEntry{name: "fake", command: fakeUpstreamBin, reviewFirst: true})
	g := startGateway(t, context.Background(), "-config", cfg)
	if list := listTools(g); strings.Contains(list, `"fake__`) {
		t.Fatalf("tools/list = %s, want nothing before review", list)
	}

	out, _, err := runPinsCmd(t, strings.NewReader("y\n"), "approve", "-db", auditDBFor(cfg), "-upstream", "fake", "-all")
	if err != nil {
		t.Fatalf("pins approve: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Approve these 7 tools? [y/N]") {
		t.Errorf("approve output:\n%s", out)
	}

	if list := listTools(g); !strings.Contains(list, `"fake__echo"`) {
		t.Errorf("after approval, tools/list = %s, want fake__echo", list)
	}
	g.send(echoCall)
	if resp := g.next(); resp.Error != nil {
		t.Errorf("approved tool refused: %v", resp.Error)
	}
	stopGateway(t, g)
}
