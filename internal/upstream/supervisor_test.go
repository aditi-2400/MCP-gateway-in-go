package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/jsonrpc"
)

// fakeInstance answers every call with its own id, and exits when crash is
// called.
type fakeInstance struct {
	id       int
	done     chan struct{}
	exitOnce sync.Once
	closeErr error

	mu     sync.Mutex
	closed bool
}

func newFakeInstance(id int) *fakeInstance {
	return &fakeInstance{id: id, done: make(chan struct{})}
}

func (f *fakeInstance) Call(_ context.Context, _ string, _ json.RawMessage) (*jsonrpc.Message, error) {
	select {
	case <-f.done:
		return nil, ErrClosed
	default:
		return &jsonrpc.Message{Result: json.RawMessage(strconv.Itoa(f.id))}, nil
	}
}

func (f *fakeInstance) Done() <-chan struct{} { return f.done }

func (f *fakeInstance) Err() error {
	select {
	case <-f.done:
		return ErrClosed
	default:
		return nil
	}
}

func (f *fakeInstance) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	f.crash()
	return f.closeErr
}

func (f *fakeInstance) crash() { f.exitOnce.Do(func() { close(f.done) }) }

func (f *fakeInstance) wasClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// fakeClock hands each After request to the test, which decides when it
// fires. Now only moves when the test calls advance.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	afters chan fakeTimer
}

