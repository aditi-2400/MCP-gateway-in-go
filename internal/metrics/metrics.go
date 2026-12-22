// Package metrics exposes what the gateway does as Prometheus metrics.
//
// Every label value comes from a bounded set, because Prometheus keeps a
// time series per distinct value: agent names come from the config, tool
// names only if an upstream listed them (anything else is "other"), and the
// rest are fixed words. An agent inventing tool names can't grow memory.
package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/aditi-2400/MCP-gateway-in-go/internal/audit"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/breaker"
	"github.com/aditi-2400/MCP-gateway-in-go/internal/pinning"
)

const namespace = "mcpgw"

// otherTool and noAgent stand in for label values that aren't bounded.
const (
	otherTool = "other"
	noAgent   = "none"
)

// maxConcurrentScrapes and scrapeTimeout keep a misbehaving scraper from
// using up the gateway.
const (
	maxConcurrentScrapes = 4
	scrapeTimeout        = 10 * time.Second
)

// Buckets in seconds. Tool calls range from a millisecond (a local
// lookup) to a minute (a long job), and the gateway's own overhead is
// sub-millisecond, so the low end is finer.
var (
	upstreamBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}
	gatewayBuckets  = []float64{0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}
)

// Metrics holds the gateway's metrics and their registry. It is an
// audit.Observer.
type Metrics struct {
	reg        *prometheus.Registry
	knownTool  func(string) bool
	knownAgent func(string) bool

	calls    *prometheus.CounterVec
	denials  *prometheus.CounterVec
	duration *prometheus.HistogramVec
	upstream *prometheus.HistogramVec
	refused  prometheus.Counter

	breakerOpened  *prometheus.CounterVec
	breakerRefused *prometheus.CounterVec
	quarantined    *prometheus.CounterVec
	upstreamUp     *prometheus.GaugeVec
	restarts       *prometheus.CounterVec
}

// New registers the metrics. knownTool says whether a tool name is real
// (router.KnownTool); knownAgent whether an agent name is in the config.
func New(knownTool, knownAgent func(string) bool) *Metrics {
	m := &Metrics{
		reg:        prometheus.NewRegistry(),
		knownTool:  knownTool,
		knownAgent: knownAgent,
		calls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "tool_calls_total",
			Help: "Tool calls by agent, tool, decision (allowed, denied, rate_limited), and how they ended.",
		}, []string{"agent", "tool", "decision", "status"}),
		denials: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "tool_call_denials_total",
			Help: "Refused tool calls by reason: tool (not allowed or unknown), arguments, rate_limited, or pinning (tool quarantined or not checkable).",
		}, []string{"agent", "tool", "reason"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "tool_call_duration_seconds",
			Help:    "Total time a tool call spent in the gateway, upstream included.",
			Buckets: gatewayBuckets,
		}, []string{"decision"}),
		upstream: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "upstream_latency_seconds",
			Help:    "Time forwarded tool calls spent upstream.",
			Buckets: upstreamBuckets,
		}, []string{"tool"}),
		refused: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Name: "audit_refused_total",
			Help: "Tool calls refused because the audit log had no room. Any increase needs a look.",
		}),
		breakerOpened: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "upstream_breaker_opened_total",
			Help: "Times an upstream's circuit breaker opened, including after a failed trial call.",
		}, []string{"upstream"}),
		breakerRefused: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "upstream_breaker_refused_total",
			Help: "Calls an upstream's circuit breaker refused without contacting the upstream.",
		}, []string{"upstream"}),
		quarantined: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "tool_quarantined_total",
			Help: "Tool versions quarantined, by upstream and reason (changed since approval, or new and not approved yet). Any increase needs a review.",
		}, []string{"upstream", "reason"}),
		upstreamUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: namespace, Name: "upstream_up",
			Help: "1 while an upstream's process is running and taking calls, 0 while it is being restarted.",
		}, []string{"upstream"}),
		restarts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace, Name: "upstream_restarts_total",
			Help: "Attempts to restart an upstream that exited, by result (ok, or failed to start or pass its check).",
		}, []string{"upstream", "result"}),
	}
	m.reg.MustRegister(m.calls, m.denials, m.duration, m.upstream, m.refused, m.breakerOpened, m.breakerRefused, m.quarantined,
		m.upstreamUp, m.restarts,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// WatchAuditQueue reports how full the audit queue is at each scrape.
func (m *Metrics) WatchAuditQueue(used, capacity func() int) {
	m.reg.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: namespace, Name: "audit_queue_slots_used",
			Help: "Audit queue slots taken: tool calls in flight plus entries not yet written.",
		}, func() float64 { return float64(used()) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Namespace: namespace, Name: "audit_queue_slots",
			Help: "Audit queue size (-audit-queue).",
		}, func() float64 { return float64(capacity()) }),
	)
}

