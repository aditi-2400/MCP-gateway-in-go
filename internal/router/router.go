// Package router is the gateway's MCP server logic for several upstreams. It
// answers server/discover itself, merges tools/list from every upstream with
// each tool name prefixed by its upstream's name, sends tools/call to the
// upstream its prefix names, and rejects methods it cannot route.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/audit/note"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/breaker"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/jsonrpc"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/mcp"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/pinning"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/progress"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/upstream"
)

// errPinCheck marks a failed pinning check, as opposed to a failed upstream.
var errPinCheck = errors.New("pinning check failed")

// Pins checks upstream tools against their approved versions, like
// pinning.Checker. Tool names are the upstream's own, without the prefix.
type Pins interface {
	// Generation identifies the upstream's current process. It is read
	// before fetching tools, and passed to Check with them.
	Generation(upstream string) uint64
	// Check returns the tools that may be shown and called.
	Check(ctx context.Context, upstream string, gen uint64, tools []json.RawMessage) ([]json.RawMessage, error)
	// Status says where a tool stood at its upstream's last check.
	Status(upstream, tool string) pinning.Status
}

// Separator joins an upstream name and a tool name: fs__read_file.
const Separator = "__"

// DefaultMaxPages limits how many tools/list pages are read from one
// upstream, so a server that keeps returning a cursor cannot loop forever.
const DefaultMaxPages = 100

const (
	serverName    = "mcp-gateway"
	serverVersion = "dev"
)

// Upstream is what the router needs from an upstream connection.
// upstream.Conn and upstream.Process satisfy it; tests use fakes.
type Upstream interface {
	Call(ctx context.Context, method string, params json.RawMessage) (*jsonrpc.Message, error)
}

// Named is an upstream and the name that prefixes its tools.
type Named struct {
	Name     string
	Upstream Upstream
	// Timeout limits each call to this upstream. Zero means no limit of its
	// own; a shorter deadline already on the request still wins.
	Timeout time.Duration
	// Breaker, if set, refuses calls while this upstream looks unhealthy.
	// Calls that time out or find the connection closed count as failures.
	Breaker *breaker.Breaker
}

// Options configures a Router. Zero values pick defaults.
type Options struct {
	MaxPages int
	Logger   *slog.Logger
	// Pins, if set, hides and refuses tools that don't match their approved
	// version. Nil means every tool an upstream lists is passed on.
	Pins Pins
}

// Router answers client requests using several upstreams. It is safe for
// concurrent use.
type Router struct {
	upstreams []Named // in config order, which is the order tools are listed in
	byName    map[string]Upstream
	maxPages  int
	logger    *slog.Logger
	pins      Pins

	// schemas caches each tool's inputSchema from the last successful
	// tools/list of its upstream: upstream name -> prefixed tool -> schema.
	schemaMu sync.Mutex
	schemas  map[string]map[string]json.RawMessage
}

