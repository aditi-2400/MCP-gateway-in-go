package upstream

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// answerDiscoverThenExit is a stand-in server that answers the startup
// server/discover (always request id 1 on a new Conn) with these supported
// versions, then exits.
func answerDiscoverThenExit(versions string) Command {
	reply := `{"jsonrpc":"2.0","id":1,"result":{"resultType":"complete","supportedVersions":` + versions + `,"capabilities":{"tools":{}}}}`
	return Command{Path: "sh", Args: []string{"-c", `read line; printf '%s\n' '` + reply + `'; sleep 0.2`}}
}

// fastOptions keeps failing startups and shutdowns quick in tests.
func fastOptions() Options {
	return Options{Stderr: io.Discard, StartupTimeout: 300 * time.Millisecond, ShutdownTimeout: 300 * time.Millisecond, restartDelay: 10 * time.Millisecond}
}

func TestStartGroupStartsEveryUpstream(t *testing.T) {
	g, err := StartGroup(testContext(t), []Spec{
		{Name: "a", Command: Command{Path: fakeUpstreamBin}},
		{Name: "b", Command: Command{Path: fakeUpstreamBin}},
	}, Options{Stderr: io.Discard})
	if err != nil {
		t.Fatalf("StartGroup() error = %v", err)
	}

	members := g.Members()
	if len(members) != 2 || members[0].Name != "a" || members[1].Name != "b" {
		t.Fatalf("members = %+v, want a then b", members)
	}
	for _, m := range members {
		resp, err := m.Upstream.Call(testContext(t), "tools/list", []byte(validParams))
		if err != nil || resp.Error != nil {
			t.Fatalf("%s: tools/list = %v, %v", m.Name, resp, err)
		}
	}

	if err := g.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	for _, m := range members {
		if _, err := m.Upstream.Call(testContext(t), "tools/list", []byte(validParams)); !errors.Is(err, ErrClosed) {
			t.Errorf("%s: Call() after Close error = %v, want ErrClosed", m.Name, err)
		}
	}
	if err := g.Close(); err != nil {
		t.Errorf("second Close() error = %v, want the same nil", err)
	}
}

func TestStartGroupFailures(t *testing.T) {
	skipWithoutShell(t)
	missing := filepath.Join(t.TempDir(), "no-such-server")

	tests := []struct {
		name    string
		command Command
		wantErr string
	}{
		{name: "program not found", command: Command{Path: missing}, wantErr: "start"},
		{name: "exits right away", command: Command{Path: "sh", Args: []string{"-c", "exit 3"}}, wantErr: "server/discover"},
		{name: "never answers", command: Command{Path: "sleep", Args: []string{"30"}}, wantErr: "server/discover"},
		{name: "answers with an error", command: Command{Path: "sh", Args: []string{"-c",
			`read line; printf '%s\n' '{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"Method not found"}}'; sleep 0.2`}}, wantErr: "Method not found"},
		{name: "wrong protocol version", command: answerDiscoverThenExit(`["2025-11-25"]`), wantErr: "2026-07-28"},
		{name: "result is not an object", command: Command{Path: "sh", Args: []string{"-c",
			`read line; printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":[1]}'; sleep 0.2`}}, wantErr: "server/discover"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, err := StartGroup(testContext(t), []Spec{{Name: "bad", Command: tt.command}}, fastOptions())
			if err == nil {
				g.Close()
				t.Fatal("StartGroup() error = nil, want an error")
			}
			if !strings.Contains(err.Error(), `"bad"`) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want it to name \"bad\" and mention %q", err, tt.wantErr)
			}
		})
	}
}

func TestStartGroupFailureStopsUpstreamsAlreadyStarted(t *testing.T) {
	skipWithoutShell(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	// exec keeps the same PID, so the file holds the fake server's PID.
	first := Command{Path: "sh", Args: []string{"-c", `echo $$ > "$0"; exec "$1"`, pidFile, fakeUpstreamBin}}

	_, err := StartGroup(testContext(t), []Spec{
		{Name: "good", Command: first},
		{Name: "bad", Command: Command{Path: filepath.Join(t.TempDir(), "missing")}},
	}, fastOptions())
	if err == nil || !strings.Contains(err.Error(), `"bad"`) {
		t.Fatalf("StartGroup() error = %v, want an error naming \"bad\"", err)
	}

	data, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("read pid file: %v", readErr)
	}
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
	if convErr != nil {
		t.Fatalf("parse pid %q: %v", data, convErr)
	}
	// Signal 0 only checks whether the process exists.
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("first upstream (pid %d) still exists: kill(0) = %v", pid, err)
	}
}

// A member that exits is restarted on its own. The other member keeps
// answering the whole time, and the group says which member came back.
func TestGroupRestartsAMemberThatExits(t *testing.T) {
	opts := fastOptions()
	restarted := make(chan string, 10)
	opts.OnRestart = func(name string) { restarted <- name }
	exited := make(chan string, 10)
	opts.OnExit = func(name string) { exited <- name }
	g, err := StartGroup(testContext(t), []Spec{
		{Name: "steady", Command: Command{Path: fakeUpstreamBin}},
		{Name: "crashy", Command: Command{Path: fakeUpstreamBin, Args: []string{"-crash-on", "echo"}}},
	}, opts)
	if err != nil {
		t.Fatalf("StartGroup() error = %v", err)
	}
	defer g.Close()
	steady, crashy := g.Members()[0].Upstream, g.Members()[1].Upstream

	echo := json.RawMessage(`{"name":"echo","arguments":{"text":"hi"},` + validParams[1:])
	if _, err := crashy.Call(testContext(t), "tools/call", echo); !errors.Is(err, ErrClosed) {
		t.Fatalf("echo on crashy: error = %v, want ErrClosed from the crash", err)
	}
	if resp, err := steady.Call(testContext(t), "tools/list", []byte(validParams)); err != nil || resp.Error != nil {
		t.Fatalf("steady while crashy is down: %v, %v", resp, err)
	}

	select {
	case name := <-restarted:
		if name != "crashy" {
			t.Fatalf("OnRestart(%q), want crashy", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("crashy was not restarted")
	}
	if len(exited) != 1 || <-exited != "crashy" {
		t.Errorf("OnExit didn't run once for crashy")
	}
	if resp, err := crashy.Call(testContext(t), "tools/list", []byte(validParams)); err != nil || resp.Error != nil {
		t.Fatalf("crashy after restart: %v, %v", resp, err)
	}
	if err := g.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

func TestStartGroupNeedsUpstreams(t *testing.T) {
	if _, err := StartGroup(testContext(t), nil, Options{}); err == nil {
		t.Fatal("StartGroup(nil) error = nil, want an error")
	}
}
