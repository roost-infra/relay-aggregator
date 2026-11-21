package observability

import (
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Metric names and label values are taken from docs/observability.md. Neither
// is configurable: a fixed family and small label sets keep cardinality
// bounded. request_id, attempt_id and subject_ref never appear as labels.
const (
	metricRouteDecisions         = "relay_route_decisions_total"
	metricUpstreamRequests       = "relay_upstream_requests_total"
	metricUpstreamLatencySeconds = "relay_upstream_latency_seconds"
	metricBillingOutboxPending   = "relay_billing_outbox_pending"
	metricReconciliationPending  = "relay_reconciliation_pending"
	metricPlatformCalls          = "relay_platform_calls_total"

	// labelOther is the catch-all series for values outside the small closed
	// sets (or values that do not look like safe label values).
	labelOther = "other"

	// maxLabelValueLength bounds the length of sanitized label values.
	maxLabelValueLength = 64

	contentTypePrometheus = "text/plain; version=0.0.4; charset=utf-8"
)

// latencyBuckets is the fixed histogram bucket set, in seconds. Changing it
// changes the exposition format, so it is a compile-time constant.
var latencyBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// NewRegistry returns an empty metrics registry. It is safe for concurrent use
// by multiple goroutines.
func NewRegistry() Registry {
	return &registry{
		routeDecisions:   make(map[routeDecisionKey]uint64),
		upstreamRequests: make(map[upstreamRequestKey]uint64),
		upstreamLatency:  make(map[string]*latencyHistogram),
		platformCalls:    make(map[platformCallKey]uint64),
	}
}

// NewNopMetrics returns metrics that discard every observation.
func NewNopMetrics() Metrics { return nopMetrics{} }

type nopMetrics struct{}

func (nopMetrics) RouteDecision(string, string)    {}
func (nopMetrics) UpstreamRequest(string, string)  {}
func (nopMetrics) UpstreamLatency(string, float64) {}
func (nopMetrics) OutboxPending(int64)             {}
func (nopMetrics) ReconciliationPending(int64)     {}
func (nopMetrics) PlatformCall(string, string)     {}

var _ Registry = (*registry)(nil)

type routeDecisionKey struct {
	strategy string
	result   string
}

type upstreamRequestKey struct {
	upstreamID  string
	statusClass string
}

type platformCallKey struct {
	op     string
	result string
}

type latencyHistogram struct {
	counts []uint64
	sum    float64
	count  uint64
}

func newLatencyHistogram() *latencyHistogram {
	return &latencyHistogram{counts: make([]uint64, len(latencyBuckets))}
}

func (h *latencyHistogram) observe(seconds float64) {
	cumulativeIndex := -1
	for i, bound := range latencyBuckets {
		if seconds <= bound {
			cumulativeIndex = i
			break
		}
	}
	if cumulativeIndex >= 0 {
		h.counts[cumulativeIndex]++
	}
	h.sum += seconds
	h.count++
}

type registry struct {
	mu sync.RWMutex

	routeDecisions   map[routeDecisionKey]uint64
	upstreamRequests map[upstreamRequestKey]uint64
	upstreamLatency  map[string]*latencyHistogram
	platformCalls    map[platformCallKey]uint64

	outboxPending         int64
	reconciliationPending int64
}

func (r *registry) RouteDecision(strategy, result string) {
	key := routeDecisionKey{strategy: routeStrategyLabel(strategy), result: routeResultLabel(result)}
	r.mu.Lock()
	r.routeDecisions[key]++
	r.mu.Unlock()
}

func (r *registry) UpstreamRequest(upstreamID, statusClass string) {
	key := upstreamRequestKey{
		upstreamID:  labelValue(upstreamID),
		statusClass: statusClassLabel(statusClass),
	}
	r.mu.Lock()
	r.upstreamRequests[key]++
	r.mu.Unlock()
}

func (r *registry) UpstreamLatency(upstreamID string, seconds float64) {
	// Negative, NaN and infinite observations would produce an invalid
	// exposition; drop them instead of writing nonsense.
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
		return
	}
	id := labelValue(upstreamID)
	r.mu.Lock()
	histogram := r.upstreamLatency[id]
	if histogram == nil {
		histogram = newLatencyHistogram()
		r.upstreamLatency[id] = histogram
	}
	histogram.observe(seconds)
	r.mu.Unlock()
}

