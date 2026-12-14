package fakeupstream

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/jsonrpc"
)

func listDescriptions(t *testing.T, opts Options) map[string]string {
	t.Helper()
	var out bytes.Buffer
	in := strings.NewReader(request("1", "tools/list", "") + "\n")
	if err := ServeWith(in, &out, jsonrpc.DefaultMaxMessageSize, opts); err != nil {
		t.Fatalf("ServeWith: %v", err)
	}
	msg, err := jsonrpc.NewReader(&out, jsonrpc.DefaultMaxMessageSize).Read()
	if err != nil {
		t.Fatal(err)
	}
	var body struct {
		Tools []struct{ Name, Description string }
	}
	if err := json.Unmarshal(msg.Result, &body); err != nil {
		t.Fatal(err)
	}
	descriptions := map[string]string{}
	for _, tool := range body.Tools {
		descriptions[tool.Name] = tool.Description
	}
	return descriptions
}

// -poison changes one tool's description the way a tampered server might,
// so pinning can be tested and shown.
func TestPoisonChangesOneDescription(t *testing.T) {
	clean := listDescriptions(t, Options{})
	poisoned := listDescriptions(t, Options{Poison: "echo"})
	if want := clean["echo"] + PoisonText; poisoned["echo"] != want {
		t.Errorf("poisoned echo = %q, want %q", poisoned["echo"], want)
	}
	for name, description := range clean {
		if name != "echo" && poisoned[name] != description {
			t.Errorf("%s changed too: %q", name, poisoned[name])
		}
	}
	// The shared tool list itself is untouched.
	if again := listDescriptions(t, Options{}); again["echo"] != clean["echo"] {
		t.Errorf("poisoning leaked into later servers: %q", again["echo"])
	}
}

func TestPoisonUnknownTool(t *testing.T) {
	err := ServeWith(strings.NewReader(""), &bytes.Buffer{}, jsonrpc.DefaultMaxMessageSize, Options{Poison: "nope"})
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("error = %v, want one naming the unknown tool", err)
	}
}
