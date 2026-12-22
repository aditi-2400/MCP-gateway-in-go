package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/jsonrpc"
)

// Restart backoff defaults. The first restart waits RestartInitialDelay, and
// each one after that waits twice as long, up to RestartMaxDelay. Once a
// process has stayed up for RestartResetAfter, the next crash starts over at
// RestartInitialDelay.
const (
	RestartInitialDelay = 1 * time.Second
	RestartMaxDelay     = 30 * time.Second
	RestartResetAfter   = 1 * time.Minute
)

// ErrDown is returned for calls made while an upstream is being restarted.
// The call never reached a process.
var ErrDown = errors.New("upstream: down, restarting")

// instance is one running upstream, as a Supervisor sees it. *Process is one.
type instance interface {
	Call(ctx context.Context, method string, params json.RawMessage) (*jsonrpc.Message, error)
	Done() <-chan struct{}
	Err() error
	Close() error
}

// startFunc starts a new instance and checks it is ready for calls. It stops
// whatever it started if the check fails. ctx is cancelled when the
// Supervisor closes.
type startFunc func(ctx context.Context) (instance, error)

// clock lets tests control time.
type clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

type supervisorOptions struct {
	logger *slog.Logger
	// onExit runs when the current instance exits, onRestart after a
	// restarted instance has passed its check and started taking calls, and
	// onRestartFailed after a restart that failed.
	onExit          func()
	onRestart       func()
	onRestartFailed func()
	clock           clock

	initialDelay time.Duration
	maxDelay     time.Duration
	resetAfter   time.Duration
}

func (o supervisorOptions) withDefaults() supervisorOptions {
	if o.logger == nil {
		o.logger = slog.New(slog.DiscardHandler)
	}
	for _, hook := range []*func(){&o.onExit, &o.onRestart, &o.onRestartFailed} {
		if *hook == nil {
			*hook = func() {}
		}
	}
	if o.clock == nil {
		o.clock = realClock{}
	}
	if o.initialDelay <= 0 {
		o.initialDelay = RestartInitialDelay
	}
	if o.maxDelay <= 0 {
		o.maxDelay = RestartMaxDelay
	}
	if o.resetAfter <= 0 {
		o.resetAfter = RestartResetAfter
	}
	return o
}

// Supervisor keeps one upstream running. Calls go to the current process.
// When the process exits, calls fail at once with ErrDown while the
// Supervisor starts a new one with backoff. A new process only takes calls
// after it passes its startup check. Calls are never retried. It is safe for
// concurrent use.
type Supervisor struct {
	start startFunc
	opts  supervisorOptions

	ctx    context.Context // cancelled by Close; stops the restart loop
	cancel context.CancelFunc

	mu      sync.Mutex
	current instance // nil while down or after Close
	closed  bool

	loopDone  chan struct{}
	closeOnce sync.Once
	closeErr  error
}

// newSupervisor watches first, an instance that already passed its check,
// and uses start to replace it each time it exits.
func newSupervisor(first instance, start startFunc, opts supervisorOptions) *Supervisor {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Supervisor{
		start:    start,
		opts:     opts.withDefaults(),
		ctx:      ctx,
		cancel:   cancel,
		current:  first,
		loopDone: make(chan struct{}),
	}
	go s.run(first)
	return s
}

// processStarter starts command as a Process and runs the startup check on
// it, stopping it again if the check fails.
func processStarter(command Command, opts Options) startFunc {
	return func(ctx context.Context) (instance, error) {
		p, err := Start(command, opts)
		if err != nil {
			return nil, err
		}
		if err := checkServer(ctx, p, opts.withDefaults()); err != nil {
			if closeErr := p.Close(); closeErr != nil {
				return nil, errors.Join(err, fmt.Errorf("stop after failed check: %w", closeErr))
			}
			return nil, err
		}
		return p, nil
	}
}

// Call sends a request to the current process. While the upstream is being
// restarted it returns ErrDown without waiting, and after Close, ErrClosed.
func (s *Supervisor) Call(ctx context.Context, method string, params json.RawMessage) (*jsonrpc.Message, error) {
	s.mu.Lock()
	inst, closed := s.current, s.closed
	s.mu.Unlock()
	switch {
	case closed:
		return nil, ErrClosed
	case inst == nil:
		return nil, ErrDown
	}
	return inst.Call(ctx, method, params)
}

// Close stops restarting, then stops the current process and returns its
// Close error. A restart in progress is abandoned, and a process it already
// started is stopped. Calling Close again returns the same result.
func (s *Supervisor) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.cancel()
		<-s.loopDone

		s.mu.Lock()
		inst := s.current
		s.current = nil
		s.mu.Unlock()
		if inst != nil {
			s.closeErr = inst.Close()
		}
	})
	return s.closeErr
}

// run waits for the current instance to exit and replaces it, until Close.
func (s *Supervisor) run(inst instance) {
	defer close(s.loopDone)
	attempt := 0 // restarts since the last process that stayed up long enough
	upSince := s.opts.clock.Now()

	for {
		select {
		case <-inst.Done():
		case <-s.ctx.Done():
			return // Close stops the current instance
		}

		s.mu.Lock()
		s.current = nil
		s.mu.Unlock()
		s.opts.onExit()
		// Close reaps the exited process, so it doesn't stay a zombie.
		exitErr := errors.Join(inst.Err(), inst.Close())
		if s.opts.clock.Now().Sub(upSince) >= s.opts.resetAfter {
			attempt = 0
		}

		next, ok := s.restart(&attempt, exitErr)
		if !ok {
			return
		}
		inst, upSince = next, s.opts.clock.Now()
	}
}

// restart starts new instances with backoff until one passes its check. It
// returns false if the Supervisor was closed first.
func (s *Supervisor) restart(attempt *int, exitErr error) (instance, bool) {
	logger := s.opts.logger
	delay := s.delay(*attempt)
	logger.Warn("upstream exited, restarting", "error", exitErr, "in", delay)
	for {
		select {
		case <-s.opts.clock.After(delay):
		case <-s.ctx.Done():
			return nil, false
		}

		next, err := s.start(s.ctx)
		*attempt++
		if s.ctx.Err() != nil {
			if next != nil {
				s.stopAbandoned(next)
			}
			return nil, false
		}
		if err != nil {
			delay = s.delay(*attempt)
			logger.Warn("upstream restart failed", "error", err, "next_try_in", delay)
			s.opts.onRestartFailed()
			continue
		}

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			s.stopAbandoned(next)
			return nil, false
		}
		s.current = next
		s.mu.Unlock()
		logger.Info("upstream restarted", "restarts_in_a_row", *attempt)
		s.opts.onRestart()
		return next, true
	}
}

// stopAbandoned stops an instance that started while the Supervisor was
// closing. Nobody waits for its Close error, so it is logged.
func (s *Supervisor) stopAbandoned(inst instance) {
	if err := inst.Close(); err != nil {
		s.opts.logger.Warn("stop upstream started during shutdown", "error", err)
	}
}

// delay is the wait before restart number attempt (0-based): the initial
// delay doubled attempt times, capped at the maximum.
func (s *Supervisor) delay(attempt int) time.Duration {
	d := s.opts.initialDelay
	for range attempt {
		if d >= s.opts.maxDelay/2 {
			return s.opts.maxDelay
		}
		d *= 2
	}
	return min(d, s.opts.maxDelay)
}
