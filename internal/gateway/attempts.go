package gateway

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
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
	ProviderID        string
	ProviderPlanID    string
	Body              []byte
	Usage             upstream.TokenUsage
	UsagePresent      bool
	Price             pricing.Price
	CostPrice         pricing.Price
	Mode              pricing.Mode
	UpstreamCostMinor *int64
	// RateCard is the selected upstream's effective retail rate card. Settlement
	// re-selects from it using the actual prompt tokens and the request start
	// time, so a request that started in a peak window stays peak.
	RateCard pricing.RateCard
	// CostRateCard is the same selection against the upstream's CNY cost price
	// (billing V2 contract §7). It has no long-context tiers: the price book's
	// cost column is per component, not per tier.
	CostRateCard     pricing.RateCard
	RequestStartedAt time.Time
	// Stream marks an SSE attempt. Body is empty and CompletionChars carries
	// the accumulated delta content used for the fallback token estimate.
	Stream          bool
	CompletionChars int64
}

// streamOutcome describes an SSE attempt whose response headers were received.
// It is recorded even when the stream failed after bytes were forwarded, so the
// gateway can settle what was delivered instead of releasing the reservation.
type streamOutcome struct {
	UpstreamID        string
	ProviderID        string
	ProviderPlanID    string
	Usage             upstream.TokenUsage
	UsagePresent      bool
	CompletionChars   int64
	SawData           bool
	SawDone           bool
	Price             pricing.Price
	CostPrice         pricing.Price
	Mode              pricing.Mode
	UpstreamCostMinor *int64
	RateCard          pricing.RateCard
	CostRateCard      pricing.RateCard
	RequestStartedAt  time.Time
}

// loopResult is the aggregate outcome of the attempt loop.
type loopResult struct {
	// SessionID is the client's explicit session header, copied onto usage
	// stats so the console can report cache hit rate per session.
	SessionID string
	// AnalyticsSessionID is the resolved session for usage analytics and cache
	// affinity: explicit header > standard carriers (session-id/thread-id/
	// prompt_cache_key/metadata.user_id). ACP and memory keep using SessionID.
	AnalyticsSessionID string
	Success            *attemptSuccess
	Stream             *streamOutcome
	RouteErr           error
	LastPhase          upstream.Phase
	LastHTTPStatus     int
	LastUpstreamID     string
	Attempts           []usage.Attempt
	// Compression is non-nil only when dual accounting applied. Nil keeps the
	// legacy settlement path exactly unchanged.
	Compression *compressionSettlement
	// FinalRequestBody is the exact body of the last upstream attempt (after
	// any compression rounds). The Roost tool loop builds its follow-up from
	// this body so a compression fold is not lost when the model then calls a
	// Roost tool.
	FinalRequestBody []byte
	// CompressionChargeMinor is the known pass-through cost of compression
	// summary calls, already included in the settlement amount.
	CompressionChargeMinor int64
	// ToolCharges is the billable breakdown of successful Roost tool calls
	// executed while producing this result. It is empty in free mode and on a
	// request that was not tool-enabled.
	ToolCharges []billing.ToolCharge
}

