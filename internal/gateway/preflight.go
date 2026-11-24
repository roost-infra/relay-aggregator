package gateway

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/id"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	"github.com/JingxuanC/relay-aggregator/internal/summary"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// preflightRun is the gateway's audit of the preflight summary calls it made
// before the main request. The calls are real upstream spend: every attempt is
// recorded on the usage ledger, and a known total is folded into the main
// settlement's upstream cost so margin accounting never hides it. An unknown
// cost poisons the aggregate to "unknown" (nil), which is the honest signal for
// margin_incomplete.
//
// Calls sent to the optional external summary provider are tracked separately
// (externalCalls/externalCost) so operator logs can show that component without
// reading the attempt rows. The accounting is identical: it is cost only, never
// a user charge.
type preflightRun struct {
	attempts    []usage.Attempt
	calls       int
	rounds      int
	saved       int64
	adoptedCost int64
	cost        int64
	costKnown   bool
	costLost    bool

	// External summary provider accounting (a known-cost component of the
	// request's upstream cost; accounting only, never billed to the user).
	externalConfigured bool
	externalCalls      int
	externalCost       int64
	externalCostKnown  bool
	externalCostLost   bool
}

// costTotal returns the aggregate known cost, or nil when any sent preflight
// call left its cost unknown.
func (r preflightRun) costTotal() *int64 {
	if r.calls == 0 || r.costLost || !r.costKnown {
		return nil
	}
	total := r.cost
	return &total
}

// externalCostTotal returns the known external-provider cost component, or nil
// when no external call was priced or one of them is unknown.
func (r preflightRun) externalCostTotal() *int64 {
	if r.externalCalls == 0 || r.externalCostLost || !r.externalCostKnown {
		return nil
	}
	total := r.externalCost
	return &total
}

// preflightProviderLabel is the content-free provider label recorded on the
// preflight summary log.
func preflightProviderLabel(run preflightRun) string {
	switch {
	case !run.externalConfigured:
		return "main"
	case run.externalCalls == 0:
		return "main"
	case run.calls > run.externalCalls:
		return "external+main"
	default:
		return "external"
	}
}