type fakeTimer struct {
	d  time.Duration
	ch chan time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Unix(1_000_000, 0), afters: make(chan fakeTimer, 1)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.afters <- fakeTimer{d, ch}
	return ch
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// nextWait returns the next backoff the Supervisor waits for, without
// letting it end.
func (c *fakeClock) nextWait(t *testing.T) fakeTimer {
	t.Helper()
	select {
	case timer := <-c.afters:
		return timer
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor never started a backoff wait")
		return fakeTimer{}
	}
}

func (tm fakeTimer) fire() { tm.ch <- time.Time{} }

// fakeStarter hands each start to the test, which answers it.
type fakeStarter struct {
	starts chan startRequest
}

type startRequest struct {
	ctx   context.Context
	reply chan startReply
}

type startReply struct {
	inst instance
	err  error
}

func newFakeStarter() *fakeStarter { return &fakeStarter{starts: make(chan startRequest)} }

func (s *fakeStarter) start(ctx context.Context) (instance, error) {
	req := startRequest{ctx: ctx, reply: make(chan startReply, 1)}
	s.starts <- req
	r := <-req.reply
	return r.inst, r.err
}

func (s *fakeStarter) next(t *testing.T) startRequest {
	t.Helper()
	select {
	case req := <-s.starts:
		return req
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor never tried to start a new instance")
		return startRequest{}
	}
}

func (r startRequest) succeed(inst instance) { r.reply <- startReply{inst: inst} }
func (r startRequest) fail(err error)        { r.reply <- startReply{err: err} }

type supervisorHarness struct {
	sup       *Supervisor
	clock     *fakeClock
	starter   *fakeStarter
	restarted chan struct{}
	exited    chan struct{}
	failed    chan struct{}
}

func newHarness(t *testing.T, first instance) *supervisorHarness {
	t.Helper()
	h := &supervisorHarness{clock: newFakeClock(), starter: newFakeStarter(),
		restarted: make(chan struct{}, 10), exited: make(chan struct{}, 10), failed: make(chan struct{}, 10)}
	h.sup = newSupervisor(first, h.starter.start, supervisorOptions{
		clock:           h.clock,
		onRestart:       func() { h.restarted <- struct{}{} },
		onExit:          func() { h.exited <- struct{}{} },
		onRestartFailed: func() { h.failed <- struct{}{} },
	})
	t.Cleanup(func() { _ = h.sup.Close() })
	return h
}

// callID returns which fake instance answered a call.
func callID(t *testing.T, s *Supervisor) int {
	t.Helper()
	resp, err := s.Call(context.Background(), "tools/list", nil)
	if err != nil {
		t.Fatalf("Call() error = %v, want an answer", err)
	}
	id, err := strconv.Atoi(string(resp.Result))
	if err != nil {
		t.Fatalf("result %s is not an instance id", resp.Result)
	}
	return id
}

func (h *supervisorHarness) waitRestarted(t *testing.T) {
	t.Helper()
	select {
	case <-h.restarted:
	case <-time.After(5 * time.Second):
		t.Fatal("onRestart never ran")
	}
}

func TestSupervisorRestartsAfterCrash(t *testing.T) {
	first := newFakeInstance(1)
	h := newHarness(t, first)
	if id := callID(t, h.sup); id != 1 {
		t.Fatalf("call went to instance %d, want 1", id)
	}

	first.crash()
	wait := h.clock.nextWait(t)
	if wait.d != RestartInitialDelay {
		t.Errorf("first restart waits %v, want %v", wait.d, RestartInitialDelay)
	}
	if !first.wasClosed() {
		t.Error("exited instance was not closed, so its process would not be reaped")
	}
	if len(h.exited) != 1 {
		t.Errorf("onExit ran %d times, want 1", len(h.exited))
	}
	// Down: calls fail at once, before the restart.
	if _, err := h.sup.Call(context.Background(), "tools/list", nil); !errors.Is(err, ErrDown) {
		t.Fatalf("Call() while down error = %v, want ErrDown", err)
	}

	wait.fire()
	h.starter.next(t).succeed(newFakeInstance(2))
	h.waitRestarted(t)
	if id := callID(t, h.sup); id != 2 {
		t.Fatalf("call after restart went to instance %d, want 2", id)
	}
}

func TestSupervisorBackoffGrowsAndIsCapped(t *testing.T) {
	first := newFakeInstance(1)
	h := newHarness(t, first)
	first.crash()

	want := []time.Duration{1, 2, 4, 8, 16, 30, 30}
	for i, w := range want {
		wait := h.clock.nextWait(t)
		if wait.d != w*time.Second {
			t.Fatalf("wait %d = %v, want %v", i, wait.d, w*time.Second)
		}
		wait.fire()
		h.starter.next(t).fail(errors.New("startup check failed"))
	}
	if _, err := h.sup.Call(context.Background(), "tools/list", nil); !errors.Is(err, ErrDown) {
		t.Errorf("Call() after failed restarts error = %v, want ErrDown", err)
	}
	// The last failure's hook runs before the next wait starts.
	h.clock.nextWait(t)
	if len(h.failed) != len(want) || len(h.restarted) != 0 {
		t.Errorf("onRestartFailed ran %d times and onRestart %d, want %d and 0", len(h.failed), len(h.restarted), len(want))
	}
}

// A process that passes its check and then dies quickly must not be
// restarted every second, so a successful restart alone does not reset the
// backoff.
func TestSupervisorBackoffKeepsGrowingForQuickCrashes(t *testing.T) {
	first := newFakeInstance(1)
	h := newHarness(t, first)
	first.crash()

	h.clock.nextWait(t).fire()
	second := newFakeInstance(2)
	h.starter.next(t).succeed(second)
	h.waitRestarted(t)

	h.clock.advance(RestartResetAfter - time.Second)
	second.crash()
	if wait := h.clock.nextWait(t); wait.d != 2*time.Second {
		t.Fatalf("wait after a quick crash = %v, want 2s", wait.d)
	}
}

func TestSupervisorBackoffResetsAfterStayingUp(t *testing.T) {
	first := newFakeInstance(1)
	h := newHarness(t, first)
	first.crash()

	for range 3 { // build the backoff up to 8s
		h.clock.nextWait(t).fire()
		h.starter.next(t).fail(errors.New("startup check failed"))
	}
	h.clock.nextWait(t).fire()
	second := newFakeInstance(2)
	h.starter.next(t).succeed(second)
	h.waitRestarted(t)

	h.clock.advance(RestartResetAfter)
	second.crash()
	if wait := h.clock.nextWait(t); wait.d != RestartInitialDelay {
		t.Fatalf("wait after staying up = %v, want %v", wait.d, RestartInitialDelay)
	}
}

func TestSupervisorCloseStopsTheCurrentInstance(t *testing.T) {
	first := newFakeInstance(1)
	first.closeErr = errors.New("did not exit after stdin was closed")
	h := newHarness(t, first)

	if err := h.sup.Close(); err != first.closeErr {
		t.Fatalf("Close() error = %v, want the instance's %v", err, first.closeErr)
	}
	if !first.wasClosed() {
		t.Fatal("Close did not stop the instance")
	}
	if err := h.sup.Close(); err != first.closeErr {
		t.Errorf("second Close() error = %v, want the same", err)
	}
	if _, err := h.sup.Call(context.Background(), "tools/list", nil); !errors.Is(err, ErrClosed) {
		t.Errorf("Call() after Close error = %v, want ErrClosed", err)
	}
	// Close stopped the instance, which closed its Done. That must not
	// start a restart.
	select {
	case wait := <-h.clock.afters:
		t.Fatalf("supervisor began a %v restart wait after Close", wait.d)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestSupervisorCloseDuringBackoff(t *testing.T) {
	first := newFakeInstance(1)
	h := newHarness(t, first)
	first.crash()
	h.clock.nextWait(t) // never fired

	if err := h.sup.Close(); err != nil {
		t.Fatalf("Close() error = %v, want nil with nothing running", err)
	}
	select {
	case <-h.starter.starts:
		t.Fatal("a restart was attempted after Close")
	default:
	}
}

// Close while a new process is starting: the start is cancelled, and a
// process that started anyway is stopped, not left running.
func TestSupervisorCloseDuringRestart(t *testing.T) {
	first := newFakeInstance(1)
	h := newHarness(t, first)
	first.crash()
	h.clock.nextWait(t).fire()
	req := h.starter.next(t)

	closed := make(chan error, 1)
	go func() { closed <- h.sup.Close() }()
	select {
	case <-req.ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not cancel the start in progress")
	}

	late := newFakeInstance(2)
	req.succeed(late)
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("Close() error = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	if !late.wasClosed() {
		t.Error("process that started during Close was left running")
	}
	select {
	case <-h.restarted:
		t.Error("onRestart ran for a restart abandoned by Close")
	default:
	}
}

// End to end with real processes: the fake upstream exits on an echo call,
// and the Supervisor brings a new one up that answers the next call.
func TestSupervisorRestartsARealProcess(t *testing.T) {
	opts := fastOptions()
	command := Command{Path: fakeUpstreamBin, Args: []string{"-crash-on", "echo"}}
	start := processStarter(command, opts)
	first, err := start(testContext(t))
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	restarted := make(chan struct{}, 1)
	sup := newSupervisor(first, start, supervisorOptions{
		initialDelay: 10 * time.Millisecond,
		onRestart:    func() { restarted <- struct{}{} },
	})

	echo := json.RawMessage(`{"name":"echo","arguments":{"text":"hi"},` + validParams[1:])
	if _, err := sup.Call(testContext(t), "tools/call", echo); !errors.Is(err, ErrClosed) {
		t.Fatalf("echo call error = %v, want ErrClosed from the crash", err)
	}
	select {
	case <-restarted:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream was not restarted")
	}
	resp, err := sup.Call(testContext(t), "tools/list", json.RawMessage(validParams))
	if err != nil || resp.Error != nil {
		t.Fatalf("tools/list after restart = %v, %v", resp, err)
	}
	if err := sup.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

func TestProcessStarterStopsAServerThatFailsItsCheck(t *testing.T) {
	start := processStarter(answerDiscoverThenExit(`["1999-01-01"]`), fastOptions())
	inst, err := start(testContext(t))
	if err == nil || inst != nil {
		t.Fatalf("start = %v, %v; want an error and no instance", inst, err)
	}
}

// The gateway never gives up on an upstream, so the restart count keeps
// growing. The delay must stay at the cap and never overflow.
func TestSupervisorDelayStaysCappedForever(t *testing.T) {
	s := &Supervisor{opts: supervisorOptions{}.withDefaults()}
	for _, attempt := range []int{5, 6, 40, 64, 1000, 1 << 20} {
		if d := s.delay(attempt); d != RestartMaxDelay {
			t.Errorf("delay(%d) = %v, want %v", attempt, d, RestartMaxDelay)
		}
	}
}
