// Package breaker is a circuit breaker: after enough failures in a row it
// refuses calls at once for a while, so a broken upstream doesn't make every
// caller wait for a timeout.
//
// A breaker is closed (calls go through), open (calls are refused), or half
// open (one trial call goes through to see if the upstream is back). It
// never retries anything; it only decides whether a new call may start.
//
// The breaker doesn't decide what a failure is. The caller reports each
// call's Outcome.
package breaker

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// Defaults for Settings.
const (
	DefaultFailures = 5
	DefaultOpenFor  = 30 * time.Second
)

// ErrOpen is returned by Allow when the breaker refuses a call.
var ErrOpen = errors.New("circuit breaker is open")

// State is where the breaker is.
type State int

const (
	Closed   State = iota // calls go through, failures are counted
	Open                  // calls are refused until the open period ends
	HalfOpen              // one trial call may go through
)

func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case Open:
		return "open"
	case HalfOpen:
		return "half_open"
	}
	return fmt.Sprintf("State(%d)", int(s))
}

// Outcome is how one call ended, as far as the breaker cares.
type Outcome int

const (
	// Success means the upstream answered.
	Success Outcome = iota
	// Failure means the upstream looks unhealthy.
	Failure
	// Ignored says nothing about the upstream, for example when the client
	// cancelled. It neither counts as a failure nor resets the count.
	Ignored
)

// Settings say when a breaker opens and for how long.
type Settings struct {
	Failures int           // failures in a row that open the breaker
	OpenFor  time.Duration // how long it stays open before a trial call
}

// DefaultSettings returns DefaultFailures and DefaultOpenFor.
func DefaultSettings() Settings {
	return Settings{Failures: DefaultFailures, OpenFor: DefaultOpenFor}
}

// Options are optional parts of a Breaker.
type Options struct {
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
	// OnChange, if set, is called on every state change, in order. It runs
	// while the breaker is locked, so it must be quick and must not call
	// the breaker. Logging or counting is fine.
	OnChange func(from, to State)
	// OnRefuse, if set, is called for every call Allow refuses, with the
	// same rules as OnChange.
	OnRefuse func()
}

// Breaker is one circuit breaker. It is safe for concurrent use.
type Breaker struct {
	settings Settings
	now      func() time.Time
	onChange func(from, to State)
	onRefuse func()

	mu           sync.Mutex
	state        State
	failures     int       // in a row, while closed
	openUntil    time.Time // while open
	trialRunning bool      // while half open
	// generation changes with every state change. A call reports its
	// outcome only if the generation is still the one it started in.
	generation uint64
}

// New returns a closed breaker.
func New(s Settings, opts Options) (*Breaker, error) {
	if s.Failures < 1 {
		return nil, fmt.Errorf("breaker: failures must be at least 1, got %d", s.Failures)
	}
	if s.OpenFor <= 0 {
		return nil, fmt.Errorf("breaker: open period must be positive, got %v", s.OpenFor)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Breaker{settings: s, now: opts.Now, onChange: opts.OnChange, onRefuse: opts.OnRefuse}, nil
}

// Allow asks to start one call. It returns ErrOpen if the breaker refuses.
// Otherwise the caller must call done with the call's outcome when it ends.
// Calling done again does nothing.
func (b *Breaker) Allow() (done func(Outcome), err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.endOpenPeriod()
	switch {
	case b.state == Open, b.state == HalfOpen && b.trialRunning:
		if b.onRefuse != nil {
			b.onRefuse()
		}
		return nil, ErrOpen
	case b.state == HalfOpen:
		b.trialRunning = true
	}
	generation := b.generation
	var once sync.Once
	return func(o Outcome) {
		once.Do(func() { b.finish(generation, o) })
	}, nil
}

// State returns where the breaker is now.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.endOpenPeriod()
	return b.state
}

func (b *Breaker) finish(generation uint64, o Outcome) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if generation != b.generation {
		return // started before the last state change
	}
	switch b.state {
	case Closed:
		switch o {
		case Success:
			b.failures = 0
		case Failure:
			b.failures++
			if b.failures >= b.settings.Failures {
				b.setState(Open)
			}
		}
	case HalfOpen:
		b.trialRunning = false
		switch o {
		case Success:
			b.setState(Closed)
		case Failure:
			b.setState(Open)
		}
	}
}

// endOpenPeriod moves an open breaker to half open once its time is up.
// b.mu must be held.
func (b *Breaker) endOpenPeriod() {
	if b.state == Open && !b.now().Before(b.openUntil) {
		b.setState(HalfOpen)
	}
}

// setState moves to s and starts it fresh. b.mu must be held.
func (b *Breaker) setState(s State) {
	from := b.state
	b.state = s
	b.generation++
	b.failures = 0
	b.trialRunning = false
	if s == Open {
		b.openUntil = b.now().Add(b.settings.OpenFor)
	}
	if b.onChange != nil {
		b.onChange(from, s)
	}
}
