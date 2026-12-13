package pinning

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

var (
	// ErrUpstreamKnown is returned by Trust for an upstream already trusted.
	ErrUpstreamKnown = errors.New("pinning: upstream was already trusted")
	// ErrUnknownUpstream is returned by Quarantine for an upstream never
	// trusted.
	ErrUnknownUpstream = errors.New("pinning: upstream was never trusted")
	// ErrNothingPending is returned by Approve when the tool has no pending
	// version with the given hash.
	ErrNothingPending = errors.New("pinning: no pending version with that hash")
)

// ToolRecord is what is stored about one tool of one upstream.
type ToolRecord struct {
	Upstream string
	Tool     string // the upstream's own name, without the gateway's prefix

	// Approved is the version calls may use. Nil for a tool that appeared
	// after its upstream was trusted and was never approved.
	Approved   *Pin
	ApprovedAt time.Time

	// Pending is the newest version that differs from Approved, waiting for
	// a person. Nil when there is none.
	Pending      *Pin
	PendingSince time.Time // when this pending version was first seen
}

// Quarantined reports whether the tool has a version waiting for approval.
func (r ToolRecord) Quarantined() bool {
	return r.Pending != nil
}

// Store keeps approved and pending tool versions. Tools are named without
// the gateway's prefix.
type Store interface {
	// Load returns whether upstream was ever trusted, and its tools by name.
	Load(ctx context.Context, upstream string) (known bool, tools map[string]ToolRecord, err error)
	// Trust approves every tool in pins the first time an upstream is seen.
	// It returns ErrUpstreamKnown, and changes nothing, if upstream was
	// already trusted.
	Trust(ctx context.Context, upstream string, pins map[string]Pin, at time.Time) error
	// Quarantine saves pin as the tool's pending version. Saving the same
	// pending version again keeps its PendingSince. It returns
	// ErrUnknownUpstream if upstream was never trusted.
	Quarantine(ctx context.Context, upstream, tool string, pin Pin, at time.Time) error
	// Approve makes the tool's pending version the approved one, only if
	// its hash is hash. Otherwise it returns ErrNothingPending.
	Approve(ctx context.Context, upstream, tool, hash string, at time.Time) error
	// List returns every tool, sorted by upstream and then tool.
	List(ctx context.Context) ([]ToolRecord, error)
}

type toolKey struct{ upstream, tool string }

// MemoryStore is a Store kept in memory, for tests. It is safe for
// concurrent use.
type MemoryStore struct {
	mu        sync.Mutex
	upstreams map[string]bool
	tools     map[toolKey]ToolRecord
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{upstreams: map[string]bool{}, tools: map[toolKey]ToolRecord{}}
}

// Load implements Store.
func (m *MemoryStore) Load(_ context.Context, upstream string) (bool, map[string]ToolRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tools := map[string]ToolRecord{}
	for k, r := range m.tools {
		if k.upstream == upstream {
			tools[k.tool] = copyRecord(r)
		}
	}
	return m.upstreams[upstream], tools, nil
}

// Trust implements Store.
func (m *MemoryStore) Trust(_ context.Context, upstream string, pins map[string]Pin, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.upstreams[upstream] {
		return fmt.Errorf("%w: %s", ErrUpstreamKnown, upstream)
	}
	m.upstreams[upstream] = true
	for tool, pin := range pins {
		m.tools[toolKey{upstream, tool}] = ToolRecord{
			Upstream: upstream, Tool: tool, Approved: copyPin(&pin), ApprovedAt: at,
		}
	}
	return nil
}

// Quarantine implements Store.
func (m *MemoryStore) Quarantine(_ context.Context, upstream, tool string, pin Pin, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.upstreams[upstream] {
		return fmt.Errorf("%w: %s", ErrUnknownUpstream, upstream)
	}
	k := toolKey{upstream, tool}
	r, ok := m.tools[k]
	if !ok {
		r = ToolRecord{Upstream: upstream, Tool: tool}
	}
	if r.Pending != nil && r.Pending.Hash == pin.Hash {
		return nil
	}
	r.Pending, r.PendingSince = copyPin(&pin), at
	m.tools[k] = r
	return nil
}

// Approve implements Store.
func (m *MemoryStore) Approve(_ context.Context, upstream, tool, hash string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := toolKey{upstream, tool}
	r, ok := m.tools[k]
	if !ok || r.Pending == nil || r.Pending.Hash != hash {
		return fmt.Errorf("%w: %s", ErrNothingPending, hash)
	}
	r.Approved, r.ApprovedAt = r.Pending, at
	r.Pending, r.PendingSince = nil, time.Time{}
	m.tools[k] = r
	return nil
}

// List implements Store.
func (m *MemoryStore) List(_ context.Context) ([]ToolRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ToolRecord, 0, len(m.tools))
	for _, r := range m.tools {
		out = append(out, copyRecord(r))
	}
	slices.SortFunc(out, func(a, b ToolRecord) int {
		return cmp.Or(cmp.Compare(a.Upstream, b.Upstream), cmp.Compare(a.Tool, b.Tool))
	})
	return out, nil
}

func copyPin(p *Pin) *Pin {
	if p == nil {
		return nil
	}
	return &Pin{Hash: p.Hash, Definition: bytes.Clone(p.Definition)}
}

func copyRecord(r ToolRecord) ToolRecord {
	r.Approved = copyPin(r.Approved)
	r.Pending = copyPin(r.Pending)
	return r
}