// New returns a Router over upstreams. Names must be non-empty, unique, and
// free of underscores, so a prefixed tool name splits only one way.
func New(upstreams []Named, opts Options) (*Router, error) {
	if len(upstreams) == 0 {
		return nil, errors.New("router: no upstreams")
	}
	byName := make(map[string]Upstream, len(upstreams))
	for _, u := range upstreams {
		_, duplicate := byName[u.Name]
		switch {
		case u.Name == "":
			return nil, errors.New("router: upstream with empty name")
		case strings.Contains(u.Name, "_"):
			return nil, fmt.Errorf("router: upstream name %q contains '_'", u.Name)
		case duplicate:
			return nil, fmt.Errorf("router: duplicate upstream name %q", u.Name)
		case u.Upstream == nil:
			return nil, fmt.Errorf("router: upstream %q is nil", u.Name)
		case u.Timeout < 0:
			return nil, fmt.Errorf("router: upstream %q has a negative timeout", u.Name)
		}
		byName[u.Name] = u.Upstream
	}
	// Wrapped once here, so every call to the upstream gets its timeout and
	// breaker. The timeout is inside the breaker, so the breaker sees it.
	named := make([]Named, len(upstreams))
	for i, u := range upstreams {
		if u.Timeout > 0 {
			u.Upstream = &timeoutUpstream{next: u.Upstream, timeout: u.Timeout}
		}
		if u.Breaker != nil {
			u.Upstream = &breakerUpstream{next: u.Upstream, breaker: u.Breaker}
		}
		byName[u.Name] = u.Upstream
		named[i] = u
	}

	if opts.MaxPages <= 0 {
		opts.MaxPages = DefaultMaxPages
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	return &Router{
		upstreams: named,
		byName:    byName,
		maxPages:  opts.MaxPages,
		logger:    opts.Logger,
		pins:      opts.Pins,
		schemas:   make(map[string]map[string]json.RawMessage),
	}, nil
}

// Call answers one client request. Protocol errors come back as a message
// with Error set and a nil error; a non-nil error means no answer could be
// produced (for example, ctx was cancelled).
func (r *Router) Call(ctx context.Context, method string, params json.RawMessage) (*jsonrpc.Message, error) {
	switch method {
	case "server/discover":
		if rpcErr := mcp.CheckMeta(params); rpcErr != nil {
			return errorMessage(rpcErr), nil
		}
		return r.discover()
	case "tools/list":
		if rpcErr := mcp.CheckMeta(params); rpcErr != nil {
			return errorMessage(rpcErr), nil
		}
		return r.listTools(ctx, params)
	case "tools/call":
		if rpcErr := mcp.CheckMeta(params); rpcErr != nil {
			return errorMessage(rpcErr), nil
		}
		return r.callTool(ctx, params)
	default:
		return errorMessage(&jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "Method not found: " + method}), nil
	}
}

// Notify handles a client notification. None of the client notifications in
// 2026-07-28 need to reach upstreams yet (the proxy handles cancellation), so
// they are dropped.
func (r *Router) Notify(_ context.Context, method string, _ json.RawMessage) error {
	r.logger.Debug("dropping client notification", "method", method)
	return nil
}

func (r *Router) discover() (*jsonrpc.Message, error) {
	type implementation struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	return resultMessage(struct {
		ResultType        string                    `json:"resultType"`
		SupportedVersions []string                  `json:"supportedVersions"`
		Capabilities      map[string]struct{}       `json:"capabilities"`
		Meta              map[string]implementation `json:"_meta"`
	}{
		ResultType:        "complete",
		SupportedVersions: []string{mcp.ProtocolVersion},
		// No listChanged: the gateway does not send list-changed notifications yet.
		Capabilities: map[string]struct{}{"tools": {}},
		Meta: map[string]implementation{
			"io.modelcontextprotocol/serverInfo": {Name: serverName, Version: serverVersion},
		},
	})
}

type listParams struct {
	Meta   json.RawMessage `json:"_meta"`
	Cursor *string         `json:"cursor,omitempty"`
}

// listTools asks every upstream for all of its tools at once, and returns
// them merged and prefixed in config order. An upstream that fails is left
// out and logged, so one broken server does not hide every tool. If none
// answer, the client gets an error.
func (r *Router) listTools(ctx context.Context, params json.RawMessage) (*jsonrpc.Message, error) {
	var p listParams
	if err := json.Unmarshal(params, &p); err != nil {
		return errorMessage(&jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "invalid tools/list params"}), nil
	}
	if p.Cursor != nil {
		// The gateway returns every tool in one page, so it never hands out
		// cursors and none can be valid.
		return errorMessage(&jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "invalid cursor"}), nil
	}

	// Progress from several upstreams would not add up to one increasing
	// count, so a fanned-out list reports none.
	meta := progress.Strip(p.Meta)

	type fetched struct {
		tools []json.RawMessage
		err   error
	}
	results := make([]fetched, len(r.upstreams))
	var wg sync.WaitGroup
	for i, u := range r.upstreams {
		wg.Go(func() {
			results[i].tools, results[i].err = r.checkedTools(ctx, u.Name, u.Upstream, meta)
		})
	}
	wg.Wait()

	// A cancelled request gets no answer. A timeout still returns whatever
	// the faster upstreams sent, since a partial list is the agreed behavior.
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, fmt.Errorf("router: tools/list: %w", ctx.Err())
	}

	merged := []json.RawMessage{}
	answered := 0
	for i, res := range results {
		name := r.upstreams[i].Name
		if res.err != nil {
			r.logger.Warn("leaving upstream out of tools/list", "upstream", name, "error", res.err)
			continue
		}
		answered++
		tools, schemas := r.prefixTools(name, res.tools)
		r.storeSchemas(name, schemas)
		merged = append(merged, tools...)
	}
	if answered == 0 {
		return errorMessage(&jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "no upstream answered tools/list"}), nil
	}

	return resultMessage(struct {
		ResultType string            `json:"resultType"`
		Tools      []json.RawMessage `json:"tools"`
	}{"complete", merged})
}