// applyPreflightCompression runs the proactive pre-forward compression loop for
// one prepared request. It is fail-open by construction: any error, empty
// summary or upstream failure stops the loop and leaves prepared.Body at its
// best-effort (raw or partially folded) value. It never returns an error to the
// client path.
func (h *Handler) applyPreflightCompression(
	ctx context.Context,
	requestID string,
	req *relayRequest,
	prepared *engine.Prepared,
	route router.Decision,
	forwardHeaders http.Header,
) preflightRun {
	var run preflightRun
	compression := h.deps.ContextCompression
	if compression == nil || prepared == nil || prepared.Shadow {
		return run
	}
	policy := compression.PreflightConfig()
	if !policy.Enabled {
		return run
	}
	run.externalConfigured = policy.SummaryProvider.Enabled
	up, ok := h.deps.Catalog.Upstream(route.UpstreamID)
	if !ok {
		h.logPreflight(requestID, req.model, "preflight_skip", engine.PreflightReasonSummarizeFail, &run, "unknown_upstream")
		return run
	}
	maxRounds := policy.MaxRounds
	if maxRounds < 1 {
		maxRounds = 1
	}
	// Latency budget (billing V2 plan §7.2): preflight is proactive spend that
	// must never delay the user's request beyond the operator budget. The budget
	// covers the whole preflight lane, including summary round trips.
	budgetDeadline := time.Time{}
	if policy.LatencyBudget > 0 {
		budgetDeadline = h.now().Add(policy.LatencyBudget)
	}
	for run.rounds < maxRounds {
		if !budgetDeadline.IsZero() && !h.now().Before(budgetDeadline) {
			h.logPreflight(requestID, req.model, "preflight_skip", "compression_skipped_latency", &run, "latency_budget_exhausted")
			break
		}
		plan := compression.PreflightPlan(prepared)
		if plan == nil {
			break
		}
		// Counterfactual net-gain gate (billing V2 plan §6.2): a fold that does
		// not clear compression.min_net_gain_minor is not worth its cache and
		// summary cost. The estimate uses this round's expected saving and the
		// routed upstream's retail/cost price.
		if gain, ok := h.preflightNetGain(up, req.model, plan); ok {
			minGain := h.deps.Config.ContextCompression.MinNetGainMinor
			if minGain > 0 && gain < minGain {
				h.logPreflight(requestID, req.model, "preflight_skip", "compression_skipped_net_gain", &run,
					fmt.Sprintf("estimated_net_gain_minor=%d below min=%d", gain, minGain))
				break
			}
		}
		body, err := compression.PreflightRequestBody(prepared, plan)
		if err != nil {
			h.logPreflight(requestID, req.model, "preflight_skip", engine.PreflightReasonSummarizeFail, &run, "render_failed")
			break
		}
		roundCtx := ctx
		var roundCancel context.CancelFunc
		if !budgetDeadline.IsZero() {
			remaining := budgetDeadline.Sub(h.now())
			if remaining <= 0 {
				h.logPreflight(requestID, req.model, "preflight_skip", "compression_skipped_latency", &run, "latency_budget_exhausted")
				break
			}
			roundCtx, roundCancel = context.WithTimeout(ctx, remaining)
		}
		summaries, ok := h.preflightSummaries(roundCtx, requestID, req, up, prepared, plan, body, forwardHeaders, policy, &run)
		if !ok {
			if roundCancel != nil {
				roundCancel()
			}
			// A round cut short by the latency budget is recorded as a
			// budget skip, not as a generic summary failure.
			if !budgetDeadline.IsZero() && !h.now().Before(budgetDeadline) {
				h.logPreflight(requestID, req.model, "preflight_skip", "compression_skipped_latency", &run, "latency_budget_exhausted")
			}
			break
		}
		outcome, applyErr := compression.ApplyPreflight(ctx, prepared, plan, summaries)
		if roundCancel != nil {
			roundCancel()
		}
		if applyErr != nil {
			h.logPreflight(requestID, req.model, "preflight_skip", engine.PreflightReasonSummarizeFail, &run, "apply_failed")
			break
		}
		if cost := run.attempts[len(run.attempts)-1].UpstreamCostMinor; cost != nil {
			run.adoptedCost += *cost
		}
		run.rounds++
		run.saved += outcome.SavedTokens
		h.log(observability.LevelInfo, "context preflight", observability.Fields{
			RequestID:                requestID,
			Model:                    req.model,
			UpstreamID:               up.ID,
			Status:                   "preflight_applied",
			CompressionStatus:        "preflight",
			CompressionRounds:        outcome.Round,
			CompressionSavedTokens:   outcome.SavedTokens,
			PreflightRanges:          outcome.Ranges,
			PreflightPayloadTokens:   outcome.PayloadBefore,
			PreflightTargetTokens:    outcome.TargetTokens,
			PreflightSavedTokens:     outcome.SavedTokens,
			PreflightCacheSafe:       plan.CacheSafe,
			PreflightCacheBreaking:   plan.CacheBreaking,
			PreflightInvalidated:     plan.InvalidatedTokens,
			PreflightSummaryTokens:   plan.SummaryMaxTokens,
			PreflightEstimatedSaving: plan.ExpectedSavingTokens,
			PreflightProvider:        preflightProviderLabel(run),
		})
		if !outcome.NeedsAnotherRound {
			break
		}
	}
	if run.calls > 0 {
		status := "preflight_completed"
		if run.rounds == 0 {
			status = "preflight_failed"
		}
		h.log(observability.LevelInfo, "context preflight", observability.Fields{
			RequestID:              requestID,
			Model:                  req.model,
			UpstreamID:             up.ID,
			Status:                 status,
			CompressionStatus:      "preflight",
			CompressionRounds:      run.rounds,
			CompressionSavedTokens: run.saved,
			PreflightCalls:         int64(run.calls),
			PreflightSavedTokens:   run.saved,
			PreflightProvider:      preflightProviderLabel(run),
			PreflightCostMinor:     run.externalCostTotal(),
			CostStatus:             preflightCostStatus(run),
		})
	}
	return run
}

