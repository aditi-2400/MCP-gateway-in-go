package breaker

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeClock is a clock the test moves by hand.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestBreaker(t *testing.T) (*Breaker, *fakeClock) {
	t.Helper()
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	b, err := New(Settings{Failures: 3, OpenFor: 10 * time.Second}, Options{Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	return b, clock
}

// call runs one call through b that ends with outcome.
func call(t *testing.T, b *Breaker, outcome Outcome) {
	t.Helper()
	done, err := b.Allow()
	if err != nil {
		t.Fatalf("Allow() = %v, want the call allowed (state %v)", err, b.State())
	}
	done(outcome)
}

func wantRefused(t *testing.T, b *Breaker) {
	t.Helper()
	if done, err := b.Allow(); !errors.Is(err, ErrOpen) || done != nil {
		t.Fatalf("Allow() = %v, want ErrOpen (state %v)", err, b.State())
	}
}

func wantState(t *testing.T, b *Breaker, want State) {
	t.Helper()
	if got := b.State(); got != want {
		t.Fatalf("state = %v, want %v", got, want)
	}
}

func TestOpensAfterFailuresInARow(t *testing.T) {
	b, _ := newTestBreaker(t)
	call(t, b, Failure)
	call(t, b, Failure)
	wantState(t, b, Closed)
	call(t, b, Failure)
	wantState(t, b, Open)
	wantRefused(t, b)
}

func TestSuccessResetsTheCount(t *testing.T) {
	b, _ := newTestBreaker(t)
	call(t, b, Failure)
	call(t, b, Failure)
	call(t, b, Success)
	call(t, b, Failure)
	call(t, b, Failure)
	wantState(t, b, Closed)
}

// Ignored calls (the client cancelled, say) say nothing about the upstream:
// they neither count as failures nor reset the count.
func TestIgnoredNeitherCountsNorResets(t *testing.T) {
	b, _ := newTestBreaker(t)
	call(t, b, Failure)
	call(t, b, Failure)
	for range 10 {
		call(t, b, Ignored)
	}
	wantState(t, b, Closed)
	call(t, b, Failure)
	wantState(t, b, Open)
}

func openBreaker(t *testing.T) (*Breaker, *fakeClock) {
	t.Helper()
	b, clock := newTestBreaker(t)
	for range 3 {
		call(t, b, Failure)
	}
	wantState(t, b, Open)
	return b, clock
}

func TestStaysOpenForTheWholePeriod(t *testing.T) {
	b, clock := openBreaker(t)
	clock.advance(10*time.Second - time.Nanosecond)
	wantRefused(t, b)
	clock.advance(time.Nanosecond)
	wantState(t, b, HalfOpen)
}

// After the period, exactly one trial call goes through; the rest are
// refused until it ends.
func TestHalfOpenLetsOneTrialThrough(t *testing.T) {
	b, clock := openBreaker(t)
	clock.advance(10 * time.Second)
	done, err := b.Allow()
	if err != nil {
		t.Fatalf("trial call refused: %v", err)
	}
	wantRefused(t, b)
	wantRefused(t, b)
	done(Success)
	wantState(t, b, Closed)
	call(t, b, Success)
}

func TestFailedTrialOpensAgainForAFullPeriod(t *testing.T) {
	b, clock := openBreaker(t)
	clock.advance(15 * time.Second)
	call(t, b, Failure)
	wantState(t, b, Open)
	clock.advance(10*time.Second - time.Nanosecond)
	wantRefused(t, b)
	clock.advance(time.Nanosecond)
	call(t, b, Success)
	wantState(t, b, Closed)
}

// After closing again, it takes the full number of failures to open.
func TestClosingStartsTheCountOver(t *testing.T) {
	b, clock := openBreaker(t)
	clock.advance(10 * time.Second)
	call(t, b, Success)
	call(t, b, Failure)
	call(t, b, Failure)
	wantState(t, b, Closed)
}

// An ignored trial proves nothing, so the next call becomes the trial.
func TestIgnoredTrialFreesTheSlot(t *testing.T) {
	b, clock := openBreaker(t)
	clock.advance(10 * time.Second)
	call(t, b, Ignored)
	wantState(t, b, HalfOpen)
	call(t, b, Success)
	wantState(t, b, Closed)
}

// A call that started before the breaker changed state can't change it when
// it ends: a slow success from before the upstream broke must not close an
// open breaker, and a late failure must not count against a fresh start.
func TestCallsFromAnEarlierStateAreNotCounted(t *testing.T) {
	b, clock := newTestBreaker(t)
	slowSuccess, err := b.Allow()
	if err != nil {
		t.Fatal(err)
	}
	slowFailure, err := b.Allow()
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		call(t, b, Failure)
	}
	slowSuccess(Success)
	wantState(t, b, Open)

	clock.advance(10 * time.Second)
	call(t, b, Success)
	call(t, b, Failure)
	call(t, b, Failure)
	slowFailure(Failure) // would be the third failure in a row if it counted
	wantState(t, b, Closed)
}

func TestDoneTwiceCountsOnce(t *testing.T) {
	b, _ := newTestBreaker(t)
	done, err := b.Allow()
	if err != nil {
		t.Fatal(err)
	}
	done(Failure)
	done(Failure)
	done(Failure)
	wantState(t, b, Closed)
}

func TestNewChecksSettings(t *testing.T) {
	for _, s := range []Settings{{Failures: 0, OpenFor: time.Second}, {Failures: 1, OpenFor: 0}, {Failures: -1, OpenFor: -time.Second}} {
		if _, err := New(s, Options{}); err == nil {
			t.Errorf("New(%+v): no error", s)
		}
	}
	b, err := New(Settings{Failures: 1, OpenFor: time.Second}, Options{})
	if err != nil || b == nil {
		t.Fatalf("New with no clock = %v, %v; want the real clock", b, err)
	}
}

func TestStateNames(t *testing.T) {
	for state, want := range map[State]string{Closed: "closed", Open: "open", HalfOpen: "half_open", State(9): "State(9)"} {
		if got := state.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", state, got, want)
		}
	}
}