// WatchBreakers reports each upstream's circuit breaker: its state, read
// at each scrape, and its counters, which start at 0 so every upstream
// shows up before anything happens. Upstream names come from the config,
// so the labels stay bounded.
func (m *Metrics) WatchBreakers(breakers map[string]*breaker.Breaker) {
	for name := range breakers {
		m.breakerOpened.WithLabelValues(name)
		m.breakerRefused.WithLabelValues(name)
	}
	m.reg.MustRegister(&breakerCollector{
		desc: prometheus.NewDesc(prometheus.BuildFQName(namespace, "", "upstream_breaker_state"),
			"Circuit breaker state per upstream: 1 for the current state (closed, open, half_open), 0 for the others.",
			[]string{"upstream", "state"}, nil),
		breakers: breakers,
	})
}

// BreakerOpened counts one upstream's breaker opening.
func (m *Metrics) BreakerOpened(upstream string) {
	m.breakerOpened.WithLabelValues(upstream).Inc()
}

// BreakerRefused counts one call an upstream's breaker refused.
func (m *Metrics) BreakerRefused(upstream string) {
	m.breakerRefused.WithLabelValues(upstream).Inc()
}

// WatchPinning starts the quarantine counter at 0 for every upstream and
// reason, so alerts can rely on the series existing. Upstream names come
// from the config, so the labels stay bounded.
func (m *Metrics) WatchPinning(upstreams []string) {
	for _, name := range upstreams {
		for _, reason := range []pinning.Reason{pinning.ReasonChanged, pinning.ReasonNew} {
			m.quarantined.WithLabelValues(name, string(reason))
		}
	}
}

// WatchUpstreams marks every upstream as up and starts its restart counters
// at 0. Call it once the upstreams have started. Upstream names come from
// the config, so the labels stay bounded.
func (m *Metrics) WatchUpstreams(upstreams []string) {
	for _, name := range upstreams {
		m.upstreamUp.WithLabelValues(name).Set(1)
		m.restarts.WithLabelValues(name, "ok")
		m.restarts.WithLabelValues(name, "failed")
	}
}

// UpstreamExited marks an upstream as down.
func (m *Metrics) UpstreamExited(upstream string) {
	m.upstreamUp.WithLabelValues(upstream).Set(0)
}

// UpstreamRestarted marks an upstream as up again and counts the restart.
func (m *Metrics) UpstreamRestarted(upstream string) {
	m.restarts.WithLabelValues(upstream, "ok").Inc()
	m.upstreamUp.WithLabelValues(upstream).Set(1)
}

// UpstreamRestartFailed counts one failed restart attempt.
func (m *Metrics) UpstreamRestartFailed(upstream string) {
	m.restarts.WithLabelValues(upstream, "failed").Inc()
}

// ToolQuarantined counts one newly quarantined tool version.
func (m *Metrics) ToolQuarantined(upstream string, reason pinning.Reason) {
	m.quarantined.WithLabelValues(upstream, string(reason)).Inc()
}

// breakerCollector reads every breaker's state when Prometheus scrapes, so
// an open breaker whose time is up shows as half open even before the next
// call arrives.
type breakerCollector struct {
	desc     *prometheus.Desc
	breakers map[string]*breaker.Breaker
}

func (c *breakerCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.desc }

func (c *breakerCollector) Collect(ch chan<- prometheus.Metric) {
	for name, b := range c.breakers {
		current := b.State()
		for _, s := range []breaker.State{breaker.Closed, breaker.Open, breaker.HalfOpen} {
			v := 0.0
			if s == current {
				v = 1
			}
			ch <- prometheus.MustNewConstMetric(c.desc, prometheus.GaugeValue, v, name, s.String())
		}
	}
}

// CallDone counts one finished tool call.
func (m *Metrics) CallDone(e audit.Entry, total time.Duration) {
	agent, tool := m.agentLabel(e.Agent), m.toolLabel(e.Tool)
	m.calls.WithLabelValues(agent, tool, string(e.Decision), string(e.Status)).Inc()
	m.duration.WithLabelValues(string(e.Decision)).Observe(total.Seconds())
	if reason := denialReason(e); reason != "" {
		m.denials.WithLabelValues(agent, tool, reason).Inc()
	}
	if e.Latency > 0 {
		m.upstream.WithLabelValues(tool).Observe(e.Latency.Seconds())
	}
}

// CallRefused counts a call the audit log had no room for.
func (m *Metrics) CallRefused() {
	m.refused.Inc()
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{
		MaxRequestsInFlight: maxConcurrentScrapes,
		Timeout:             scrapeTimeout,
	})
}

func (m *Metrics) toolLabel(tool string) string {
	if m.knownTool(tool) {
		return tool
	}
	return otherTool
}

func (m *Metrics) agentLabel(agent string) string {
	if m.knownAgent(agent) {
		return agent
	}
	return noAgent
}

// denialReason sorts refusals into a few kinds. The policy answers a tool
// it won't allow with a JSON-RPC error and bad arguments with an isError
// result, so the status tells the two apart.
func denialReason(e audit.Entry) string {
	switch {
	case e.Decision == audit.RateLimited:
		return "rate_limited"
	case e.Decision != audit.Denied:
		return ""
	case e.Reason == pinning.QuarantinedReason, e.Reason == pinning.CheckFailedReason:
		return "pinning"
	case e.Status == audit.StatusToolError:
		return "arguments"
	default:
		return "tool"
	}
}
