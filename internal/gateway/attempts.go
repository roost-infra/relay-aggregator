package gateway

import (
	"context"
	"fmt"
	"math/rand"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/id"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// attemptSuccess is the outcome of a completed, billable attempt.
type attemptSuccess struct {
	UpstreamID        string
	Body              []byte
	Usage             upstream.TokenUsage
	UsagePresent      bool
	Price             pricing.Price
	Mode              pricing.Mode
	UpstreamCostMinor *int64
}

// loopResult is the aggregate outcome of the attempt loop.
type loopResult struct {
	Success        *attemptSuccess
	RouteErr       error
	LastPhase      upstream.Phase
	LastHTTPStatus int
	LastUpstreamID string
	Attempts       []usage.Attempt
}

// runAttempts executes the staged retry loop from docs/routing.md.
//
// Only a pre-connect failure may switch to another upstream. Once bytes may
// have been sent, the loop stops and the caller records reconciliation instead
// of trying again.
func (h *Handler) runAttempts(
	ctx context.Context,
	requestID string,
	req *chatCompletionRequest,
	raw []byte,
	currency, strategy string,
	snap router.Snapshot,
	initial router.Decision,
	mode pricing.Mode,
	inputEstimate, outputCap int64,
) loopResult {
	result := loopResult{}
	excluded := make([]string, 0, 4)
	maxAttempts := h.deps.Config.Routing.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	for i := 0; i < maxAttempts; i++ {
		if i > 0 {
			if !h.backoff(ctx, i) {
				result.RouteErr = context.DeadlineExceeded
				return result
			}
		}
		var decision router.Decision
		if i == 0 {
			decision = initial
		} else {
			var err error
			decision, err = h.deps.Router.Decide(ctx, snap, router.Request{
				Model:               req.Model,
				Currency:            currency,
				Strategy:            strategy,
				InputEstimateTokens: inputEstimate,
				MaxOutputTokens:     outputCap,
				Deadline:            deadlineOf(ctx),
				ExcludeUpstreams:    excluded,
			})
			if err != nil {
				result.RouteErr = err
				return result
			}
		}
		up, ok := h.deps.Catalog.Upstream(decision.UpstreamID)
		if !ok {
			result.RouteErr = fmt.Errorf("gateway: routed upstream %q is not in the catalog", decision.UpstreamID)
			return result
		}
		if i == 0 {
			h.transition(ctx, requestID, usage.RequestAttemptInProgress, "")
		}
		attemptID := id.NewAttemptID()
		started := h.now()
		out := h.deps.Upstreams.Do(ctx, upstream.AttemptRequest{
			UpstreamID: up.ID,
			Model:      req.Model,
			RequestID:  requestID,
			Body:       raw,
			Deadline:   h.attemptDeadline(ctx, up.Timeout),
		})
		finished := h.now()
		rec := h.attemptRecord(requestID, attemptID, up, req.Model, out, started, finished)
		if out.Phase == upstream.PhaseCompleted && out.UsagePresent {
			if mp, ok := up.Models[req.Model]; ok {
				costs, err := pricing.UpstreamCost(usageOf(out.Usage), priceOf(mp))
				if err == nil {
					if total, err := costs.Total(); err == nil {
						rec.UpstreamCostMinor = &total
						rec.CostStatus = usage.CostKnown
					}
				}
			}
		}
		result.Attempts = append(result.Attempts, rec)
		result.LastPhase = out.Phase
		result.LastHTTPStatus = out.HTTPStatus
		result.LastUpstreamID = up.ID
		h.recordAttempt(rec)
		h.logAttempt(rec)
		h.observeUpstream(up.ID, out)

		switch out.Phase {
		case upstream.PhasePreConnectFailed:
			excluded = append(excluded, up.ID)
			continue
		case upstream.PhaseCompleted:
			price := pricing.Price{}
			if mp, ok := up.Models[req.Model]; ok {
				price = priceOf(mp)
			}
			result.Success = &attemptSuccess{
				UpstreamID:        up.ID,
				Body:              out.Body,
				Usage:             out.Usage,
				UsagePresent:      out.UsagePresent,
				Price:             price,
				Mode:              mode,
				UpstreamCostMinor: sumKnownAttemptCosts(result.Attempts),
			}
			return result
		default:
			return result
		}
	}
	return result
}

// recordAttempt appends one attempt fact. The write happens with a context that
// ignores client cancellation: an attempt that may have executed must be
// recorded even when the downstream client disconnected.
func (h *Handler) recordAttempt(rec usage.Attempt) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.deps.Store.AppendAttempt(ctx, rec); err != nil {
		h.log(observability.LevelError, "record attempt failed", observability.Fields{
			RequestID: rec.RequestID, AttemptID: rec.AttemptID, UpstreamID: rec.UpstreamID, ErrorCode: "store_error",
		})
	}
}

