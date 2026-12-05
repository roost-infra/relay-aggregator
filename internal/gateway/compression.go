package gateway

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// engineProtocol maps the relay's native protocol onto the compression core's
// protocol identifier.
func engineProtocol(p upstream.Protocol) core.Protocol {
	switch p {
	case upstream.ProtocolMessages:
		return core.ProtocolAnthropic
	case upstream.ProtocolResponses:
		return core.ProtocolOpenAIResponses
	default:
		return core.ProtocolOpenAIChat
	}
}

// compressionSettlement is the gateway-side view of engine.SettleInfo, using
// pricing types so it can be copied into billing.SettlePlan without extra
// conversion at every call site.
type compressionSettlement struct {
	Billable   *pricing.Usage
	Upstream   *pricing.Usage
	Charge     pricing.Usage
	Accounting *billing.CompressionAccounting
	// Compression-spread display fields: saved input tokens, the user's share
	// of them, the priced value of that share, and the pass-through summary
	// cost. They drive the content-free response headers.
	SavingsTokens    int64
	UserShareTokens  int64
	UserShareMinor   int64
	SummaryCostMinor int64
	// CacheLossMinor is the priced cache-invalidation premium of the fold
	// (billing V2 contract basis.cache_loss_minor). It is subtracted from the
	// net gain and never charged to the user.
	CacheLossMinor int64
	// NetGainMinor is the counterfactual net gain:
	// saved×cost − share×retail − summary − cache_loss.
	NetGainMinor int64
	// Tokenizer provenance and the degradation reason. Log/reconciliation only;
	// they never reach the console platform.
	TokenizerSource     string
	TokenizerConfidence string
	TokenizerFactor     float64
	BillingFallback     string
}

// streamCapture buffers the SSE lines of one compression-enabled upstream round
// so the relay can decide whether the client may see them. Compression tool
// calls are never forwarded; a clean response is replayed byte-for-byte through
// the existing sseWriter framing.
type streamCapture struct {
	protocol upstream.Protocol
	sse      *sseWriter
	lines    [][]byte
}

func newStreamCapture(protocol upstream.Protocol, sse *sseWriter) *streamCapture {
	return &streamCapture{protocol: protocol, sse: sse}
}

func (c *streamCapture) write(line []byte) error {
	c.lines = append(c.lines, append([]byte(nil), line...))
	return nil
}

// flushTo releases the buffered lines to the caller. With a nil hold it
// replays them through the client writer (the historical behavior); otherwise
// it hands them to the hold so an outer loop can inspect the response before
// deciding whether the client may see it.
func (c *streamCapture) flushTo(hold *streamCapture) {
	if c == nil {
		return
	}
	if hold == nil {
		c.replay()
		return
	}
	hold.lines = append(hold.lines, c.lines...)
	c.lines = nil
}

// replay forwards every buffered line with the same framing the original
// streaming path uses.
func (c *streamCapture) replay() {
	if c == nil || c.sse == nil {
		return
	}
	for _, line := range c.lines {
		var err error
		if c.protocol == upstream.ProtocolMessages || c.protocol == upstream.ProtocolResponses {
			err = c.sse.writeRaw(line)
		} else {
			err = c.sse.write(line)
		}
		if err != nil {
			return
		}
	}
	c.lines = nil
}

// attemptCosts accumulates the known upstream cost across multiple compression
// rounds. A single unknown cost makes the aggregate unknown; it is never
// silently treated as zero.
type attemptCosts struct {
	total   int64
	known   bool
	unknown bool
}

func (a *attemptCosts) add(attempts []usage.Attempt) {
	for _, attempt := range attempts {
		if attempt.Phase == usage.PhasePreConnectFailed {
			continue
		}
		if attempt.CostStatus == usage.CostKnown && attempt.UpstreamCostMinor != nil {
			a.total += *attempt.UpstreamCostMinor
			a.known = true
			continue
		}
		a.unknown = true
	}
}