// runAttempts executes the staged retry loop from docs/routing.md.
//
// Only a pre-connect failure may switch to another upstream. Once bytes may
// have been sent, the loop stops and the caller records reconciliation instead
// of trying again.
func (h *Handler) runAttempts(
	ctx context.Context,
	requestID string,
	req *relayRequest,
	upstreamBody []byte,
	forwardHeaders http.Header,
	currency, strategy string,
	snap router.Snapshot,
	initial router.Decision,
	mode pricing.Mode,
	inputEstimate, outputCap int64,
	requestStart time.Time,
	sse *sseWriter,
	streamSink upstream.StreamSink,
	maxAttemptsOverride int,
) loopResult {
	result := loopResult{}
	excluded := make([]string, 0, 4)
	maxAttempts := h.deps.Config.Routing.MaxAttempts
	if maxAttemptsOverride > 0 {
		maxAttempts = maxAttemptsOverride
	}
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
				Model:               req.model,
				Currency:            currency,
				Strategy:            strategy,
				InputEstimateTokens: inputEstimate,
				MaxOutputTokens:     outputCap,
				Deadline:            deadlineOf(ctx),
				RequestStartedAt:    requestStart,
				ExcludeUpstreams:    excluded,
				CacheKey:            req.cacheKey,
				CacheAffinity:       h.cacheAffinityEnabled(),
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
		body := upstreamBody
		if mp, ok := up.Models[req.model]; ok && mp.UpstreamModel != "" && mp.UpstreamModel != req.model {
			rewritten, rewriteErr := rewriteTopLevelModel(body, mp.UpstreamModel)
			if rewriteErr != nil {
				result.RouteErr = fmt.Errorf("gateway: rewrite upstream model: %w", rewriteErr)
				return result
			}
			body = rewritten
		}
		// The injector is idempotent and runs per attempt so a follow-up body
		// built by the tool/compression loops is covered too. The cache key is
		// recomputed from the exact bytes this attempt forwards.
		body = h.maybeInjectCacheControl(req, body)
		attemptCacheKey := h.cachePrefixKey(req.protocol, body, req.model)
		if attemptCacheKey != "" {
			// Keep retry routing on the exact prefix this attempt forwards.
			req.cacheKey = attemptCacheKey
		}
		if i == 0 {
			h.transition(ctx, requestID, usage.RequestAttemptInProgress, "")
		}
		attemptID := id.NewAttemptID()
		started := h.now()
		attempt := upstream.AttemptRequest{
			UpstreamID:     up.ID,
			Protocol:       req.protocol,
			Model:          req.model,
			RequestID:      requestID,
			Body:           body,
			ForwardHeaders: forwardHeaders,
			Deadline:       h.attemptDeadline(ctx, up.Timeout),
		}
		var out upstream.AttemptResult
		if req.stream {
			attempt.IdleTimeout = h.deps.Config.Stream.IdleTimeout
			if streamer, ok := h.deps.Upstreams.(upstream.Streamer); ok {
				sink := streamSink
				if sink == nil && sse != nil {
					sink = sse.write
					if req.protocol == upstream.ProtocolMessages || req.protocol == upstream.ProtocolResponses {
						// Native SSE clients must see the upstream event lines and
						// separators unchanged.
						sink = sse.writeRaw
					}
				}
				if sink != nil {
					out = streamer.Stream(ctx, attempt, sink)
				} else {
					out = upstream.AttemptResult{
						Phase:      upstream.PhasePreConnectFailed,
						ErrorClass: upstream.ErrorClassInvalidRequest,
						Err:        fmt.Errorf("gateway: no stream sink is available"),
					}
				}
			} else {
				// The handler rejects this before reserving; keep the attempt
				// loop safe for direct callers and tests.
				out = upstream.AttemptResult{
					Phase:      upstream.PhasePreConnectFailed,
					ErrorClass: upstream.ErrorClassInvalidRequest,
					Err:        fmt.Errorf("gateway: upstream client does not implement streaming"),
				}
			}
		} else {
			out = h.deps.Upstreams.Do(ctx, attempt)
		}
		if up.InputIncludesCache {
			out.Usage = normalizeInclusiveUsage(out.Usage)
		}
		finished := h.now()
		rec := h.attemptRecord(requestID, attemptID, up, req.model, out, started, finished)
		rec.CachePrefixKey = attemptCacheKey
		// Resolve the tier and peak price from the actual prompt tokens and the
		// original request start. Both the recorded upstream cost and the
		// settlement plan use this price.
		price, card, costPrice, costCard, cost := h.attemptPriceAndCost(up, req.model, out, requestStart)
		if cost != nil {
			rec.UpstreamCostMinor = cost
			rec.CostStatus = usage.CostKnown
		}
		result.Attempts = append(result.Attempts, rec)
		result.LastPhase = out.Phase
		result.LastHTTPStatus = out.HTTPStatus
		result.LastUpstreamID = up.ID
		h.recordAttempt(rec)
		h.logAttempt(rec)
		h.observeUpstream(up.ID, out)

		// A known cost exists only when the upstream reported usage. For a
		// stream without usage the settlement path leaves the cost nil so
		// billing computes it from the approximated usage and the price.
		var upstreamCost *int64
		if out.UsagePresent || !req.stream {
			upstreamCost = sumKnownAttemptCosts(result.Attempts)
		}
		stream := &streamOutcome{
			UpstreamID:        up.ID,
			ProviderID:        up.ProviderID,
			ProviderPlanID:    up.ProviderPlanID,
			Usage:             out.Usage,
			UsagePresent:      out.UsagePresent,
			CompletionChars:   out.CompletionChars,
			SawData:           out.SawData,
			SawDone:           out.SawDone,
			Price:             price,
			CostPrice:         costPrice,
			Mode:              mode,
			UpstreamCostMinor: upstreamCost,
			RateCard:          card,
			CostRateCard:      costCard,
			RequestStartedAt:  requestStart,
		}

		switch out.Phase {
		case upstream.PhasePreConnectFailed:
			excluded = append(excluded, up.ID)
			continue
		case upstream.PhaseCompleted:
			result.Success = &attemptSuccess{
				UpstreamID:        up.ID,
				ProviderID:        up.ProviderID,
				ProviderPlanID:    up.ProviderPlanID,
				Body:              out.Body,
				Usage:             out.Usage,
				UsagePresent:      out.UsagePresent,
				Price:             price,
				CostPrice:         costPrice,
				Mode:              mode,
				UpstreamCostMinor: upstreamCost,
				RateCard:          card,
				CostRateCard:      costCard,
				RequestStartedAt:  requestStart,
				Stream:            req.stream,
				CompletionChars:   out.CompletionChars,
			}
			if req.stream {
				result.Stream = stream
			}
			return result
		default:
			// A 2xx SSE attempt that failed after the response started has
			// already forwarded bytes; record it so the gateway can settle.
			if req.stream && out.HTTPStatus >= 200 && out.HTTPStatus <= 299 {
				result.Stream = stream
			}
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

// attemptPriceAndCost resolves the effective retail price/card, the cost
// price/card and the minor-unit upstream cost when the response carried usage.
// It is shared by the main attempt loop and the preflight summary side call so
// both record and settle the same way; an errored pricing card falls back to the
// flat price so a completed upstream call is still forwardable.
//
// The retail price is what the client is charged. The upstream cost is always
// computed from the CNY cost price (billing V2 contract §7), which defaults to
// the retail price when the operator did not configure a cost column.
func (h *Handler) attemptPriceAndCost(up upstream.Upstream, model string, out upstream.AttemptResult, priceAt time.Time) (pricing.Price, pricing.RateCard, pricing.Price, pricing.RateCard, *int64) {
	card := pricing.RateCard{}
	costCard := pricing.RateCard{}
	price := pricing.Price{}
	costPrice := pricing.Price{}
	if mp, ok := up.Models[model]; ok {
		card = mp.RateCard()
		selected, err := mp.PriceFor(out.Usage.Input, priceAt)
		if err != nil {
			selected = priceOf(mp)
		}
		price = selected
		costCard = mp.CostRateCard()
		costSelected, costErr := mp.CostFor(out.Usage.Input, priceAt)
		if costErr != nil {
			costSelected = mp.CostPrice()
		}
		costPrice = costSelected
	}
	if !out.UsagePresent {
		return price, card, costPrice, costCard, nil
	}
	costs, err := pricing.UpstreamCost(usageOf(out.Usage), costPrice)
	if err != nil {
		return price, card, costPrice, costCard, nil
	}
	total, err := costs.Total()
	if err != nil {
		return price, card, costPrice, costCard, nil
	}
	return price, card, costPrice, costCard, &total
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
