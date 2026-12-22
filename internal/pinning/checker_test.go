package pinning

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type alert struct {
	upstream, tool string
	reason         Reason
}

type checkerFixture struct {
	store  Store
	c      *Checker
	logs   *bytes.Buffer
	alerts *[]alert
}

// newChecker returns a checker where the upstreams in trustOnFirstUse skip
// review on first sight, and every other upstream starts quarantined.
func newChecker(t *testing.T, store Store, trustOnFirstUse ...string) checkerFixture {
	t.Helper()
	logs := &bytes.Buffer{}
	alerts := &[]alert{}
	tofu := map[string]bool{}
	for _, name := range trustOnFirstUse {
		tofu[name] = true
	}
	c, err := NewChecker(store, CheckerOptions{
		TrustOnFirstUse: tofu,
		Now:             func() time.Time { return t0 },
		Logger:          slog.New(slog.NewTextHandler(logs, nil)),
		OnQuarantine: func(upstream, tool string, reason Reason) {
			*alerts = append(*alerts, alert{upstream, tool, reason})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return checkerFixture{store: store, c: c, logs: logs, alerts: alerts}
}

func toolsOf(tools ...string) []json.RawMessage {
	out := make([]json.RawMessage, len(tools))
	for i, tool := range tools {
		out[i] = json.RawMessage(tool)
	}
	return out
}

func namesOf(t *testing.T, tools []json.RawMessage) []string {
	t.Helper()
	names := []string{}
	for _, raw := range tools {
		var named struct{ Name string }
		if err := json.Unmarshal(raw, &named); err != nil {
			t.Fatal(err)
		}
		names = append(names, named.Name)
	}
	return names
}

func (f checkerFixture) check(t *testing.T, upstream string, tools ...string) []string {
	t.Helper()
	passed, err := f.c.Check(context.Background(), upstream, f.c.Generation(upstream), toolsOf(tools...))
	if err != nil {
		t.Fatalf("Check(%s): %v", upstream, err)
	}
	return namesOf(t, passed)
}

func (f checkerFixture) wantStatus(t *testing.T, upstream, tool string, want Status) {
	t.Helper()
	if got := f.c.Status(upstream, tool); got != want {
		t.Errorf("Status(%s, %s) = %v, want %v", upstream, tool, got, want)
	}
}

func TestCheckerTrustsNewUpstream(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	if got := f.check(t, "fs", readV1, writeV1); !slices.Equal(got, []string{"read", "write"}) {
		t.Errorf("first check passed %v, want read and write", got)
	}
	f.wantStatus(t, "fs", "read", Approved)
	f.wantStatus(t, "fs", "write", Approved)
	if known, tools := mustLoad(t, f.store, "fs"); !known || len(tools) != 2 {
		t.Errorf("store after first check: known %v, %d tools", known, len(tools))
	}
	if !strings.Contains(f.logs.String(), "upstream trusted on first sight") {
		t.Errorf("no first-sight log:\n%s", f.logs)
	}
	if len(*f.alerts) != 0 {
		t.Errorf("alerts on first sight: %v", *f.alerts)
	}

	// The same tools again pass quietly.
	f.logs.Reset()
	if got := f.check(t, "fs", readV1, writeV1); len(got) != 2 {
		t.Errorf("second check passed %v", got)
	}
	if f.logs.Len() != 0 || len(*f.alerts) != 0 {
		t.Errorf("unchanged tools logged or alerted:\n%s %v", f.logs, *f.alerts)
	}
}

func TestCheckerQuarantinesChangedTool(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	f.check(t, "fs", readV1, writeV1)

	if got := f.check(t, "fs", readV2, writeV1); !slices.Equal(got, []string{"write"}) {
		t.Errorf("after read changed, passed %v, want only write", got)
	}
	f.wantStatus(t, "fs", "read", Quarantined)
	f.wantStatus(t, "fs", "write", Approved)
	if want := []alert{{"fs", "read", ReasonChanged}}; !slices.Equal(*f.alerts, want) {
		t.Errorf("alerts = %v, want %v", *f.alerts, want)
	}
	logs := f.logs.String()
	if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "tool quarantined") ||
		!strings.Contains(logs, pinOf(t, readV1).Hash) || !strings.Contains(logs, pinOf(t, readV2).Hash) {
		t.Errorf("quarantine log should be a warning with both hashes:\n%s", logs)
	}
	_, tools := mustLoad(t, f.store, "fs")
	if v2 := pinOf(t, readV2); !samePin(tools["read"].Pending, &v2) {
		t.Errorf("store pending = %+v, want v2", tools["read"].Pending)
	}

	// Seeing the same change again doesn't alert again.
	f.check(t, "fs", readV2, writeV1)
	if len(*f.alerts) != 1 {
		t.Errorf("same change alerted again: %v", *f.alerts)
	}

	// A further change is a new alert.
	f.check(t, "fs", readV3, writeV1)
	if len(*f.alerts) != 2 {
		t.Errorf("a second change should alert: %v", *f.alerts)
	}
}

func TestCheckerQuarantinesNewTool(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	f.check(t, "fs", readV1)
	if got := f.check(t, "fs", readV1, newTool); !slices.Equal(got, []string{"read"}) {
		t.Errorf("passed %v, want only read", got)
	}
	f.wantStatus(t, "fs", "upload", Quarantined)
	if want := []alert{{"fs", "upload", ReasonNew}}; !slices.Equal(*f.alerts, want) {
		t.Errorf("alerts = %v, want %v", *f.alerts, want)
	}
}

func TestCheckerAfterApproval(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	f.check(t, "fs", readV1)
	f.check(t, "fs", readV2)
	if err := f.store.Approve(context.Background(), "fs", "read", pinOf(t, readV2).Hash, t0); err != nil {
		t.Fatal(err)
	}
	if got := f.check(t, "fs", readV2); !slices.Equal(got, []string{"read"}) {
		t.Errorf("approved tool not passed: %v", got)
	}
	f.wantStatus(t, "fs", "read", Approved)
}

// A tool that goes back to its approved version passes again. The pending
// version stays in the store so a person still sees that it changed.
func TestCheckerToolChangedBack(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	f.check(t, "fs", readV1)
	f.check(t, "fs", readV2)
	if got := f.check(t, "fs", readV1); !slices.Equal(got, []string{"read"}) {
		t.Errorf("tool back at its approved version not passed: %v", got)
	}
	f.wantStatus(t, "fs", "read", Approved)
	if _, tools := mustLoad(t, f.store, "fs"); tools["read"].Pending == nil {
		t.Error("pending version was dropped; the change should stay visible")
	}
}

func TestCheckerToolRemoved(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	f.check(t, "fs", readV1, writeV1)
	f.check(t, "fs", readV1)
	f.wantStatus(t, "fs", "write", Unknown)
}

func TestCheckerSkipsMalformedAndDuplicateTools(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	readOther := `{"name":"read","description":"Another read."}`
	got := f.check(t, "fs", `{"description":"no name"}`, `[]`, readV1, readOther)
	if !slices.Equal(got, []string{"read"}) {
		t.Fatalf("passed %v, want one read", got)
	}
	_, tools := mustLoad(t, f.store, "fs")
	if v1 := pinOf(t, readV1); len(tools) != 1 || !samePin(tools["read"].Approved, &v1) {
		t.Errorf("store = %+v, want only the first read", tools)
	}
	if logs := f.logs.String(); strings.Count(logs, "skipping malformed tool") != 2 || !strings.Contains(logs, "skipping duplicate tool") {
		t.Errorf("dropped tools should be logged:\n%s", logs)
	}
}

func TestCheckerUncheckedUpstream(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	f.wantStatus(t, "fs", "read", Unchecked)
	f.check(t, "fs", readV1)
	f.wantStatus(t, "db", "read", Unchecked)
	f.wantStatus(t, "fs", "nope", Unknown)
}

// brokenStore fails the chosen operation.
type brokenStore struct {
	*MemoryStore
	failLoad, failQuarantine bool
}

var errBroken = errors.New("disk on fire")

func (b *brokenStore) Load(ctx context.Context, upstream string) (bool, map[string]ToolRecord, error) {
	if b.failLoad {
		return false, nil, errBroken
	}
	return b.MemoryStore.Load(ctx, upstream)
}

func (b *brokenStore) Quarantine(ctx context.Context, upstream, tool string, pin Pin, at time.Time) error {
	if b.failQuarantine {
		return errBroken
	}
	return b.MemoryStore.Quarantine(ctx, upstream, tool, pin, at)
}

// A store error fails closed: nothing from that upstream passes, and calls
// to tools that passed before are no longer allowed.
func TestCheckerFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		breakStore func(b *brokenStore)
		tools      []string
	}{
		{"load fails", func(b *brokenStore) { b.failLoad = true }, []string{readV1, writeV1}},
		{"quarantine fails", func(b *brokenStore) { b.failQuarantine = true }, []string{readV2, writeV1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &brokenStore{MemoryStore: NewMemoryStore()}
			f := newChecker(t, store, "fs")
			f.check(t, "fs", readV1, writeV1)

			tc.breakStore(store)
			passed, err := f.c.Check(context.Background(), "fs", 0, toolsOf(tc.tools...))
			if !errors.Is(err, errBroken) || passed != nil {
				t.Fatalf("Check = %v, %v; want nil and the store error", passed, err)
			}
			f.wantStatus(t, "fs", "write", Unchecked)
		})
	}
}

