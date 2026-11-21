package gateway

import (
	"context"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// HealthChecker runs the optional active probes. Probes are disabled by
// default because a probe may be charged by the upstream.
type HealthChecker struct {
	cfg     *config.Config
	catalog upstream.Catalog
	tracker upstream.HealthTracker
	client  upstream.Client
	store   usage.Store
	logger  observability.Logger
	metrics observability.Metrics
	clock   clock.Clock
}

// NewHealthChecker builds a probe loop.
func NewHealthChecker(
	cfg *config.Config,
	catalog upstream.Catalog,
	tracker upstream.HealthTracker,
	client upstream.Client,
	store usage.Store,
	logger observability.Logger,
	metrics observability.Metrics,
	clk clock.Clock,
) *HealthChecker {
	if clk == nil {
		clk = clock.Real{}
	}
	return &HealthChecker{
		cfg:     cfg,
		catalog: catalog,
		tracker: tracker,
		client:  client,
		store:   store,
		logger:  logger,
		metrics: metrics,
		clock:   clk,
	}
}

// Run probes each enabled upstream until ctx is done.
func (h *HealthChecker) Run(ctx context.Context) {
	catalog := h.catalog.Snapshot()
	for _, up := range catalog.Upstreams {
		settings, ok := h.probeSettings(up.ID)
		if !ok || !settings.Enabled {
			continue
		}
		interval := settings.Interval
		if interval <= 0 {
			interval = 15 * time.Second
		}
		go h.probeLoop(ctx, up.ID, interval)
	}
}

func (h *HealthChecker) probeSettings(upstreamID string) (config.HealthCheckConfig, bool) {
	up, ok := h.cfg.UpstreamByID(upstreamID)
	if !ok {
		return config.HealthCheckConfig{}, false
	}
	return up.HealthCheck, true
}

func (h *HealthChecker) probeLoop(ctx context.Context, upstreamID string, interval time.Duration) {
	// Probe once at startup so the first user requests see a health sample.
	h.probe(ctx, upstreamID)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.probe(ctx, upstreamID)
		}
	}
}

func (h *HealthChecker) log(level observability.Level, msg string, fields observability.Fields) {
	if h.logger == nil {
		return
	}
	h.logger.Log(context.Background(), level, msg, fields)
}

func (h *HealthChecker) probe(ctx context.Context, upstreamID string) {
	settings, ok := h.probeSettings(upstreamID)
	if !ok {
		return
	}
	timeout := settings.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	result := h.client.Probe(probeCtx, upstream.ProbeRequest{
		UpstreamID: upstreamID,
		Deadline:   h.clock.Now().Add(timeout),
	})
	if result.OK {
		h.tracker.RecordSuccess(upstreamID, result.Latency)
	} else {
		h.tracker.RecordFailure(upstreamID)
	}
	if h.metrics != nil {
		status := "error"
		if result.OK {
			status = "ok"
		}
		h.metrics.UpstreamRequest(upstreamID, "probe_"+status)
		if result.Latency > 0 {
			h.metrics.UpstreamLatency(upstreamID, result.Latency.Seconds())
		}
	}
	costStatus := "not_applicable"
	amount := int64(0)
	if settings.MayIncurCost {
		// A probe that may be charged has an unknown cost; it must enter
		// reconciliation rather than being recorded as zero.
		costStatus = "unknown"
		if h.store != nil {
			_ = h.store.AddReconciliation(ctx, usage.ReconciliationItem{
				Kind:   usage.ReconcileProbeCost,
				Detail: "health probe may incur upstream cost; cost unknown",
			})
		}
	}
	h.log(observability.LevelDebug, "health probe", observability.Fields{
		UpstreamID: upstreamID,
		Status:     "probe",
		Phase:      "probe",
		HTTPStatus: result.HTTPStatus,
		LatencyMS:  result.Latency.Milliseconds(),
		CostStatus: costStatus,
		AmountMinor: func() *int64 {
			if settings.MayIncurCost {
				return nil
			}
			return &amount
		}(),
	})
}
