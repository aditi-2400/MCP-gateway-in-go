package upstream

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/mcp"
)

// discoverParams is the gateway's own request metadata for the startup check.
var discoverParams = json.RawMessage(`{"_meta":{` +
	`"io.modelcontextprotocol/protocolVersion":"` + mcp.ProtocolVersion + `",` +
	`"io.modelcontextprotocol/clientCapabilities":{},` +
	`"io.modelcontextprotocol/clientInfo":{"name":"mcp-gateway","version":"dev"}}}`)

// Spec names an upstream and says how to start it.
type Spec struct {
	Name    string
	Command Command
}

// Member is one upstream in a Group.
type Member struct {
	Name string
	// Upstream sends calls to the member's current process, and restarts
	// the process if it exits.
	Upstream *Supervisor
}

// Group is a set of upstreams started together and stopped together. While
// it runs, each member that exits is restarted on its own, so one crashed
// server doesn't stop the others.
type Group struct {
	members []Member

	closeOnce sync.Once
	closeErr  error
}

// StartGroup starts every upstream in order and checks each one with a
// server/discover request. If any upstream fails to start or fails the check,
// the ones already started are stopped and an error naming the failed
// upstream is returned, so the gateway never starts with part of its config.
// Restarts only cover members that were running and then exited.
func StartGroup(ctx context.Context, specs []Spec, opts Options) (*Group, error) {
	if len(specs) == 0 {
		return nil, errors.New("upstream: no upstreams to start")
	}
	opts = opts.withDefaults()

	starters := make([]startFunc, len(specs))
	firsts := make([]instance, 0, len(specs))
	for i, spec := range specs {
		memberOpts := opts
		memberOpts.Logger = opts.Logger.With("upstream", spec.Name)
		starters[i] = processStarter(spec.Command, memberOpts)

		first, err := starters[i](ctx)
		if err != nil {
			if closeErr := closeAll(firsts); closeErr != nil {
				opts.Logger.Warn("stop upstreams after failed start", "error", closeErr)
			}
			return nil, fmt.Errorf("upstream %q: %w", spec.Name, err)
		}
		firsts = append(firsts, first)
	}

	g := &Group{members: make([]Member, len(specs))}
	for i, spec := range specs {
		g.members[i] = Member{Name: spec.Name, Upstream: newSupervisor(firsts[i], starters[i], supervisorOptions{
			logger:          opts.Logger.With("upstream", spec.Name),
			onExit:          hookFor(spec.Name, opts.OnExit),
			onRestart:       hookFor(spec.Name, opts.OnRestart),
			onRestartFailed: hookFor(spec.Name, opts.OnRestartFailed),
			initialDelay:    opts.restartDelay,
		})}
	}
	return g, nil
}

func hookFor(name string, hook func(string)) func() {
	if hook == nil {
		return nil
	}
	return func() { hook(name) }
}

// closeAll stops instances at the same time and joins their errors.
func closeAll(insts []instance) error {
	errs := make([]error, len(insts))
	var wg sync.WaitGroup
	for i, inst := range insts {
		wg.Go(func() { errs[i] = inst.Close() })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// checkServer makes sure a new upstream is alive and speaks our protocol
// version. Without it, a server that crashes on startup would only be
// noticed on the first client request.
func checkServer(ctx context.Context, p *Process, opts Options) error {
	ctx, cancel := context.WithTimeout(ctx, opts.StartupTimeout)
	defer cancel()

	resp, err := p.Call(ctx, "server/discover", discoverParams)
	if err != nil {
		return fmt.Errorf("startup check: server/discover: %w", err)
	}
	if resp.Error != nil {
		return fmt.Errorf("startup check: server/discover: %w", resp.Error)
	}
	var result struct {
		SupportedVersions []string `json:"supportedVersions"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		return fmt.Errorf("startup check: server/discover: decode result: %w", err)
	}
	if !slices.Contains(result.SupportedVersions, mcp.ProtocolVersion) {
		return fmt.Errorf("startup check: server supports %v, gateway needs %s", result.SupportedVersions, mcp.ProtocolVersion)
	}
	return nil
}

// Members returns the upstreams in config order.
func (g *Group) Members() []Member {
	return slices.Clone(g.members)
}

// Close stops every member at the same time, so one slow upstream does not
// delay the others. Calling Close again returns the same result.
func (g *Group) Close() error {
	g.closeOnce.Do(func() {
		errs := make([]error, len(g.members))
		var wg sync.WaitGroup
		for i, m := range g.members {
			wg.Go(func() {
				if err := m.Upstream.Close(); err != nil {
					errs[i] = fmt.Errorf("upstream %q: %w", m.Name, err)
				}
			})
		}
		wg.Wait()
		g.closeErr = errors.Join(errs...)
	})
	return g.closeErr
}