func (a *attemptCosts) apply(result *loopResult) {
	if result == nil {
		return
	}
	if !a.known || a.unknown {
		if result.Success != nil {
			result.Success.UpstreamCostMinor = nil
		}
		if result.Stream != nil {
			result.Stream.UpstreamCostMinor = nil
		}
		return
	}
	total := a.total
	if result.Success != nil {
		result.Success.UpstreamCostMinor = &total
	}
	if result.Stream != nil {
		result.Stream.UpstreamCostMinor = &total
	}
}

// runAttemptsWithCompression is the multi-round upstream loop. Round 0 is the
// normal request with the relay's existing retry semantics. Every follow-up
// round is a compression round: it is single-attempt (non-retryable), because a
// retried compression call could execute the same summary twice.
//
// If the engine is disabled, shadowing, or ineligible (prepared == nil), the
// function delegates to runAttempts with the exact existing arguments.
func (h *Handler) runAttemptsWithCompression(
	ctx context.Context,
	requestID string,
	req *relayRequest,
	body []byte,
	originalBody []byte,
	forwardHeaders http.Header,
	currency, strategy string,
	snap router.Snapshot,
	initial router.Decision,
	mode pricing.Mode,
	inputEstimate, outputCap int64,
	requestStart time.Time,
	sse *sseWriter,
	prepared *engine.Prepared,
	hold *streamCapture,
) loopResult {
	compressionActive := h.deps.ContextCompression != nil &&
		h.deps.ContextCompression.Enabled() &&
		prepared != nil && !prepared.Shadow
	if !compressionActive {
		// When an outer tool loop owns the stream, buffer the lines instead of
		// forwarding them: the response may still contain a hidden Roost tool
		// call that must be executed before the client sees anything.
		var sink upstream.StreamSink
		if hold != nil {
			sink = hold.write
		}
		result := h.runAttempts(ctx, requestID, req, body, forwardHeaders, currency, strategy, snap, initial, mode, inputEstimate, outputCap, requestStart, sse, sink, 0)
		result.FinalRequestBody = append([]byte(nil), body...)
		return result
	}

	costs := &attemptCosts{}
	currentBody := body
	activeDecision := initial
	for round := 0; ; round++ {
		var capture *streamCapture
		var sink upstream.StreamSink
		if req.stream {
			capture = newStreamCapture(req.protocol, sse)
			sink = capture.write
		}
		maxAttempts := 0
		if round > 0 {
			// Compression rounds are non-retryable.
			maxAttempts = 1
		}
		result := h.runAttempts(ctx, requestID, req, currentBody, forwardHeaders, currency, strategy, snap, activeDecision, mode, inputEstimate, outputCap, requestStart, sse, sink, maxAttempts)
		// The outer Roost tool loop builds its follow-up from the exact body
		// compression last sent, so an applied fold survives a subsequent tool
		// call.
		result.FinalRequestBody = append([]byte(nil), currentBody...)
		costs.add(result.Attempts)

		if req.stream {
			if result.Stream == nil {
				if round > 0 {
					return h.failOpenCompression(ctx, requestID, req, originalBody, forwardHeaders, currency, strategy, snap, initial, mode, inputEstimate, outputCap, requestStart, sse, prepared, costs, hold, "compression_round_failed")
				}
				costs.apply(&result)
				return result
			}
			if !result.Stream.SawDone || capture == nil {
				// The stream ended early. Bytes already received are the only
				// deliverable output; replay them (matching the existing
				// passthrough behavior) and let settlement account for them.
				capture.flushTo(hold)
				costs.apply(&result)
				return result
			}
			turn, err := h.deps.ContextCompression.HandleStreamToolCalls(ctx, prepared, capture.lines)
			if err != nil {
				return h.failOpenCompression(ctx, requestID, req, originalBody, forwardHeaders, currency, strategy, snap, initial, mode, inputEstimate, outputCap, requestStart, sse, prepared, costs, hold, "stream_tool_parse_failed")
			}
			if turn == nil || turn.Done {
				capture.flushTo(hold)
				costs.apply(&result)
				return result
			}
			if len(turn.FollowupBody) == 0 {
				return h.failOpenCompression(ctx, requestID, req, originalBody, forwardHeaders, currency, strategy, snap, initial, mode, inputEstimate, outputCap, requestStart, sse, prepared, costs, hold, "empty_followup")
			}
			if result.Stream != nil && result.Stream.UpstreamID != "" {
				activeDecision.UpstreamID = result.Stream.UpstreamID
			}
			currentBody = turn.FollowupBody
			continue
		}

		if result.Success == nil {
			if round > 0 {
				return h.failOpenCompression(ctx, requestID, req, originalBody, forwardHeaders, currency, strategy, snap, initial, mode, inputEstimate, outputCap, requestStart, sse, prepared, costs, hold, "compression_round_failed")
			}
			costs.apply(&result)
			return result
		}
		turn, err := h.deps.ContextCompression.HandleUpstreamResponse(ctx, prepared, result.Success.Body)
		if err != nil {
			return h.failOpenCompression(ctx, requestID, req, originalBody, forwardHeaders, currency, strategy, snap, initial, mode, inputEstimate, outputCap, requestStart, sse, prepared, costs, hold, failOpenReason(err))
		}
		if turn == nil || turn.Done {
			costs.apply(&result)
			return result
		}
		if len(turn.FollowupBody) == 0 {
			return h.failOpenCompression(ctx, requestID, req, originalBody, forwardHeaders, currency, strategy, snap, initial, mode, inputEstimate, outputCap, requestStart, sse, prepared, costs, hold, "empty_followup")
		}
		if result.Success.UpstreamID != "" {
			activeDecision.UpstreamID = result.Success.UpstreamID
		}
		currentBody = turn.FollowupBody
	}
}