// preflightNetGain estimates the counterfactual net gain of one preflight round
// before it spends summary tokens:
//
//	expected_saved×cost_input − share×retail_input − summary_cost − cache_loss
//
// The preview uses the routed upstream's price book entry (retail and CNY cost),
// the configured user share, the round's summary output budget and the
// invalidated cached prefix. It returns ok=false when the upstream has no price,
// in which case the gate stays out of the way (fail-open).
func (h *Handler) preflightNetGain(up upstream.Upstream, model string, plan *engine.PreflightPlan) (int64, bool) {
	if plan == nil {
		return 0, false
	}
	mp, ok := up.Models[model]
	if !ok {
		return 0, false
	}
	retail, err := mp.PriceFor(plan.PayloadTokens, h.now())
	if err != nil {
		return 0, false
	}
	cost, err := mp.CostFor(plan.PayloadTokens, h.now())
	if err != nil {
		return 0, false
	}
	if cost.Input <= 0 {
		cost = retail
	}
	saved := plan.ExpectedSavingTokens
	if saved < 0 {
		saved = 0
	}
	shareBPS := h.deps.Config.ContextCompression.SavingsShareBPS
	share := pricing.CompressionUserShareTokens(saved, shareBPS)
	summaryCost, err := pricing.ComponentCost(plan.SummaryMaxTokens, cost.Output)
	if err != nil {
		return 0, false
	}
	cacheLoss := int64(0)
	if plan.InvalidatedTokens > 0 {
		premium := cost.Input - cost.CacheRead
		if premium > 0 {
			loss, lossErr := pricing.ComponentCost(plan.InvalidatedTokens, premium)
			if lossErr != nil {
				return 0, false
			}
			cacheLoss = loss
		}
	}
	gain, err := pricing.ComputeCompressionNetGain(saved, share, retail.Input, cost.Input, summaryCost, cacheLoss)
	if err != nil {
		return 0, false
	}
	return gain.NetGainMinor, true
}

// preflightSummaries obtains one round's summaries. When an external provider
// is configured it is tried first; fallback_to_main retries the same round on
// the main upstream when the external call fails or returns no usable summary.
// With fallback_to_main=false the loop stops and the caller forwards the
// current body unchanged (the existing fail-open behavior).
func (h *Handler) preflightSummaries(
	ctx context.Context,
	requestID string,
	req *relayRequest,
	up upstream.Upstream,
	prepared *engine.Prepared,
	plan *engine.PreflightPlan,
	body []byte,
	forwardHeaders http.Header,
	policy engine.PreflightConfig,
	run *preflightRun,
) ([]core.Range, bool) {
	// mainBody is what a fallback retry sends. It is the main-protocol/client-
	// model body when an external provider is configured (never the external
	// provider's body), and the normal summary body otherwise.
	mainBody := body
	if policy.SummaryProvider.Enabled {
		mainBody = plan.MainRequestBody
		canFallback := func() bool {
			if !policy.SummaryProvider.FallbackToMain {
				return false
			}
			if len(mainBody) == 0 {
				h.logPreflight(requestID, req.model, "preflight_skip", engine.PreflightReasonSummarizeFail, run, "fallback_body_unavailable")
				return false
			}
			return true
		}
		if h.summaryProvider == nil {
			h.logPreflight(requestID, req.model, "preflight_skip", engine.PreflightReasonSummarizeFail, run, "summary_provider_unavailable")
			if !canFallback() {
				return nil, false
			}
		} else {
			result := h.externalSummaryCall(ctx, requestID, policy, body, run)
			if result.Phase != summary.PhaseCompleted {
				if !canFallback() {
					return nil, false
				}
			} else {
				text := core.ExtractDecisionText(policy.SummaryProvider.CoreProtocol(), result.Body)
				summaries := engine.ParsePreflightSummaries(text, plan.Ranges)
				if len(summaries) > 0 {
					return summaries, true
				}
				h.logPreflight(requestID, req.model, "preflight_skip", engine.PreflightReasonSummarizeFail, run, "unparseable_summary")
				if !canFallback() {
					return nil, false
				}
			}
		}
	}

	out := h.mainSummaryCall(ctx, requestID, req, up, prepared, mainBody, forwardHeaders, policy, run)
	if out.Phase != upstream.PhaseCompleted {
		h.logPreflight(requestID, req.model, "preflight_skip", engine.PreflightReasonSummarizeFail, run, preflightAttemptDetail(out))
		return nil, false
	}
	text := core.ExtractDecisionText(prepared.Protocol, out.Body)
	summaries := engine.ParsePreflightSummaries(text, plan.Ranges)
	if len(summaries) == 0 {
		h.logPreflight(requestID, req.model, "preflight_skip", engine.PreflightReasonSummarizeFail, run, "unparseable_summary")
		return nil, false
	}
	return summaries, true
}

