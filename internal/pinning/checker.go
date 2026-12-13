package pinning

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"time"
)

// Reason says why a tool was quarantined.
type Reason string

const (
	// ReasonChanged is a tool whose definition differs from the approved one.
	ReasonChanged Reason = "changed"
	// ReasonNew is a tool that appeared after its upstream was trusted.
	ReasonNew Reason = "new"
)

// CheckerOptions are optional parts of a Checker.
type CheckerOptions struct {
	// TrustOnFirstUse names upstreams whose tools are approved without review
	// the first time the upstream is seen. Every other upstream starts with
	// all its tools quarantined until a person approves them, so a server
	// that is already compromised when first seen doesn't get approved.
	TrustOnFirstUse map[string]bool
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
	// Logger gets a line when an upstream is trusted and a warning when a
	// tool is quarantined. Nil discards them.
	Logger *slog.Logger
	// OnQuarantine, if set, is called once for each new pending version, for
	// example to count it in a metric.
	OnQuarantine func(upstream, tool string, reason Reason)
}

// Checker compares upstream tools with their approved versions. It is safe
// for concurrent use.
type Checker struct {
	store           Store
	trustOnFirstUse map[string]bool
	now             func() time.Time
	logger          *slog.Logger
	onQuarantine    func(upstream, tool string, reason Reason)

	// allowed holds, per upstream, the tools that passed its last check.
	// Calls read it, so they never wait for the store.
	mu      sync.RWMutex
	allowed map[string]map[string]bool
}

// NewChecker returns a Checker that keeps pins in store.
func NewChecker(store Store, opts CheckerOptions) (*Checker, error) {
	if store == nil {
		return nil, errors.New("pinning: checker needs a store")
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Checker{
		store:           store,
		trustOnFirstUse: maps.Clone(opts.TrustOnFirstUse),
		now:             opts.Now,
		logger:          opts.Logger,
		onQuarantine:    opts.OnQuarantine,
		allowed:         map[string]map[string]bool{},
	}, nil
}

// Allowed reports whether tool (the upstream's own name) passed the last
// check of upstream. checked is false if upstream has no check result yet,
// so the caller can run one before deciding.
func (c *Checker) Allowed(upstream, tool string) (allowed, checked bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	tools, checked := c.allowed[upstream]
	return tools[tool], checked
}

// Check takes one upstream's tools from tools/list, with the upstream's own
// names, and returns the ones that may be shown and called. A tool passes
// only if it matches its approved version; any other tool is quarantined.
// The first time an upstream is seen nothing is approved yet, unless it is
// in TrustOnFirstUse, in which case all its current tools are approved.
// Malformed tools and repeated names (after the first) are dropped.
//
// On a store error it returns the error and nothing passes: the upstream's
// earlier result is forgotten, so calls fail closed until a check works. If
// ctx is done, the earlier result is kept, since nothing new was learned.
func (c *Checker) Check(ctx context.Context, upstream string, tools []json.RawMessage) (passed []json.RawMessage, err error) {
	defer func() {
		if err != nil && ctx.Err() == nil {
			c.mu.Lock()
			delete(c.allowed, upstream)
			c.mu.Unlock()
		}
	}()

	names, pins, raws := fingerprintAll(tools)

	known, records, err := c.store.Load(ctx, upstream)
	if err != nil {
		return nil, fmt.Errorf("pinning: check %s: %w", upstream, err)
	}
	if !known {
		trustAll := c.trustOnFirstUse[upstream]
		approve := map[string]Pin{} // records the upstream as seen, approves nothing
		if trustAll {
			approve = pins
		}
		switch err := c.store.Trust(ctx, upstream, approve, c.now()); {
		case err == nil && trustAll:
			c.logger.Info("upstream trusted on first sight", "upstream", upstream, "tools", len(pins))
			c.setAllowed(upstream, names)
			return raws, nil
		case err == nil:
			// records is empty, so the loop below quarantines every tool.
			c.logger.Info("new upstream: its tools wait for review", "upstream", upstream, "tools", len(pins))
		case errors.Is(err, ErrUpstreamKnown):
			// Another gateway on the same file trusted it first. Compare
			// with what it saved.
			if _, records, err = c.store.Load(ctx, upstream); err != nil {
				return nil, fmt.Errorf("pinning: check %s: %w", upstream, err)
			}
		default:
			return nil, fmt.Errorf("pinning: check %s: %w", upstream, err)
		}
	}

	var allowed []string
	for i, name := range names {
		pin := pins[name]
		record := records[name] // zero for a tool never seen: nothing approved
		if record.Approved != nil && record.Approved.Hash == pin.Hash {
			allowed = append(allowed, name)
			passed = append(passed, raws[i])
			continue
		}
		if err := c.quarantine(ctx, upstream, name, pin, record); err != nil {
			return nil, err
		}
	}
	c.setAllowed(upstream, allowed)
	return passed, nil
}

// quarantine saves pin as pending and raises an alert, unless that same
// version was already pending.
func (c *Checker) quarantine(ctx context.Context, upstream, tool string, pin Pin, record ToolRecord) error {
	if err := c.store.Quarantine(ctx, upstream, tool, pin, c.now()); err != nil {
		return fmt.Errorf("pinning: check %s: %w", upstream, err)
	}
	if record.Pending != nil && record.Pending.Hash == pin.Hash {
		return nil
	}
	if record.Approved == nil {
		c.logger.Warn("tool quarantined: not approved yet",
			"upstream", upstream, "tool", tool, "new_hash", pin.Hash)
		c.alert(upstream, tool, ReasonNew)
		return nil
	}
	c.logger.Warn("tool quarantined: definition changed since it was approved",
		"upstream", upstream, "tool", tool, "approved_hash", record.Approved.Hash, "new_hash", pin.Hash)
	c.alert(upstream, tool, ReasonChanged)
	return nil
}

func (c *Checker) alert(upstream, tool string, reason Reason) {
	if c.onQuarantine != nil {
		c.onQuarantine(upstream, tool, reason)
	}
}

func (c *Checker) setAllowed(upstream string, names []string) {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.allowed[upstream] = set
}

// fingerprintAll returns the names in order, each name's Pin, and each
// kept tool's raw JSON. Malformed tools and repeated names are dropped, the
// same way the router keeps the first of a repeated name.
func fingerprintAll(tools []json.RawMessage) (names []string, pins map[string]Pin, raws []json.RawMessage) {
	pins = make(map[string]Pin, len(tools))
	for _, raw := range tools {
		pin, err := Fingerprint(raw)
		if err != nil {
			continue
		}
		var named struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &named); err != nil {
			continue
		}
		if _, seen := pins[named.Name]; seen {
			continue
		}
		pins[named.Name] = pin
		names = append(names, named.Name)
		raws = append(raws, raw)
	}
	return names, pins, raws
}
