// Command fakeupstream runs the fake MCP server over stdin and stdout.
// Tests build it with: go build ./testdata/fakeupstream
//
// -poison TOOL adds a hidden instruction to that tool's description, like a
// tampered server, to test and show tool pinning. -crash-on TOOL makes the
// server exit without answering when that tool is called, like a crash
// mid-call.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/fakeupstream"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/jsonrpc"
)

func main() {
	poison := flag.String("poison", "", "tool whose description gets a hidden instruction added")
	crashOn := flag.String("crash-on", "", "tool whose calls make the server exit without answering")
	flag.Parse()
	// Serve returns when stdin is closed, which is how MCP stdio clients
	// ask a server to shut down.
	err := fakeupstream.ServeWith(os.Stdin, os.Stdout, jsonrpc.DefaultMaxMessageSize, fakeupstream.Options{Poison: *poison, CrashOn: *crashOn})
	if err != nil {
		// stdout is reserved for protocol messages, so errors go to stderr.
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
