package router

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/breaker"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/jsonrpc"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/upstream"
)

// newBreaker opens after one failure and stays open an hour, so a single
// call shows how it was counted.
func newBreaker(t *testing.T) *breaker.Breaker {
	t.Helper()
	b, err := breaker.New(breaker.Settings{Failures: 1, OpenFor: time.Hour}, breaker.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// countingUpstream answers with answer and counts its calls.
type countingUpstream struct {
	calls  atomic.Int64
	answer func(ctx context.Context) (*jsonrpc.Message, error)
}

func (c *countingUpstream) Call(ctx context.Context, _ string, _ json.RawMessage) (*jsonrpc.Message, error) {
	c.calls.Add(1)
	return c.answer(ctx)
}

// What each kind of ending does to the breaker: only signs that the
// upstream itself is unhealthy count as failures.
func TestBreakerCountsOnlyUpstreamFailures(t *testing.T) {
	tests := []struct {
		name   string
		answer func(ctx context.Context) (*jsonrpc.Message, error)
		cancel bool // the client cancels while the call runs
		want   breaker.State
	}{
		{name: "result", answer: func(context.Context) (*jsonrpc.Message, error) { return result(`{"content":[]}`), nil }, want: breaker.Closed},
		{name: "tool error result", answer: func(context.Context) (*jsonrpc.Message, error) { return result(`{"content":[],"isError":true}`), nil }, want: breaker.Closed},
		{name: "error reply", answer: func(context.Context) (*jsonrpc.Message, error) {
			return errorMessage(&jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "bad"}), nil
		}, want: breaker.Closed},
		{name: "timed out", answer: func(context.Context) (*jsonrpc.Message, error) { return nil, context.DeadlineExceeded }, want: breaker.Open},
		{name: "connection closed", answer: func(context.Context) (*jsonrpc.Message, error) { return nil, upstream.ErrClosed }, want: breaker.Open},
		// Refused while the upstream restarts: no process was asked, so the
		// breaker must not open and then refuse the new, healthy process.
		{name: "down while restarting", answer: func(context.Context) (*jsonrpc.Message, error) { return nil, upstream.ErrDown }, want: breaker.Closed},
		// What gateway shutdown looks like: the request is cancelled and the
		// connection closes at the same time. That says nothing about the
		// upstream's health.
		{name: "client cancelled", cancel: true, answer: func(ctx context.Context) (*jsonrpc.Message, error) {
			<-ctx.Done()
			return nil, upstream.ErrClosed
		}, want: breaker.Closed},
		{name: "other error", answer: func(context.Context) (*jsonrpc.Message, error) { return nil, errors.New("encode failed") }, want: breaker.Closed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newBreaker(t)
			r := newRouter(t, Named{Name: "fs", Upstream: &countingUpstream{answer: tt.answer}, Breaker: b})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancel {
				time.AfterFunc(10*time.Millisecond, cancel)
			}
			r.Call(ctx, "tools/call", callParams(`"name":"fs__x"`))
			if got := b.State(); got != tt.want {
				t.Errorf("breaker %v, want %v", got, tt.want)
			}
		})
	}
}

// A success while closed resets the count, so the breaker sees replies
// too, not only failures.
func TestBreakerSeesSuccesses(t *testing.T) {
	b, err := breaker.New(breaker.Settings{Failures: 2, OpenFor: time.Hour}, breaker.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fail := true
	up := &countingUpstream{answer: func(context.Context) (*jsonrpc.Message, error) {
		if fail {
			return nil, upstream.ErrClosed
		}
		return result(`{"content":[]}`), nil
	}}
	r := newRouter(t, Named{Name: "fs", Upstream: up, Breaker: b})
	for _, f := range []bool{true, false, true} {
		fail = f
		r.Call(context.Background(), "tools/call", callParams(`"name":"fs__x"`))
	}
	if got := b.State(); got != breaker.Closed {
		t.Errorf("breaker %v after fail, ok, fail; want closed", got)
	}
}

// The upstream's own timeout runs inside the breaker, so a call that runs
// out of time counts.
func TestBreakerCountsTheUpstreamTimeout(t *testing.T) {
	b := newBreaker(t)
	r := newRouter(t, Named{Name: "slow", Upstream: &hangingUpstream{}, Timeout: 20 * time.Millisecond, Breaker: b})
	r.Call(context.Background(), "tools/call", callParams(`"name":"slow__x"`))
	if got := b.State(); got != breaker.Open {
		t.Errorf("breaker %v, want open", got)
	}
}

func TestOpenBreakerRefusesWithoutCallingTheUpstream(t *testing.T) {
	b := newBreaker(t)
	up := &countingUpstream{answer: func(context.Context) (*jsonrpc.Message, error) { return nil, upstream.ErrClosed }}
	r := newRouter(t, Named{Name: "fs", Upstream: up, Breaker: b})
	r.Call(context.Background(), "tools/call", callParams(`"name":"fs__x"`))

	resp, err := r.Call(context.Background(), "tools/call", callParams(`"name":"fs__x"`))
	if !errors.Is(err, breaker.ErrOpen) || resp != nil {
		t.Fatalf("Call() = %v, %v; want nil and ErrOpen", resp, err)
	}
	if !strings.Contains(err.Error(), "fs") {
		t.Errorf("error %q does not name the upstream", err)
	}
	if n := up.calls.Load(); n != 1 {
		t.Errorf("upstream called %d times, want 1 (the call that opened the breaker)", n)
	}
}

func TestToolsListLeavesOutAnUpstreamWithAnOpenBreaker(t *testing.T) {
	b := newBreaker(t)
	done, err := b.Allow()
	if err != nil {
		t.Fatal(err)
	}
	done(breaker.Failure)
	r := newRouter(t,
		Named{Name: "broken", Upstream: listing(`{"name":"x"}`), Breaker: b},
		Named{Name: "good", Upstream: listing(`{"name":"echo"}`)},
	)
	if got := strings.Join(toolNames(t, r), " "); got != "good__echo" {
		t.Fatalf("tools = %s, want good__echo", got)
	}
}

// A trial call that panics must still free the trial slot, or the breaker
// would refuse every call from then on.
func TestPanickingTrialFreesTheSlot(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	b, err := breaker.New(breaker.Settings{Failures: 1, OpenFor: time.Second}, breaker.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	done, err := b.Allow()
	if err != nil {
		t.Fatal(err)
	}
	done(breaker.Failure)
	now = now.Add(time.Second)

	panics := true
	up := &countingUpstream{answer: func(context.Context) (*jsonrpc.Message, error) {
		if panics {
			panic("boom")
		}
		return result(`{"content":[]}`), nil
	}}
	r := newRouter(t, Named{Name: "fs", Upstream: up, Breaker: b})
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("no panic")
			}
		}()
		r.Call(context.Background(), "tools/call", callParams(`"name":"fs__x"`))
	}()

	panics = false
	if _, err := r.Call(context.Background(), "tools/call", callParams(`"name":"fs__x"`)); err != nil {
		t.Fatalf("call after the panic: %v (breaker %v)", err, b.State())
	}
	if got := b.State(); got != breaker.Closed {
		t.Errorf("breaker %v, want closed", got)
	}
}