// failOpenCompression reissues the client's original request without
// compression and lets the normal retry/breaker path settle it. This is the
// only path that can guarantee a client never sees a compression tool call when
// the compression machinery itself fails.
func (h *Handler) failOpenCompression(
	ctx context.Context,
	requestID string,
	req *relayRequest,
	originalBody []byte,
	forwardHeaders http.Header,
	currency, strategy string,
	snap router.Snapshot,
	initial router.Decision,
	mode pricing.Mode,
	inputEstimate, outputCap int64,
	requestStart time.Time,
	sse *sseWriter,
	prepared *engine.Prepared,
	costs *attemptCosts,
	hold *streamCapture,
	reason string,
) loopResult {
	if h.deps.ContextCompression != nil {
		h.deps.ContextCompression.FailOpen(ctx, prepared, string(req.protocol), req.model, requestID, reason)
	}
	h.log(observability.LevelWarn, "context compression fail open", observability.Fields{
		RequestID:  requestID,
		SubjectRef: "",
		Model:      req.model,
		Status:     "fail_open",
		ErrorCode:  reason,
	})
	var sink upstream.StreamSink
	if hold != nil {
		sink = hold.write
	}
	result := h.runAttempts(ctx, requestID, req, originalBody, forwardHeaders, currency, strategy, snap, initial, mode, inputEstimate, outputCap, requestStart, sse, sink, 0)
	result.FinalRequestBody = append([]byte(nil), originalBody...)
	if costs != nil {
		costs.add(result.Attempts)
		costs.apply(&result)
	}
	return result
}

func failOpenReason(err error) string {
	switch {
	case errors.Is(err, engine.ErrRoundLimit):
		return "round_limit"
	case errors.Is(err, engine.ErrMixedToolCalls):
		return "mixed_tool_calls"
	default:
		return "compression_error"
	}
}