// fetchTools reads every tools/list page from one upstream.
func (r *Router) fetchTools(ctx context.Context, up Upstream, meta json.RawMessage) ([]json.RawMessage, error) {
	var tools []json.RawMessage
	var cursor *string
	for range r.maxPages {
		params, err := json.Marshal(listParams{Meta: meta, Cursor: cursor})
		if err != nil {
			return nil, fmt.Errorf("encode tools/list params: %w", err)
		}
		resp, err := up.Call(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("upstream returned error: %w", resp.Error)
		}

		var page struct {
			ResultType string            `json:"resultType"`
			Tools      []json.RawMessage `json:"tools"`
			NextCursor *string           `json:"nextCursor"`
		}
		if err := json.Unmarshal(resp.Result, &page); err != nil {
			return nil, fmt.Errorf("decode tools/list result: %w", err)
		}
		if page.ResultType != "" && page.ResultType != "complete" {
			return nil, fmt.Errorf("unexpected tools/list resultType %q", page.ResultType)
		}
		tools = append(tools, page.Tools...)

		// Only a missing or null nextCursor ends the list. An empty string
		// is a real cursor.
		if page.NextCursor == nil {
			return tools, nil
		}
		cursor = page.NextCursor
	}
	return nil, fmt.Errorf("tools/list still had more pages after %d", r.maxPages)
}

// prefixTools renames each tool to prefix__name and leaves every other field
// untouched. A malformed tool is skipped so it cannot hide the others, and a
// repeated name keeps only the first tool. It also returns each kept tool's
// inputSchema by prefixed name.
func (r *Router) prefixTools(prefix string, tools []json.RawMessage) ([]json.RawMessage, map[string]json.RawMessage) {
	out := make([]json.RawMessage, 0, len(tools))
	schemas := make(map[string]json.RawMessage, len(tools))
	for i, raw := range tools {
		name, tool, schema, err := prefixTool(prefix, raw)
		if err != nil {
			r.logger.Warn("skipping malformed tool", "upstream", prefix, "index", i, "error", err)
			continue
		}
		if _, seen := schemas[name]; seen {
			r.logger.Warn("skipping duplicate tool", "upstream", prefix, "tool", name)
			continue
		}
		schemas[name] = schema
		out = append(out, tool)
	}
	return out, schemas
}

func prefixTool(prefix string, raw json.RawMessage) (name string, tool, schema json.RawMessage, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return "", nil, nil, errors.New("tool is not a JSON object")
	}
	var original string
	if err := json.Unmarshal(fields["name"], &original); err != nil || original == "" {
		return "", nil, nil, errors.New("tool has no name")
	}

	name = prefix + Separator + original
	encodedName, err := json.Marshal(name)
	if err != nil {
		return "", nil, nil, fmt.Errorf("encode tool name: %w", err)
	}
	fields["name"] = encodedName
	if tool, err = json.Marshal(fields); err != nil {
		return "", nil, nil, fmt.Errorf("encode tool: %w", err)
	}
	return name, tool, fields["inputSchema"], nil
}

func (r *Router) storeSchemas(upstreamName string, schemas map[string]json.RawMessage) {
	r.schemaMu.Lock()
	defer r.schemaMu.Unlock()
	r.schemas[upstreamName] = schemas
}