// A caller that gave up teaches the checker nothing, so the last good
// result stays.
func TestCheckerCancelledCheckKeepsLastResult(t *testing.T) {
	store := &brokenStore{MemoryStore: NewMemoryStore()}
	f := newChecker(t, store, "fs")
	f.check(t, "fs", readV1)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	store.failLoad = true // as a store would fail on a cancelled ctx
	if _, err := f.c.Check(ctx, "fs", 0, toolsOf(readV1)); err == nil {
		t.Fatal("Check with a failing store returned no error")
	}
	f.wantStatus(t, "fs", "read", Approved)
}

// raceStore acts as if another gateway sharing the file trusted the
// upstream between this gateway's Load and Trust.
type raceStore struct {
	*MemoryStore
	otherPins map[string]Pin
	raced     bool
}

func (r *raceStore) Trust(ctx context.Context, upstream string, pins map[string]Pin, at time.Time) error {
	if !r.raced {
		r.raced = true
		if err := r.MemoryStore.Trust(ctx, upstream, r.otherPins, at); err != nil {
			return err
		}
	}
	return r.MemoryStore.Trust(ctx, upstream, pins, at)
}

func TestCheckerLosesTrustRace(t *testing.T) {
	store := &raceStore{MemoryStore: NewMemoryStore(), otherPins: map[string]Pin{"read": pinOf(t, readV1)}}
	f := newChecker(t, store, "fs")
	// This gateway sees v2. The other gateway trusted v1 first, so v2 is a
	// change and must not pass.
	if got := f.check(t, "fs", readV2); len(got) != 0 {
		t.Errorf("passed %v after losing the trust race, want nothing", got)
	}
	f.wantStatus(t, "fs", "read", Quarantined)
	if want := []alert{{"fs", "read", ReasonChanged}}; !slices.Equal(*f.alerts, want) {
		t.Errorf("alerts = %v, want %v", *f.alerts, want)
	}
}

