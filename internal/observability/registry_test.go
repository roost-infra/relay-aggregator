package observability

import (
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func scrape(t *testing.T, handler http.Handler) (int, http.Header, string) {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return recorder.Code, recorder.Result().Header, recorder.Body.String()
}

func assertExpositionSyntax(t *testing.T, body string) {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		switch {
		case line == "":
		case strings.HasPrefix(line, "# HELP "):
		case strings.HasPrefix(line, "# TYPE "):
		default:
			if strings.HasPrefix(line, "#") {
				t.Errorf("unexpected comment line %q", line)
				continue
			}
			name, _, found := strings.Cut(line, " ")
			if !found || name == "" {
				t.Errorf("sample line %q has no value", line)
			}
		}
	}
}

func TestRegistryExposition(t *testing.T) {
	reg := NewRegistry()
	reg.RouteDecision("cheapest", "selected")
	reg.RouteDecision("cheapest", "selected")
	reg.RouteDecision("priority", "no_eligible_upstream")
	reg.UpstreamRequest("upstream-a", "ok")
	reg.UpstreamRequest("upstream-a", "5xx")
	reg.UpstreamLatency("upstream-a", 0.02)
	reg.OutboxPending(3)
	reg.ReconciliationPending(1)
	reg.PlatformCall("reserve", "ok")

	code, header, body := scrape(t, reg.Handler())
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if got := header.Get("Content-Type"); got != contentTypePrometheus {
		t.Errorf("Content-Type = %q, want %q", got, contentTypePrometheus)
	}
	assertExpositionSyntax(t, body)

	wantLines := []string{
		"# TYPE relay_route_decisions_total counter",
		`relay_route_decisions_total{strategy="cheapest",result="selected"} 2`,
		`relay_route_decisions_total{strategy="priority",result="no_eligible_upstream"} 1`,
		"# TYPE relay_upstream_requests_total counter",
		`relay_upstream_requests_total{upstream_id="upstream-a",status_class="ok"} 1`,
		`relay_upstream_requests_total{upstream_id="upstream-a",status_class="5xx"} 1`,
		"# TYPE relay_upstream_latency_seconds histogram",
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="0.005"} 0`,
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="0.01"} 0`,
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="0.025"} 1`,
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="0.05"} 1`,
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="+Inf"} 1`,
		`relay_upstream_latency_seconds_sum{upstream_id="upstream-a"} 0.02`,
		`relay_upstream_latency_seconds_count{upstream_id="upstream-a"} 1`,
		"# TYPE relay_billing_outbox_pending gauge",
		"relay_billing_outbox_pending 3",
		"# TYPE relay_reconciliation_pending gauge",
		"relay_reconciliation_pending 1",
		"# TYPE relay_platform_calls_total counter",
		`relay_platform_calls_total{op="reserve",result="ok"} 1`,
	}
	for _, want := range wantLines {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("exposition does not contain line %q\nbody:\n%s", want, body)
		}
	}
	if !strings.Contains(body, "# HELP relay_route_decisions_total ") {
		t.Errorf("exposition missing HELP line for route decisions:\n%s", body)
	}
}

func TestRegistryHistogramBuckets(t *testing.T) {
	reg := NewRegistry()
	reg.UpstreamLatency("upstream-a", 0.001)
	reg.UpstreamLatency("upstream-a", 0.03)
	reg.UpstreamLatency("upstream-a", 12.0)

	_, _, body := scrape(t, reg.Handler())
	assertExpositionSyntax(t, body)

	wantLines := []string{
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="0.005"} 1`,
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="0.01"} 1`,
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="0.025"} 1`,
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="0.05"} 2`,
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="10"} 2`,
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="+Inf"} 3`,
		`relay_upstream_latency_seconds_sum{upstream_id="upstream-a"} 12.031`,
		`relay_upstream_latency_seconds_count{upstream_id="upstream-a"} 3`,
	}
	for _, want := range wantLines {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("exposition does not contain line %q\nbody:\n%s", want, body)
		}
	}
}

func TestRegistryDropsInvalidLatency(t *testing.T) {
	reg := NewRegistry()
	reg.UpstreamLatency("upstream-a", math.NaN())
	reg.UpstreamLatency("upstream-a", math.Inf(1))
	reg.UpstreamLatency("upstream-a", -1)
	_, _, body := scrape(t, reg.Handler())
	if strings.Contains(body, "relay_upstream_latency_seconds_bucket") {
		t.Errorf("invalid latency observations produced histogram series:\n%s", body)
	}
	assertExpositionSyntax(t, body)
}

func TestRegistryLabelCardinality(t *testing.T) {
	reg := NewRegistry()
	// Values that look like user data, forbidden labels or free-form errors
	// must not become label values.
	canary := "subject_ref=abc request_id=xyz attempt_id=1"
	reg.UpstreamRequest(canary, "418-teapot")
	reg.RouteDecision("super-fast", "invented result")
	reg.PlatformCall("exfiltrate secret", "leaked request_id=xyz")
	reg.UpstreamLatency("evil id", 0.01)
	// Allowed values are preserved, including implemented-only status classes
	// and gateway error codes.
	reg.RouteDecision("cheapest", "selected")
	reg.RouteDecision("cheapest", "stream_not_supported")
	reg.UpstreamRequest("upstream-1.2_x", "4xx")
	reg.UpstreamRequest("upstream-1.2_x", "probe_ok")
	reg.UpstreamRequest("upstream-b", "redirect")
	reg.PlatformCall("reserve", "ok")

	_, _, body := scrape(t, reg.Handler())
	assertExpositionSyntax(t, body)

	for _, forbidden := range []string{canary, "418-teapot", "super-fast", "invented result", "exfiltrate", "leaked", "evil id"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("label value %q leaked into exposition:\n%s", forbidden, body)
		}
	}
	for _, forbiddenLabel := range []string{"subject_ref", "request_id", "attempt_id"} {
		if strings.Contains(body, forbiddenLabel) {
			t.Errorf("forbidden label %q appears in exposition:\n%s", forbiddenLabel, body)
		}
	}
	wantLines := []string{
		`relay_route_decisions_total{strategy="other",result="other"} 1`,
		`relay_route_decisions_total{strategy="cheapest",result="selected"} 1`,
		`relay_route_decisions_total{strategy="cheapest",result="stream_not_supported"} 1`,
		`relay_upstream_requests_total{upstream_id="other",status_class="other"} 1`,
		`relay_upstream_requests_total{upstream_id="upstream-1.2_x",status_class="4xx"} 1`,
		`relay_upstream_requests_total{upstream_id="upstream-1.2_x",status_class="probe_ok"} 1`,
		`relay_upstream_requests_total{upstream_id="upstream-b",status_class="redirect"} 1`,
		`relay_platform_calls_total{op="other",result="other"} 1`,
		`relay_platform_calls_total{op="reserve",result="ok"} 1`,
		`relay_upstream_latency_seconds_count{upstream_id="other"} 1`,
	}
	for _, want := range wantLines {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("exposition does not contain line %q\nbody:\n%s", want, body)
		}
	}
}

func TestRegistryGaugesAreSet(t *testing.T) {
	reg := NewRegistry()
	reg.OutboxPending(5)
	reg.ReconciliationPending(7)
	reg.OutboxPending(0)

	_, _, body := scrape(t, reg.Handler())
	if !strings.Contains(body, "relay_billing_outbox_pending 0\n") {
		t.Errorf("outbox gauge not updated:\n%s", body)
	}
	if !strings.Contains(body, "relay_reconciliation_pending 7\n") {
		t.Errorf("reconciliation gauge not set:\n%s", body)
	}
	assertExpositionSyntax(t, body)
}

func TestRegistryEmpty(t *testing.T) {
	reg := NewRegistry()
	code, _, body := scrape(t, reg.Handler())
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	assertExpositionSyntax(t, body)
	for _, family := range []string{
		metricRouteDecisions, metricUpstreamRequests, metricUpstreamLatencySeconds,
		metricBillingOutboxPending, metricReconciliationPending, metricPlatformCalls,
	} {
		if !strings.Contains(body, "# TYPE "+family+" ") {
			t.Errorf("exposition missing TYPE line for %q:\n%s", family, body)
		}
	}
	if strings.Contains(body, metricRouteDecisions+"{") {
		t.Error("empty registry emitted route decision samples")
	}
	if !strings.Contains(body, "relay_billing_outbox_pending 0\n") {
		t.Error("empty registry should expose the outbox gauge as 0")
	}
}

func TestRegistryMethodNotAllowed(t *testing.T) {
	reg := NewRegistry()
	recorder := httptest.NewRecorder()
	reg.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", recorder.Code)
	}
	if got := recorder.Header().Get("Allow"); got != http.MethodGet {
		t.Errorf("Allow = %q, want GET", got)
	}
}

func TestRegistryHeadRequest(t *testing.T) {
	reg := NewRegistry()
	recorder := httptest.NewRecorder()
	reg.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodHead, "/metrics", nil))
	if recorder.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", recorder.Code)
	}
	if recorder.Body.Len() != 0 {
		t.Errorf("HEAD body length = %d, want 0", recorder.Body.Len())
	}
}

func TestNopMetrics(t *testing.T) {
	metrics := NewNopMetrics()
	if metrics == nil {
		t.Fatal("NewNopMetrics() = nil")
	}
	metrics.RouteDecision("cheapest", "selected")
	metrics.UpstreamRequest("upstream-a", "ok")
	metrics.UpstreamLatency("upstream-a", 0.02)
	metrics.OutboxPending(1)
	metrics.ReconciliationPending(2)
	metrics.PlatformCall("reserve", "ok")
}

func TestRegistryConcurrentAccess(t *testing.T) {
	reg := NewRegistry()
	const goroutines = 16
	const iterations = 100

	var writers sync.WaitGroup
	writers.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func(id int) {
			defer writers.Done()
			for j := 0; j < iterations; j++ {
				reg.RouteDecision("cheapest", "selected")
				reg.UpstreamRequest("upstream-a", "ok")
				reg.UpstreamLatency("upstream-a", 0.01)
				reg.PlatformCall("reserve", "ok")
				reg.OutboxPending(int64(j))
				reg.ReconciliationPending(int64(id))
			}
		}(i)
	}

	var readers sync.WaitGroup
	readers.Add(1)
	go func() {
		defer readers.Done()
		for i := 0; i < 50; i++ {
			code, _, body := scrape(t, reg.Handler())
			if code != http.StatusOK || body == "" {
				t.Errorf("concurrent scrape returned status %d and %d bytes", code, len(body))
			}
		}
	}()

	writers.Wait()
	readers.Wait()

	want := goroutines * iterations
	_, _, body := scrape(t, reg.Handler())
	assertExpositionSyntax(t, body)
	wantLines := []string{
		`relay_route_decisions_total{strategy="cheapest",result="selected"} ` + strconv.Itoa(want),
		`relay_upstream_requests_total{upstream_id="upstream-a",status_class="ok"} ` + strconv.Itoa(want),
		`relay_upstream_latency_seconds_bucket{upstream_id="upstream-a",le="0.01"} ` + strconv.Itoa(want),
		`relay_upstream_latency_seconds_count{upstream_id="upstream-a"} ` + strconv.Itoa(want),
		`relay_platform_calls_total{op="reserve",result="ok"} ` + strconv.Itoa(want),
	}
	for _, wantLine := range wantLines {
		if !strings.Contains(body, wantLine+"\n") {
			t.Errorf("exposition does not contain line %q\nbody:\n%s", wantLine, body)
		}
	}
}