// finalizeCompressionSettlement computes dual accounting and persists the
// compression audit record. It never changes the forwarded response.
func (h *Handler) finalizeCompressionSettlement(
	ctx context.Context,
	prepared *engine.Prepared,
	loop loopResult,
	inputEstimate int64,
) loopResult {
	summaryCost := loop.CompressionChargeMinor
	loop.CompressionChargeMinor = 0
	if h.deps.ContextCompression == nil || prepared == nil || prepared.Shadow || !h.deps.ContextCompression.Enabled() {
		return loop
	}

	var tokenUsage upstream.TokenUsage
	switch {
	case loop.Success != nil:
		tokenUsage = loop.Success.Usage
	case loop.Stream != nil:
		tokenUsage = loop.Stream.Usage
		if !loop.Stream.UsagePresent {
			approx := approximatedStreamUsage(inputEstimate, loop.Stream.CompletionChars)
			tokenUsage = upstream.TokenUsage{Input: approx.Input, Output: approx.Output}
		}
	default:
		return loop
	}

	info, err := h.deps.ContextCompression.Settle(ctx, prepared, engine.Usage{
		Input:      tokenUsage.Input,
		Output:     tokenUsage.Output,
		CacheRead:  tokenUsage.CacheRead,
		CacheWrite: tokenUsage.CacheWrite,
	})
	if err != nil {
		h.log(observability.LevelWarn, "context compression settle failed", observability.Fields{
			RequestID: prepared.RequestID,
			Model:     prepared.Model,
			Status:    "compression_settle_failed",
			ErrorCode: "store_error",
		})
	}
	if info == nil {
		return loop
	}
	billable := pricing.Usage{Input: info.BillableUsage.Input, Output: info.BillableUsage.Output, CacheRead: info.BillableUsage.CacheRead, CacheWrite: info.BillableUsage.CacheWrite}
	actual := pricing.Usage{Input: info.UpstreamUsage.Input, Output: info.UpstreamUsage.Output, CacheRead: info.UpstreamUsage.CacheRead, CacheWrite: info.UpstreamUsage.CacheWrite}
	charge := pricing.Usage{Input: info.ChargeUsage.Input, Output: info.ChargeUsage.Output, CacheRead: info.ChargeUsage.CacheRead, CacheWrite: info.ChargeUsage.CacheWrite}
	applied := info.Compression != nil && info.Compression.Applied && tokenUsage.Input > 0 && info.SavingsTokens > 0 &&
		(loop.Stream == nil || (loop.Stream.UsagePresent && loop.LastPhase == upstream.PhaseCompleted))
	if !applied {
		return loop
	}
	loop.CompressionChargeMinor = summaryCost
	if info.BillingMode == engine.BillingModeCompressed {
		info.UserShareTokens = info.SavingsTokens
	}
	price := pricing.Price{}
	// Billing selects the tier from the pre-compression billable input (the
	// contract's usage.input the console re-prices), so mirror that selection
	// here; the user-share value must use the same tier price.
	tierInput := charge.Input
	if billable.Input > 0 {
		tierInput = billable.Input
	}
	if loop.Success != nil {
		price = loop.Success.Price
		if selected, selectErr := loop.Success.RateCard.PriceFor(tierInput, loop.Success.RequestStartedAt); selectErr == nil && selected.Input > 0 {
			price = selected
		}
	} else if loop.Stream != nil {
		price = loop.Stream.Price
		if selected, selectErr := loop.Stream.RateCard.PriceFor(tierInput, loop.Stream.RequestStartedAt); selectErr == nil && selected.Input > 0 {
			price = selected
		}
	}
	costPrice := loopCostPrice(loop)
	if costPrice.Input <= 0 {
		costPrice = price
	}
	// Clamp the credited share so the rebate never exceeds the upstream money the
	// fold actually avoided, net of the summary cost and cache-invalidation
	// premium. The share is paid at the retail input rate, but on a warm prefix
	// cache the removed tokens were being served at the cache-read rate — roughly
	// an order of magnitude cheaper — so an unclamped share makes compression
	// loss-making exactly where it is supposed to pay off.
	// See pricing.CapUserShareTokens for the invariant.
	clampCacheLossMinor := compressionCacheLossMinor(info, costPrice)
	savedCostMinor := compressionSavedCostMinor(billable, actual, costPrice)
	if capErr := pricing.CapUserShareTokens(&info.UserShareTokens, savedCostMinor, loop.CompressionChargeMinor, clampCacheLossMinor, price.Input); capErr != nil {
		h.log(observability.LevelWarn, "context compression user share clamp failed", observability.Fields{
			RequestID: prepared.RequestID,
			Model:     prepared.Model,
			Status:    "compression_share_clamp_failed",
			ErrorCode: "pricing_error",
		})
		info.UserShareTokens = 0
	}
	userShareMinor, shareErr := pricing.ComponentCost(info.UserShareTokens, price.Input)
	if shareErr != nil {
		h.log(observability.LevelWarn, "context compression user share pricing failed", observability.Fields{
			RequestID: prepared.RequestID,
			Model:     prepared.Model,
			Status:    "compression_share_pricing_failed",
			ErrorCode: "pricing_error",
		})
		userShareMinor = 0
	}
	cacheLossMinor, netGainMinor := h.compressionNetGain(prepared, info, price, costPrice, loop.CompressionChargeMinor)
	settlement := &compressionSettlement{
		Billable:            &billable,
		Upstream:            &actual,
		Charge:              charge,
		TokenizerSource:     info.TokenizerSource.String(),
		TokenizerConfidence: info.TokenizerConfidence.String(),
		TokenizerFactor:     info.TokenizerFactor,
		BillingFallback:     info.BillingFallback,
		SavingsTokens:       info.SavingsTokens,
		UserShareTokens:     info.UserShareTokens,
		UserShareMinor:      userShareMinor,
		SummaryCostMinor:    loop.CompressionChargeMinor,
		CacheLossMinor:      cacheLossMinor,
		NetGainMinor:        netGainMinor,
	}
	status := "not_applied"
	if prepared.Applied {
		status = "applied"
	}
	// The console object is attached only when compression actually applied.
	// A nil Accounting keeps the settle plan (and therefore the outbox row and
	// platform JSON) on the pre-compression wire shape.
	if info.Compression != nil && info.Compression.Applied {
		settlement.Accounting = &billing.CompressionAccounting{
			Applied:               true,
			BillingMode:           info.BillingMode,
			Rounds:                info.Compression.Rounds,
			BeforeTokens:          info.Compression.BeforeTokens,
			AfterTokens:           info.Compression.AfterTokens,
			OriginalInputTokens:   info.Compression.BillableInputTokens,
			CompressedInputTokens: info.Compression.UpstreamInputTokens,
			SavedTokens:           info.SavingsTokens,
			UserShareTokens:       info.UserShareTokens,
			UserShareMinor:        userShareMinor,
			SummaryCostMinor:      loop.CompressionChargeMinor,
			CacheLossMinor:        cacheLossMinor,
			NetGainMinor:          netGainMinor,
			UpstreamOutputTokens:  info.Compression.UpstreamOutputTokens,
			CacheReadTokens:       info.Compression.CacheReadTokens,
		}
	}
	loop.Compression = settlement

	saved := billable.Input - actual.Input
	if saved < 0 {
		saved = 0
	}
	h.log(observability.LevelInfo, "context compression accounting", observability.Fields{
		RequestID:                 prepared.RequestID,
		Model:                     prepared.Model,
		Status:                    status,
		BillableInputTokens:       billable.Input,
		UpstreamInputTokens:       actual.Input,
		CompressionRounds:         prepared.Rounds,
		CompressionSavedTokens:    saved,
		BillingMode:               info.BillingMode,
		CompressionStatus:         status,
		TokenizerSource:           settlement.TokenizerSource,
		TokenizerConfidence:       settlement.TokenizerConfidence,
		TokenizerFactor:           settlement.TokenizerFactor,
		BillingFallback:           settlement.BillingFallback,
		PreflightRound:            prepared.PreflightRounds,
		PreflightSavedTokens:      prepared.PreflightSavedTokens,
		CompressionNetGainMinor:   netGainMinor,
		CompressionCacheLossMinor: cacheLossMinor,
	})
	return loop
}