func TestNewCheckerNeedsStore(t *testing.T) {
	if _, err := NewChecker(nil, CheckerOptions{}); err == nil {
		t.Error("NewChecker(nil) worked, want an error")
	}
}

// Lists and calls run at once in the gateway; the race detector checks the
// shared state.
func TestCheckerConcurrentUse(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	f.check(t, "fs", readV1, writeV1)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			tools := toolsOf(readV1, writeV1)
			if i%2 == 1 {
				tools = toolsOf(readV2, writeV1)
			}
			if _, err := f.c.Check(context.Background(), "fs", 0, tools); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() { f.c.Status("fs", "write") })
	}
	wg.Wait()
	f.wantStatus(t, "fs", "write", Approved)
}

// By default a new upstream's tools all wait for a person, so a server that
// is already compromised the first time it is seen doesn't get approved.
func TestCheckerReviewFirstByDefault(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	if got := f.check(t, "gh", readV1, writeV1); len(got) != 0 {
		t.Errorf("first sight of a review-first upstream passed %v, want nothing", got)
	}
	f.wantStatus(t, "gh", "read", Quarantined)
	f.wantStatus(t, "gh", "write", Quarantined)
	want := []alert{{"gh", "read", ReasonNew}, {"gh", "write", ReasonNew}}
	if !slices.Equal(*f.alerts, want) {
		t.Errorf("alerts = %v, want %v", *f.alerts, want)
	}
	if logs := f.logs.String(); !strings.Contains(logs, "tools wait for review") || strings.Contains(logs, "trusted on first sight") {
		t.Errorf("first-sight log should say the tools wait for review:\n%s", logs)
	}
	known, tools := mustLoad(t, f.store, "gh")
	if !known || len(tools) != 2 || tools["read"].Approved != nil || !tools["read"].Quarantined() {
		t.Fatalf("store: known %v, tools %+v; want both pending, none approved", known, tools)
	}

	// Seen again: still nothing, and no second round of alerts.
	f.check(t, "gh", readV1, writeV1)
	if len(*f.alerts) != 2 {
		t.Errorf("alerted again for the same unreviewed tools: %v", *f.alerts)
	}

	// Once a person approves one, it passes.
	if err := f.store.Approve(context.Background(), "gh", "read", pinOf(t, readV1).Hash, t0); err != nil {
		t.Fatal(err)
	}
	if got := f.check(t, "gh", readV1, writeV1); !slices.Equal(got, []string{"read"}) {
		t.Errorf("after approving read, passed %v", got)
	}
}