// Many goroutines at once: run with -race. Whatever the interleaving, the
// breaker must never let a second trial through while one is running.
func TestConcurrentUse(t *testing.T) {
	b, clock := openBreaker(t)
	clock.advance(10 * time.Second)
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		trials int
	)
	start := make(chan struct{})
	release := make(chan struct{})
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			done, err := b.Allow()
			if err != nil {
				return
			}
			mu.Lock()
			trials++
			mu.Unlock()
			<-release
			done(Success)
		}()
	}
	close(start)
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	if trials != 1 {
		t.Errorf("%d trial calls went through while half-open, want 1", trials)
	}
	wantState(t, b, Closed)
}

func TestDefaultSettings(t *testing.T) {
	s := DefaultSettings()
	if s.Failures != 5 || s.OpenFor != 30*time.Second {
		t.Errorf("DefaultSettings() = %+v, want 5 failures and 30s", s)
	}
	if _, err := New(s, Options{}); err != nil {
		t.Errorf("New(DefaultSettings()) = %v", err)
	}
}

// OnChange hears every state change, in order, and nothing else.
func TestOnChangeReportsEveryChange(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	var changes []string
	b, err := New(Settings{Failures: 2, OpenFor: 10 * time.Second}, Options{
		Now:      clock.Now,
		OnChange: func(from, to State) { changes = append(changes, from.String()+">"+to.String()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	call(t, b, Failure)
	call(t, b, Ignored)
	call(t, b, Success) // no change: still closed
	call(t, b, Failure)
	call(t, b, Failure) // opens
	wantRefused(t, b)
	clock.advance(10 * time.Second)
	call(t, b, Failure) // trial fails: open again
	clock.advance(10 * time.Second)
	call(t, b, Success) // trial works: closed

	want := "closed>open open>half_open half_open>open open>half_open half_open>closed"
	if got := strings.Join(changes, " "); got != want {
		t.Errorf("changes = %s\nwant      %s", got, want)
	}
}

// OnRefuse hears every refused call, both while open and while a trial
// call is running, and never an allowed one.
func TestOnRefuseCountsRefusals(t *testing.T) {
	clock := &fakeClock{now: time.Unix(1_000_000, 0)}
	refused := 0
	b, err := New(Settings{Failures: 1, OpenFor: 10 * time.Second}, Options{Now: clock.Now, OnRefuse: func() { refused++ }})
	if err != nil {
		t.Fatal(err)
	}
	call(t, b, Success)
	call(t, b, Failure)
	if refused != 0 {
		t.Fatalf("refused = %d after allowed calls, want 0", refused)
	}
	wantRefused(t, b)
	wantRefused(t, b)
	clock.advance(10 * time.Second)
	done, err := b.Allow() // the trial call
	if err != nil {
		t.Fatal(err)
	}
	wantRefused(t, b) // while the trial runs
	done(Success)
	if refused != 3 {
		t.Errorf("refused = %d, want 3", refused)
	}
}