// compressionNetGain prices the counterfactual net gain of one compressed
// request (billing V2 contract §6.2 / plan §4.3):
//
//	saved×cost_input − share×retail_input − summary_cost − cache_loss
//
// The saved cost uses the model's CNY cost input price; the user share uses the
// retail input price. A failed pricing step degrades to 0/0 and is logged, never
// failing the request.
func (h *Handler) compressionNetGain(prepared *engine.Prepared, info *engine.SettleInfo, retailPrice, costPrice pricing.Price, summaryCostMinor int64) (cacheLossMinor, netGainMinor int64) {
	if info == nil {
		return 0, 0
	}
	if info.CacheLossTokens > 0 && costPrice.Input > 0 {
		loss, err := pricing.ComponentCost(info.CacheLossTokens, costPrice.Input)
		if err == nil {
			cacheLossMinor = loss
		}
	}
	gain, err := pricing.ComputeCompressionNetGain(info.SavingsTokens, info.UserShareTokens, retailPrice.Input, costPrice.Input, summaryCostMinor, cacheLossMinor)
	if err != nil {
		h.log(observability.LevelWarn, "context compression net gain pricing failed", observability.Fields{
			RequestID: prepared.RequestID,
			Model:     prepared.Model,
			Status:    "compression_net_gain_failed",
			ErrorCode: "pricing_error",
		})
		return cacheLossMinor, 0
	}
	return cacheLossMinor, gain.NetGainMinor
}

