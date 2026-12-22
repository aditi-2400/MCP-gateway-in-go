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

// Reasons the audit log gives for a call refused by pinning.
const (
	QuarantinedReason = "tool quarantined: waiting for review"
	CheckFailedReason = "tool could not be checked against its approved version"
)

// Reason says why a tool was quarantined.
type Reason string

const (
	// ReasonChanged is a tool whose definition differs from the approved one.
	ReasonChanged Reason = "changed"
	// ReasonNew is a tool that appeared after its upstream was trusted.
	ReasonNew Reason = "new"
)

// Status is where one tool stands after its upstream's last check.
type Status int

const (
	// Unchecked means the upstream has no check result yet, or its last
	// check failed. Run a check before deciding.
	Unchecked Status = iota
	// Approved tools match their approved version and may be called.
	Approved
	// Quarantined tools wait for a person to approve them.
	Quarantined
	// Unknown tools were not in the upstream's last tools/list.
	Unknown
)

func (s Status) String() string {
	switch s {
	case Unchecked:
		return "unchecked"
	case Approved:
		return "approved"
	case Quarantined:
		return "quarantined"
	case Unknown:
		return "unknown"
	}
	return fmt.Sprintf("Status(%d)", int(s))
}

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

	// statuses holds, per upstream, each tool's Status from its last check
	// (Approved or Quarantined). Calls read it, so they never wait for the
	// store.
	mu       sync.RWMutex
	statuses map[string]map[string]Status
	// generations counts Forget calls per upstream. A check only keeps its
	// result if the count didn't change since its tools were fetched.
	generations map[string]uint64
	// alerted holds the last pending hash alerted on per upstream and tool,
	// so two checks running at once alert on a change only once.
	alerted map[toolKey]string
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
		statuses:        map[string]map[string]Status{},
		generations:     map[string]uint64{},
		alerted:         map[toolKey]string{},
	}, nil
}

// Status says where tool (the upstream's own name) stood at the last check
// of upstream.
func (c *Checker) Status(upstream, tool string) Status {
	c.mu.RLock()
	defer c.mu.RUnlock()
	tools, checked := c.statuses[upstream]
	if !checked {
		return Unchecked
	}
	if s, ok := tools[tool]; ok {
		return s
	}
	return Unknown
}

// Generation identifies the upstream's current process for Check. Read it
// before fetching the tools you pass to Check.
func (c *Checker) Generation(upstream string) uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.generations[upstream]
}

// Forget drops the upstream's last check result, so its tools are Unchecked
// until the next check. Call it when the upstream restarts: the new process
// may list different tools. Checks of tools fetched before Forget still
// save pending versions and alert, but their result is not kept.
func (c *Checker) Forget(upstream string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generations[upstream]++
	delete(c.statuses, upstream)
}

// Check takes one upstream's tools from tools/list, with the upstream's own
// names, and returns the ones that may be shown and called. gen is the
// upstream's Generation from before the tools were fetched. A tool passes
// only if it matches its approved version; any other tool is quarantined.
// The first time an upstream is seen nothing is approved yet, unless it is
// in TrustOnFirstUse, in which case all its current tools are approved.
// Malformed tools and repeated names (after the first) are dropped.
//
// On a store error it returns the error and nothing passes: the upstream's
// earlier result is forgotten, so calls fail closed until a check works. If
// ctx is done, the earlier result is kept, since nothing new was learned.
func (c *Checker) Check(ctx context.Context, upstream string, gen uint64, tools []json.RawMessage) (passed []json.RawMessage, err error) {
	defer func() {
		if err != nil && ctx.Err() == nil {
			c.mu.Lock()
			delete(c.statuses, upstream)
			c.mu.Unlock()
		}
	}()

	names, pins, raws := c.fingerprintAll(upstream, tools)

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
			c.setStatuses(upstream, gen, names, nil)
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

	var approved, quarantined []string
	for i, name := range names {
		pin := pins[name]
		record := records[name] // zero for a tool never seen: nothing approved
		if record.Approved != nil && record.Approved.Hash == pin.Hash {
			approved = append(approved, name)
			passed = append(passed, raws[i])
			continue
		}
		if err := c.quarantine(ctx, upstream, name, pin, record); err != nil {
			return nil, err
		}
		quarantined = append(quarantined, name)
	}
	c.setStatuses(upstream, gen, approved, quarantined)
	return passed, nil
}

// quarantine saves pin as pending and raises an alert, unless that same
// version was already pending.
func (c *Checker) quarantine(ctx context.Context, upstream, tool string, pin Pin, record ToolRecord) error {
	if err := c.store.Quarantine(ctx, upstream, tool, pin, c.now()); err != nil {
		return fmt.Errorf("pinning: check %s: %w", upstream, err)
	}
	// A version that was already pending when the check began, or that a
	// check running at the same time already alerted on, is not new.
	firstAlert := c.markAlerted(upstream, tool, pin.Hash)
	if (record.Pending != nil && record.Pending.Hash == pin.Hash) || !firstAlert {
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

// markAlerted records hash as the tool's alerted pending version and
// reports whether it wasn't already.
func (c *Checker) markAlerted(upstream, tool, hash string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := toolKey{upstream, tool}
	if c.alerted[key] == hash {
		return false
	}
	c.alerted[key] = hash
	return true
}

func (c *Checker) alert(upstream, tool string, reason Reason) {
	if c.onQuarantine != nil {
		c.onQuarantine(upstream, tool, reason)
	}
}

// setStatuses keeps a check's result, unless the upstream was forgotten
// since its tools were fetched: then they may be the old process's tools.
func (c *Checker) setStatuses(upstream string, gen uint64, approved, quarantined []string) {
	statuses := make(map[string]Status, len(approved)+len(quarantined))
	for _, name := range approved {
		statuses[name] = Approved
	}
	for _, name := range quarantined {
		statuses[name] = Quarantined
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.generations[upstream] != gen {
		c.logger.Info("dropping check of tools listed before the upstream restarted", "upstream", upstream)
		return
	}
	c.statuses[upstream] = statuses
}

// fingerprintAll returns the names in order, each name's Pin, and each
// kept tool's raw JSON. Malformed tools and repeated names are dropped with
// a warning, the same way the router keeps the first of a repeated name.
func (c *Checker) fingerprintAll(upstream string, tools []json.RawMessage) (names []string, pins map[string]Pin, raws []json.RawMessage) {
	pins = make(map[string]Pin, len(tools))
	for i, raw := range tools {
		pin, err := Fingerprint(raw)
		if err != nil {
			c.logger.Warn("skipping malformed tool", "upstream", upstream, "index", i, "error", err)
			continue
		}
		var named struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &named); err != nil {
			continue
		}
		if _, seen := pins[named.Name]; seen {
			c.logger.Warn("skipping duplicate tool", "upstream", upstream, "tool", named.Name)
			continue
		}
		pins[named.Name] = pin
		names = append(names, named.Name)
		raws = append(raws, raw)
	}
	return names, pins, raws
}