func (r *Router) cachedSchema(upstreamName, tool string) (json.RawMessage, bool) {
	r.schemaMu.Lock()
	defer r.schemaMu.Unlock()
	schema, ok := r.schemas[upstreamName][tool]
	return schema, ok
}

// KnownTool reports whether a prefixed tool name was in its upstream's last
// tools/list. It only reads the cache and never calls an upstream, so it is
// cheap enough for metrics labels.
func (r *Router) KnownTool(tool string) bool {
	prefix, _, ok := strings.Cut(tool, Separator)
	if !ok {
		return false
	}
	_, found := r.cachedSchema(prefix, tool)
	return found
}

// ToolSchema returns the inputSchema of a prefixed tool such as fs__read_file.
// It uses the schemas from the last tools/list, and lists that one upstream
// again if the tool is not known yet (for example, a client calling without
// listing first, or a tool added since). meta is the caller's _meta, needed
// for the upstream request. found is false for an unknown upstream or a tool
// the upstream does not have.
func (r *Router) ToolSchema(ctx context.Context, tool string, meta json.RawMessage) (schema json.RawMessage, found bool, err error) {
	prefix, _, ok := strings.Cut(tool, Separator)
	up, known := r.byName[prefix]
	if !ok || !known {
		return nil, false, nil
	}
	if schema, ok := r.cachedSchema(prefix, tool); ok {
		return schema, true, nil
	}

	schemas, err := r.refresh(ctx, prefix, up, meta)
	if err != nil {
		return nil, false, fmt.Errorf("router: list %s for tool schema: %w", prefix, err)
	}
	schema, found = schemas[tool]
	return schema, found, nil
}

// checkedTools lists one upstream's tools and keeps the ones pinning lets
// through. A pinning failure wraps errPinCheck.
func (r *Router) checkedTools(ctx context.Context, name string, up Upstream, meta json.RawMessage) ([]json.RawMessage, error) {
	if r.pins == nil {
		return r.fetchTools(ctx, up, meta)
	}
	gen := r.pins.Generation(name)
	tools, err := r.fetchTools(ctx, up, meta)
	if err != nil {
		return nil, err
	}
	passed, err := r.pins.Check(ctx, name, gen, tools)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPinCheck, err)
	}
	return passed, nil
}

// refresh lists one upstream again, updates its schema cache, and returns
// the cached schemas by prefixed name.
func (r *Router) refresh(ctx context.Context, name string, up Upstream, meta json.RawMessage) (map[string]json.RawMessage, error) {
	tools, err := r.checkedTools(ctx, name, up, progress.Strip(meta))
	if err != nil {
		return nil, err
	}
	_, schemas := r.prefixTools(name, tools)
	r.storeSchemas(name, schemas)
	return schemas, nil
}

// checkPinned decides a call to tool on upstream name under pinning. It
// returns a refusal to send back, or nil to let the call go on. Refusals
// are noted as denied, so the audit log says why.
func (r *Router) checkPinned(ctx context.Context, name string, up Upstream, tool, fullName string, meta json.RawMessage) (*jsonrpc.Message, error) {
	status := r.pins.Status(name, tool)
	if status == pinning.Unchecked {
		// No list yet (or the last check failed): check now, before
		// anything reaches the upstream.
		_, err := r.refresh(ctx, name, up, meta)
		switch {
		case err != nil && ctx.Err() != nil:
			return nil, fmt.Errorf("router: %s: %w", name, err)
		case errors.Is(err, errPinCheck):
			return r.pinCheckFailed(ctx, fullName, err), nil
		case err != nil:
			return nil, fmt.Errorf("router: %s: %w", name, err)
		}
		status = r.pins.Status(name, tool)
	}

	switch status {
	case pinning.Approved:
		return nil, nil
	case pinning.Quarantined:
		r.logger.Info("call refused: tool quarantined", "tool", fullName)
		note.Deny(ctx, pinning.QuarantinedReason)
		return errorMessage(&jsonrpc.Error{
			Code:    jsonrpc.CodeInvalidParams,
			Message: "Tool unavailable: " + fullName + " is waiting for review",
		}), nil
	case pinning.Unknown:
		return errorMessage(&jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Unknown tool: " + fullName}), nil
	default:
		// Still unchecked after a check: fail closed.
		return r.pinCheckFailed(ctx, fullName, fmt.Errorf("status %v after a check", status)), nil
	}
}

func (r *Router) pinCheckFailed(ctx context.Context, tool string, err error) *jsonrpc.Message {
	r.logger.Warn("call refused: tool could not be checked", "tool", tool, "error", err)
	note.Deny(ctx, pinning.CheckFailedReason)
	return errorMessage(&jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "Tool unavailable: could not check " + tool})
}