func (r *registry) OutboxPending(n int64) {
	r.mu.Lock()
	r.outboxPending = n
	r.mu.Unlock()
}

func (r *registry) ReconciliationPending(n int64) {
	r.mu.Lock()
	r.reconciliationPending = n
	r.mu.Unlock()
}

func (r *registry) PlatformCall(op, result string) {
	key := platformCallKey{op: platformOpLabel(op), result: labelValue(result)}
	r.mu.Lock()
	r.platformCalls[key]++
	r.mu.Unlock()
}

// Handler returns the Prometheus text exposition handler.
func (r *registry) Handler() http.Handler {
	return http.HandlerFunc(r.serveHTTP)
}

func (r *registry) serveHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body := r.render()
	w.Header().Set("Content-Type", contentTypePrometheus)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if req.Method == http.MethodHead {
		return
	}
	_, _ = io.WriteString(w, body)
}

func (r *registry) render() string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var b strings.Builder
	renderRouteDecisions(&b, r.routeDecisions)
	renderUpstreamRequests(&b, r.upstreamRequests)
	renderUpstreamLatency(&b, r.upstreamLatency)
	renderGauge(&b, metricBillingOutboxPending,
		"Unacknowledged billing outbox entries waiting for the platform.", r.outboxPending)
	renderGauge(&b, metricReconciliationPending,
		"Requests whose cost is unknown and waiting for reconciliation.", r.reconciliationPending)
	renderPlatformCalls(&b, r.platformCalls)
	return b.String()
}

func writeFamilyHeader(b *strings.Builder, name, help, kind string) {
	b.WriteString("# HELP ")
	b.WriteString(name)
	b.WriteString(" ")
	b.WriteString(help)
	b.WriteString("\n# TYPE ")
	b.WriteString(name)
	b.WriteString(" ")
	b.WriteString(kind)
	b.WriteString("\n")
}

func writeSample(b *strings.Builder, name, labels, value string) {
	b.WriteString(name)
	b.WriteString(labels)
	b.WriteString(" ")
	b.WriteString(value)
	b.WriteString("\n")
}

func renderRouteDecisions(b *strings.Builder, values map[routeDecisionKey]uint64) {
	writeFamilyHeader(b, metricRouteDecisions,
		"Downstream routing decisions by strategy and result.", "counter")
	keys := make([]routeDecisionKey, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].strategy != keys[j].strategy {
			return keys[i].strategy < keys[j].strategy
		}
		return keys[i].result < keys[j].result
	})
	for _, key := range keys {
		labels := `{strategy="` + escapeLabel(key.strategy) + `",result="` + escapeLabel(key.result) + `"}`
		writeSample(b, metricRouteDecisions, labels, strconv.FormatUint(values[key], 10))
	}
}

func renderUpstreamRequests(b *strings.Builder, values map[upstreamRequestKey]uint64) {
	writeFamilyHeader(b, metricUpstreamRequests,
		"Upstream requests by upstream and status class.", "counter")
	keys := make([]upstreamRequestKey, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].upstreamID != keys[j].upstreamID {
			return keys[i].upstreamID < keys[j].upstreamID
		}
		return keys[i].statusClass < keys[j].statusClass
	})
	for _, key := range keys {
		labels := `{upstream_id="` + escapeLabel(key.upstreamID) + `",status_class="` + escapeLabel(key.statusClass) + `"}`
		writeSample(b, metricUpstreamRequests, labels, strconv.FormatUint(values[key], 10))
	}
}