// externalSummaryCall performs one non-streaming call against the external
// summary provider and records it as its own usage attempt. The provider
// response is only parsed; it is never forwarded to the client. The API key is
// resolved inside the provider and never appears in the attempt row or a log.
func (h *Handler) externalSummaryCall(
	ctx context.Context,
	requestID string,
	policy engine.PreflightConfig,
	body []byte,
	run *preflightRun,
) summary.Result {
	provider := policy.SummaryProvider
	attemptCtx, cancel := context.WithTimeout(ctx, provider.Timeout)
	started := h.now()
	result := h.summaryProvider.Complete(attemptCtx, body)
	cancel()
	finished := h.now()
	if result.Latency <= 0 {
		result.Latency = finished.Sub(started)
	}

	rec := usage.Attempt{
		AttemptID:        id.NewAttemptID(),
		RequestID:        requestID,
		UpstreamID:       summary.AttemptUpstreamID,
		Model:            provider.Model,
		Phase:            usage.AttemptPhase(result.Phase),
		HTTPStatus:       result.HTTPStatus,
		InputTokens:      result.Usage.Input,
		OutputTokens:     result.Usage.Output,
		CacheReadTokens:  result.Usage.CacheRead,
		CacheWriteTokens: result.Usage.CacheWrite,
		CostStatus:       usage.CostUnknown,
		ErrorClass:       result.ErrorClass,
		ErrorCode:        result.ErrorCode,
		LatencyMS:        result.Latency.Milliseconds(),
		StartedAt:        started,
		FinishedAt:       finished,
	}
	if result.Phase == summary.PhasePreConnectFailed {
		// No provider byte was written, so no external cost can exist.
		rec.CostStatus = usage.CostNotApplicable
	}
	if result.CostMinor != nil {
		rec.UpstreamCostMinor = result.CostMinor
		rec.CostStatus = usage.CostKnown
		run.cost += *result.CostMinor
		run.costKnown = true
		run.externalCost += *result.CostMinor
		run.externalCostKnown = true
	} else if result.Phase != summary.PhasePreConnectFailed {
		run.costLost = true
		run.externalCostLost = true
	}
	run.attempts = append(run.attempts, rec)
	run.calls++
	run.externalCalls++
	h.recordAttempt(rec)
	h.logAttempt(rec)

	if result.Phase != summary.PhaseCompleted {
		detail := result.ErrorCode
		if detail == "" {
			detail = "external_summary_failed"
		}
		h.logPreflight(requestID, provider.Model, "preflight_skip", engine.PreflightReasonSummarizeFail, run, detail)
	}
	return result
}