// callTool sends a tools/call to the upstream named by the tool's prefix,
// with the prefix removed. The upstream's answer comes back unchanged. It is
// never retried, since the tool may have side effects.
func (r *Router) callTool(ctx context.Context, params json.RawMessage) (*jsonrpc.Message, error) {
	// A map keeps every other field (arguments, _meta, requestState, ...)
	// exactly as the client sent it.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(params, &fields); err != nil {
		return errorMessage(&jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "invalid tools/call params"}), nil
	}
	var name string
	if err := json.Unmarshal(fields["name"], &name); err != nil || name == "" {
		return errorMessage(&jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "tools/call needs a tool name"}), nil
	}

	// Upstream names have no '_', so the prefix always ends at the first "__".
	prefix, tool, found := strings.Cut(name, Separator)
	up, known := r.byName[prefix]
	if !found || !known || tool == "" {
		return errorMessage(&jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Unknown tool: " + name}), nil
	}
	if r.pins != nil {
		if refusal, err := r.checkPinned(ctx, prefix, up, tool, name, fields["_meta"]); refusal != nil || err != nil {
			return refusal, err
		}
	}

	encodedTool, err := json.Marshal(tool)
	if err != nil {
		return nil, fmt.Errorf("router: encode tool name: %w", err)
	}
	fields["name"] = encodedTool
	forwarded, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("router: encode tools/call params: %w", err)
	}

	resp, err := up.Call(ctx, "tools/call", forwarded)
	if err != nil {
		return nil, fmt.Errorf("router: %s: %w", prefix, err)
	}
	return resp, nil
}

func resultMessage(v any) (*jsonrpc.Message, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("router: encode result: %w", err)
	}
	return &jsonrpc.Message{Result: data}, nil
}

func errorMessage(rpcErr *jsonrpc.Error) *jsonrpc.Message {
	return &jsonrpc.Message{Error: rpcErr}
}

// timeoutUpstream gives every call to next its own deadline. If the request
// already has an earlier one, context.WithTimeout keeps that one.
type timeoutUpstream struct {
	next    Upstream
	timeout time.Duration
}

func (t *timeoutUpstream) Call(ctx context.Context, method string, params json.RawMessage) (*jsonrpc.Message, error) {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.next.Call(ctx, method, params)
}

// breakerUpstream asks the breaker before each call and tells it how the
// call went. A refused call returns breaker.ErrOpen and never reaches next.
type breakerUpstream struct {
	next    Upstream
	breaker *breaker.Breaker
}

func (b *breakerUpstream) Call(ctx context.Context, method string, params json.RawMessage) (*jsonrpc.Message, error) {
	done, err := b.breaker.Allow()
	if err != nil {
		return nil, err
	}
	// Ignored until the call returns, so a panic below still frees a
	// half-open breaker's trial slot.
	outcome := breaker.Ignored
	defer func() { done(outcome) }()
	resp, err := b.next.Call(ctx, method, params)
	outcome = outcomeOf(ctx, err)
	return resp, err
}

// outcomeOf decides what a call says about the upstream's health. Any
// answer, even an error reply, means it is alive. Running out of time or a
// closed connection means it may not be. A client that cancelled, an error
// in the gateway's own code, or a call refused while the upstream restarts
// (it never reached a process) says nothing about the upstream.
func outcomeOf(ctx context.Context, err error) breaker.Outcome {
	switch {
	case err == nil:
		return breaker.Success
	case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, upstream.ErrDown):
		return breaker.Ignored
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, upstream.ErrClosed):
		return breaker.Failure
	default:
		return breaker.Ignored
	}
}