func renderUpstreamLatency(b *strings.Builder, histograms map[string]*latencyHistogram) {
	writeFamilyHeader(b, metricUpstreamLatencySeconds,
		"Upstream request latency in seconds.", "histogram")
	ids := make([]string, 0, len(histograms))
	for id := range histograms {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		histogram := histograms[id]
		label := escapeLabel(id)
		var cumulative uint64
		for i, bound := range latencyBuckets {
			cumulative += histogram.counts[i]
			labels := `{upstream_id="` + label + `",le="` + formatFloat(bound) + `"}`
			writeSample(b, metricUpstreamLatencySeconds+"_bucket", labels, strconv.FormatUint(cumulative, 10))
		}
		infLabels := `{upstream_id="` + label + `",le="+Inf"}`
		writeSample(b, metricUpstreamLatencySeconds+"_bucket", infLabels, strconv.FormatUint(histogram.count, 10))
		sumLabels := `{upstream_id="` + label + `"}`
		writeSample(b, metricUpstreamLatencySeconds+"_sum", sumLabels, formatFloat(histogram.sum))
		writeSample(b, metricUpstreamLatencySeconds+"_count", sumLabels, strconv.FormatUint(histogram.count, 10))
	}
}

func renderGauge(b *strings.Builder, name, help string, value int64) {
	writeFamilyHeader(b, name, help, "gauge")
	writeSample(b, name, "", strconv.FormatInt(value, 10))
}

func renderPlatformCalls(b *strings.Builder, values map[platformCallKey]uint64) {
	writeFamilyHeader(b, metricPlatformCalls,
		"Platform calls by operation and result.", "counter")
	keys := make([]platformCallKey, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].op != keys[j].op {
			return keys[i].op < keys[j].op
		}
		return keys[i].result < keys[j].result
	})
	for _, key := range keys {
		labels := `{op="` + escapeLabel(key.op) + `",result="` + escapeLabel(key.result) + `"}`
		writeSample(b, metricPlatformCalls, labels, strconv.FormatUint(values[key], 10))
	}
}

// routeStrategyLabel keeps the documented strategy set only.
func routeStrategyLabel(strategy string) string {
	switch strategy {
	case "cheapest", "priority", "latency-aware":
		return strategy
	default:
		return labelOther
	}
}

// routeResultLabel keeps code-controlled decision reasons and downstream
// error codes (small, bounded enums produced by the router and gateway) but
// sanitizes them: a value outside the safe label alphabet collapses to
// "other". Raw user input never reaches this method.
func routeResultLabel(result string) string {
	return labelValue(result)
}

// statusClassLabel keeps the documented status-class set plus the small sets
// produced by the implementation (error/redirect/probe_*). Raw HTTP statuses
// and error bodies must not become label values.
func statusClassLabel(statusClass string) string {
	switch statusClass {
	case "ok", "2xx", "3xx", "4xx", "5xx", "timeout", "pre_connect",
		"error", "redirect", "probe_ok", "probe_error":
		return statusClass
	default:
		return labelOther
	}
}

// platformOpLabel recognizes the operations from the integration contract;
// anything else is still bounded by labelValue.
func platformOpLabel(op string) string {
	switch op {
	case "introspect", "reserve", "settle", "release", "query", "operation", "adjust":
		return op
	default:
		return labelValue(op)
	}
}

// labelValue keeps a label value only when it is short and uses a conservative
// character set. Everything else collapses to "other", so user- or
// error-derived strings cannot create unbounded series.
func labelValue(value string) string {
	if value == "" || len(value) > maxLabelValueLength {
		return labelOther
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		switch {
		case c >= 'a' && c <= 'z':
		case c >= 'A' && c <= 'Z':
		case c >= '0' && c <= '9':
		case c == '-', c == '_', c == '.':
		default:
			return labelOther
		}
	}
	return value
}

// escapeLabel escapes a label value for the Prometheus text format. Values
// reaching this point are already restricted, but escaping keeps the output
// valid if that ever changes.
func escapeLabel(value string) string {
	if !strings.ContainsAny(value, "\\\"\n") {
		return value
	}
	var b strings.Builder
	for _, r := range value {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func formatFloat(value float64) string {
	return strconv.FormatFloat(value, 'g', -1, 64)
}