func sumKnownAttemptCosts(attempts []usage.Attempt) *int64 {
	var total int64
	for _, a := range attempts {
		if a.CostStatus == usage.CostKnown && a.UpstreamCostMinor != nil {
			total += *a.UpstreamCostMinor
		}
	}
	return &total
}

func (h *Handler) attemptRecord(requestID, attemptID string, up upstream.Upstream, model string, out upstream.AttemptResult, started, finished time.Time) usage.Attempt {
	rec := usage.Attempt{
		AttemptID:        attemptID,
		RequestID:        requestID,
		UpstreamID:       up.ID,
		Model:            model,
		Phase:            usage.AttemptPhase(out.Phase),
		HTTPStatus:       out.HTTPStatus,
		InputTokens:      out.Usage.Input,
		OutputTokens:     out.Usage.Output,
		CacheReadTokens:  out.Usage.CacheRead,
		CacheWriteTokens: out.Usage.CacheWrite,
		CostStatus:       usage.CostUnknown,
		ErrorClass:       out.ErrorClass,
		ErrorCode:        out.ErrorCode,
		LatencyMS:        out.Latency.Milliseconds(),
		StartedAt:        started,
		FinishedAt:       finished,
	}
	if out.Phase == upstream.PhasePreConnectFailed {
		// No request byte was written, so no upstream cost can exist.
		rec.CostStatus = usage.CostNotApplicable
	}
	return rec
}

// backoff sleeps an exponential delay with full jitter, bounded by the
// configured maximum. It returns false when the request deadline expired first.
func (h *Handler) backoff(ctx context.Context, retry int) bool {
	base := h.deps.Config.Routing.BackoffInitial
	if base <= 0 {
		base = 20 * time.Millisecond
	}
	maxDelay := h.deps.Config.Routing.BackoffMax
	if maxDelay < base {
		maxDelay = base
	}
	delay := base
	for i := 1; i < retry && delay < maxDelay; i++ {
		delay *= 2
	}
	if delay > maxDelay {
		delay = maxDelay
	}
	if delay <= 0 {
		return true
	}
	jitter := time.Duration(rand.Int63n(int64(delay) + 1))
	timer := time.NewTimer(jitter)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (h *Handler) attemptDeadline(ctx context.Context, upstreamTimeout time.Duration) time.Time {
	now := h.now()
	deadline := now.Add(upstreamTimeout)
	if upstreamTimeout <= 0 {
		deadline = now.Add(30 * time.Second)
	}
	if parent, ok := ctx.Deadline(); ok && parent.Before(deadline) {
		return parent
	}
	return deadline
}

func deadlineOf(ctx context.Context) time.Time {
	if deadline, ok := ctx.Deadline(); ok {
		return deadline
	}
	return time.Time{}
}

// statusClass maps an attempt outcome onto the small metric label set.
func statusClass(out upstream.AttemptResult) string {
	switch out.Phase {
	case upstream.PhasePreConnectFailed:
		return "pre_connect"
	case upstream.PhaseCompleted:
		return "ok"
	case upstream.PhaseExecutionUnknown:
		return "timeout"
	case upstream.PhaseResponseStarted:
		if out.HTTPStatus >= 500 {
			return "5xx"
		}
		if out.HTTPStatus >= 400 {
			return "4xx"
		}
		return "timeout"
	default:
		return "error"
	}
}

func (h *Handler) observeUpstream(upstreamID string, out upstream.AttemptResult) {
	if m := h.metrics(); m != nil {
		m.UpstreamRequest(upstreamID, statusClass(out))
		m.UpstreamLatency(upstreamID, out.Latency.Seconds())
	}
}

func (h *Handler) logAttempt(rec usage.Attempt) {
	h.log(observability.LevelInfo, "upstream attempt", observability.Fields{
		RequestID:    rec.RequestID,
		AttemptID:    rec.AttemptID,
		UpstreamID:   rec.UpstreamID,
		Model:        rec.Model,
		Status:       string(rec.Phase),
		Phase:        string(rec.Phase),
		HTTPStatus:   rec.HTTPStatus,
		ErrorCode:    rec.ErrorCode,
		LatencyMS:    rec.LatencyMS,
		InputTokens:  rec.InputTokens,
		OutputTokens: rec.OutputTokens,
		CostStatus:   string(rec.CostStatus),
		AmountMinor:  rec.UpstreamCostMinor,
	})
}