// mainSummaryCall performs the historical summary call on the routed upstream
// with the client's model and auth. It is used when no external provider is
// configured, or as the fallback_to_main retry.
func (h *Handler) mainSummaryCall(
	ctx context.Context,
	requestID string,
	req *relayRequest,
	up upstream.Upstream,
	prepared *engine.Prepared,
	body []byte,
	forwardHeaders http.Header,
	policy engine.PreflightConfig,
	run *preflightRun,
) upstream.AttemptResult {
	attemptCtx, cancel := context.WithTimeout(ctx, policy.Timeout)
	started := h.now()
	out := h.deps.Upstreams.Do(attemptCtx, upstream.AttemptRequest{
		UpstreamID:     up.ID,
		Protocol:       req.protocol,
		Model:          req.model,
		RequestID:      requestID,
		Body:           body,
		ForwardHeaders: forwardHeaders,
		Deadline:       h.attemptDeadline(attemptCtx, up.Timeout),
	})
	cancel()
	finished := h.now()

	// The summary call is real upstream spend even when it fails after the
	// request was sent: record it as its own attempt row.
	rec := h.attemptRecord(requestID, id.NewAttemptID(), up, req.model, out, started, finished)
	_, _, _, _, cost := h.attemptPriceAndCost(up, req.model, out, started)
	if cost != nil {
		rec.UpstreamCostMinor = cost
		rec.CostStatus = usage.CostKnown
		run.cost += *cost
		run.costKnown = true
	} else if out.Phase != upstream.PhasePreConnectFailed {
		run.costLost = true
	}
	run.attempts = append(run.attempts, rec)
	run.calls++
	h.recordAttempt(rec)
	h.logAttempt(rec)
	return out
}

// logPreflight records one fail-open preflight stop. ErrorCode is a stable
// reason, never upstream text.
func (h *Handler) logPreflight(requestID, model, status, reason string, run *preflightRun, detail string) {
	fields := observability.Fields{
		RequestID:         requestID,
		Model:             model,
		Status:            status,
		ErrorCode:         reason,
		CompressionStatus: "preflight",
		Warning:           truncateLogDetail(detail),
	}
	if run != nil {
		fields.CompressionRounds = run.rounds
		fields.CompressionSavedTokens = run.saved
		fields.PreflightCalls = int64(run.calls)
		fields.PreflightSavedTokens = run.saved
		fields.PreflightProvider = preflightProviderLabel(*run)
		fields.PreflightCostMinor = run.externalCostTotal()
		fields.CostStatus = preflightCostStatus(*run)
	}
	h.log(observability.LevelWarn, "context preflight", fields)
}

func preflightCostStatus(run preflightRun) string {
	if run.calls == 0 {
		return ""
	}
	if run.costLost || !run.costKnown {
		return string(usage.CostUnknown)
	}
	return string(usage.CostKnown)
}

func preflightAttemptDetail(out upstream.AttemptResult) string {
	if out.Err != nil {
		return out.Err.Error()
	}
	if out.HTTPStatus != 0 {
		return fmt.Sprintf("HTTP %d", out.HTTPStatus)
	}
	return "upstream " + string(out.Phase)
}

// attachPreflight merges the preflight audit into the main attempt's result:
// the summary calls join the request's usage attempts, and their known cost is
// added to the settlement's upstream cost. A preflight call whose cost is
// unknown (or that was never priced) leaves the aggregate unknown rather than
// claiming a complete margin.
func (h *Handler) attachPreflight(loop loopResult, run preflightRun) loopResult {
	if run.calls == 0 {
		return loop
	}
	if len(run.attempts) > 0 {
		loop.Attempts = append(append([]usage.Attempt(nil), run.attempts...), loop.Attempts...)
	}
	loop.CompressionChargeMinor = run.adoptedCost
	total := run.costTotal()
	switch {
	case total == nil:
		if loop.Success != nil {
			loop.Success.UpstreamCostMinor = nil
		}
		if loop.Stream != nil {
			loop.Stream.UpstreamCostMinor = nil
		}
	default:
		addCost := func(base *int64) *int64 {
			value := *total
			if base != nil {
				value += *base
			}
			return &value
		}
		if loop.Success != nil {
			loop.Success.UpstreamCostMinor = addCost(loop.Success.UpstreamCostMinor)
		}
		if loop.Stream != nil {
			loop.Stream.UpstreamCostMinor = addCost(loop.Stream.UpstreamCostMinor)
		}
	}
	return loop
}