// compressionCacheLossMinor prices the fold's cache-invalidation premium at the
// upstream cost price. It is zero when the fold invalidated no cached prefix.
func compressionCacheLossMinor(info *engine.SettleInfo, costPrice pricing.Price) int64 {
	if info == nil || info.CacheLossTokens <= 0 || costPrice.Input <= 0 {
		return 0
	}
	loss, err := pricing.ComponentCost(info.CacheLossTokens, costPrice.Input)
	if err != nil {
		return 0
	}
	return loss
}

// compressionSavedCostMinor returns the upstream money a fold actually avoided:
// the cost of the uncompressed billable usage minus the cost of what upstream
// really served, both priced at the upstream cost price. Cache reads are priced
// at their own (cheaper) rate, so folding already-cached tokens is not credited
// at the full input price. A negative difference (the fold cost more upstream)
// is reported as zero rather than as a negative saving.
func compressionSavedCostMinor(billable, actual pricing.Usage, costPrice pricing.Price) int64 {
	before, err := pricing.UpstreamCost(billable, costPrice)
	if err != nil {
		return 0
	}
	after, err := pricing.UpstreamCost(actual, costPrice)
	if err != nil {
		return 0
	}
	beforeTotal, err := before.Total()
	if err != nil {
		return 0
	}
	afterTotal, err := after.Total()
	if err != nil {
		return 0
	}
	saved := beforeTotal - afterTotal
	if saved < 0 {
		return 0
	}
	return saved
}

// loopCostPrice returns the CNY cost price selected for the loop's final
// attempt. A zero price means the caller must fall back to the retail price
// (cost defaults to retail).
func loopCostPrice(loop loopResult) pricing.Price {
	if loop.Success != nil {
		return loop.Success.CostPrice
	}
	if loop.Stream != nil {
		return loop.Stream.CostPrice
	}
	return pricing.Price{}
}

// applyCompressionSettlement copies dual-accounting fields into a settle plan.
// A nil settlement leaves the legacy plan untouched. The optional console
// compression object is attached only when compression actually applied; a
// zero/nil Accounting keeps the pre-compression settle wire shape.
func applyCompressionSettlement(plan *billing.SettlePlan, settlement *compressionSettlement) {
	if plan == nil || settlement == nil {
		return
	}
	plan.BillableUsage = settlement.Billable
	plan.UpstreamUsage = settlement.Upstream
	plan.Usage = settlement.Charge
	if settlement.Accounting != nil && settlement.Accounting.Applied {
		plan.Compression = settlement.Accounting
	}
	plan.TokenizerSource = settlement.TokenizerSource
	plan.TokenizerConfidence = settlement.TokenizerConfidence
	plan.TokenizerFactor = settlement.TokenizerFactor
	plan.BillingFallback = settlement.BillingFallback
	plan.CacheLossMinor = settlement.CacheLossMinor
}