func TestCheckerReviewFirstWithNoTools(t *testing.T) {
	f := newChecker(t, NewMemoryStore())
	f.check(t, "gh")
	if known, _ := mustLoad(t, f.store, "gh"); !known {
		t.Fatal("an upstream with no tools should still be recorded as seen")
	}
	if got := f.check(t, "gh", newTool); len(got) != 0 {
		t.Errorf("a later tool passed %v, want it quarantined", got)
	}
}

func TestStatusString(t *testing.T) {
	for status, want := range map[Status]string{
		Unchecked: "unchecked", Approved: "approved", Quarantined: "quarantined", Unknown: "unknown", Status(9): "Status(9)",
	} {
		if got := status.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", int(status), got, want)
		}
	}
}

func TestCheckerForget(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	f.check(t, "fs", readV1)
	f.check(t, "db", readV1)
	f.c.Forget("fs")
	f.wantStatus(t, "fs", "read", Unchecked)
	f.wantStatus(t, "db", "read", Quarantined) // other upstreams keep their result
	f.check(t, "fs", readV1)
	f.wantStatus(t, "fs", "read", Approved)
}

// A check of tools fetched before Forget must not set statuses for the new
// process. The tools stay Unchecked, so the next call checks again.
func TestCheckerDropsCheckFromBeforeForget(t *testing.T) {
	f := newChecker(t, NewMemoryStore(), "fs")
	f.check(t, "fs", readV1)
	gen := f.c.Generation("fs")
	f.c.Forget("fs")
	if f.c.Generation("fs") == gen {
		t.Fatal("Forget didn't change the generation")
	}
	if _, err := f.c.Check(context.Background(), "fs", gen, toolsOf(readV1)); err != nil {
		t.Fatal(err)
	}
	f.wantStatus(t, "fs", "read", Unchecked)
}

// loadBarrierStore lets a set number of Loads finish before any of them
// returns, so concurrent checks all read the store before any writes to it.
type loadBarrierStore struct {
	*MemoryStore
	wg *sync.WaitGroup
}

func (b loadBarrierStore) Load(ctx context.Context, upstream string) (bool, map[string]ToolRecord, error) {
	known, records, err := b.MemoryStore.Load(ctx, upstream)
	b.wg.Done()
	b.wg.Wait()
	return known, records, err
}

// Found by the demo: a tools/list and a call that arrive together both
// check the same changed tool, and each saw no pending version, so the
// change was alerted (and counted) twice.
func TestCheckerAlertsOnceForConcurrentChecks(t *testing.T) {
	mem := NewMemoryStore()
	f := newChecker(t, mem, "fs")
	f.check(t, "fs", readV1)

	var loads sync.WaitGroup
	loads.Add(2)
	var mu sync.Mutex
	var reasons []Reason
	c, err := NewChecker(loadBarrierStore{mem, &loads}, CheckerOptions{OnQuarantine: func(_, _ string, r Reason) {
		mu.Lock()
		defer mu.Unlock()
		reasons = append(reasons, r)
	}})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if _, err := c.Check(context.Background(), "fs", 0, toolsOf(readV2)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(reasons) != 1 || reasons[0] != ReasonChanged {
		t.Fatalf("alerts = %v, want one changed", reasons)
	}
}
