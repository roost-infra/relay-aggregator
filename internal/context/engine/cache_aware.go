package engine

import (
	"encoding/json"
	"math"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// cacheAwareEval is one request's cache-economics decision. Every number is
// content-free so it can be emitted on the observer event.
type cacheAwareEval struct {
	// Skip reports that the request must be forwarded without compression.
	Skip bool
	// Reason is the stable decision code (skip reason or empty when allowed).
	Reason string
	// CompressibleTokens is S: the tokens the kernel says it can fold.
	CompressibleTokens int64
	// SummaryTokens is sigma: the estimated size of the summaries that replace
	// them. The core bounds a summary by MaxSummaryTokens and by
	// MaxCompressionRatio, so the estimate uses the tighter of the two.
	SummaryTokens int64
	// ExpectedSavedTokens is S - sigma, floored at zero (raw tokens).
	ExpectedSavedTokens int64
	// StablePrefixTokens is the byte-stable prefix before the first fold
	// candidate: the system prompt, the client tools and the messages that
	// precede the earliest compressible range. That prefix survives a fold.
	StablePrefixTokens int64
	// MeasuredCacheReadTokens is the previous settled turn's upstream
	// cache_read component (capped by its input_tokens), or 0 when the session
	// has no usage-grade measurement yet.
	MeasuredCacheReadTokens int64
	// InvalidatedPrefixTokens is T: the cached prefix a fold would invalidate
	// and force to be re-read.
	InvalidatedPrefixTokens int64
	// CacheLossTokens is the invalidation premium (w-r)·T in
	// input-token-equivalent units (the cached prefix re-read at input price
	// instead of cache-read price).
	CacheLossTokens int64
	// SummaryCostTokens is q·sigma: the input-token-equivalent cost of writing
	// the summary at the output price.
	SummaryCostTokens int64
	// OneTimeCostUnits is the reference one-time cost
	// (w-r)·T + q·sigma - r·S.
	OneTimeCostUnits float64
	// PerTurnSavingUnits is the reference per-turn saving (S-sigma)·r.
	PerTurnSavingUnits float64
	// ExpectedSavingUnits is PerTurnSavingUnits × ExpectedTurns.
	ExpectedSavingUnits float64
	// BreakevenTurns is the reference n* = max(0,oneTimeCost)/perTurnSaving;
	// negative when undefined.
	BreakevenTurns float64
	// ExpectedTurns is the payback horizon used for the decision.
	ExpectedTurns float64
	// CacheLossRatio is OneTimeCostUnits / ExpectedSavingUnits (0 when the
	// expected saving is zero).
	CacheLossRatio float64
}

// Decision reasons. They are stable identifiers for logs and tests.
const (
	// CacheAwareReasonNoRanges means there is nothing to fold; injecting
	// compression capability could only cost cache without saving tokens.
	CacheAwareReasonNoRanges = "no_compressible_ranges"
	// CacheAwareReasonNoSaving means the estimated summary consumes the whole
	// compressible range.
	CacheAwareReasonNoSaving = "no_saving"
	// CacheAwareReasonBelowMinSaving is the configured absolute floor.
	CacheAwareReasonBelowMinSaving = "below_min_saving"
	// CacheAwareReasonBelowMinSavingRatio is the configured relative floor.
	CacheAwareReasonBelowMinSavingRatio = "below_min_saving_ratio"
	// CacheAwareReasonCacheCost is the negative-economics skip: losing the
	// cached prefix costs at least as much as the fold saves.
	CacheAwareReasonCacheCost = "cache_cost_exceeds_saving"
)

// evaluateCacheAware ports the billion-context cache-economics principle
// (kernel/src/cache-report.ts computeFoldEconomics, #359) into a pre-flight
// gate. The reference formula, in input-token-equivalent units:
//
//	oneTimeCostUnits   = (w-r)·T + q·sigma - r·S
//	perTurnSavingUnits = (S-sigma)·r
//	breakevenTurns     = max(0, oneTimeCostUnits) / perTurnSavingUnits
//
// where S is the compressible mass, sigma the summary estimate, T the
// invalidated cached prefix, and (w, r, q) the price profile. The invalidation
// cost is the (w-r) premium on T (the cached tokens are re-read at the full
// input price), NOT T·r; the summary output cost q·sigma is also charged. The
// gate skips when the one-time cost is not recovered over the configured
// ExpectedTurns horizon.
//
// When there is no usage-grade measurement yet (first turn, or an upstream
// that never reports cache usage), there is no measured cache to lose, so the
// gate stays out of the way and compression remains possible. The gate is
// deliberately conservative about identity: an unresolvable first range start
// counts the whole cached prompt as invalidated rather than guessing a prefix.
func (e *Engine) evaluateCacheAware(req *wire.Request, result core.ProcessResult) cacheAwareEval {
	var eval cacheAwareEval
	if e == nil || req == nil {
		return eval
	}
	ranges := compressibleRanges(result)
	for _, r := range ranges {
		if r.Tokens > 0 {
			eval.CompressibleTokens += r.Tokens
		}
	}
	eval.SummaryTokens = estimateSummaryTokens(eval.CompressibleTokens, len(ranges), e.coreCfg)
	eval.ExpectedSavedTokens = eval.CompressibleTokens - eval.SummaryTokens
	if eval.ExpectedSavedTokens < 0 {
		eval.ExpectedSavedTokens = 0
	}
	eval.StablePrefixTokens = stablePrefixTokens(req, result.Messages, ranges)
	eval.MeasuredCacheReadTokens = measuredCacheReadTokens(result.State)
	eval.InvalidatedPrefixTokens = invalidatedPrefixTokens(eval.MeasuredCacheReadTokens, eval.StablePrefixTokens)

	cfg := e.cacheAware
	price := PriceProfile{
		Write:  cfg.CacheWritePriceRatio,
		Read:   cfg.CacheReadPriceRatio,
		Output: cfg.OutputPriceRatio,
	}.Normalized()
	econ := computeFoldEconomics(FoldEconomicsInput{
		S:             eval.CompressibleTokens,
		Sigma:         eval.SummaryTokens,
		T:             eval.InvalidatedPrefixTokens,
		ExpectedTurns: cfg.ExpectedTurns,
	}, price)
	eval.OneTimeCostUnits = econ.OneTimeCostUnits
	eval.PerTurnSavingUnits = econ.PerTurnSavingUnits
	eval.ExpectedSavingUnits = econ.ExpectedSavingUnits
	eval.BreakevenTurns = econ.BreakevenTurns
	eval.ExpectedTurns = econ.ExpectedTurns

	// The invalidation premium is the cached prefix re-read at the input price
	// instead of the cache-read price: (w-r)·T.
	lossPremium := (price.Write - price.Read) * float64(eval.InvalidatedPrefixTokens)
	if lossPremium < 0 || math.IsNaN(lossPremium) || math.IsInf(lossPremium, 0) {
		lossPremium = 0
	}
	eval.CacheLossTokens = int64(math.Ceil(lossPremium))
	summaryCost := price.Output * float64(eval.SummaryTokens)
	if summaryCost < 0 || math.IsNaN(summaryCost) || math.IsInf(summaryCost, 0) {
		summaryCost = 0
	}
	eval.SummaryCostTokens = int64(math.Ceil(summaryCost))
	if econ.ExpectedSavingUnits > 0 {
		eval.CacheLossRatio = econ.OneTimeCostUnits / econ.ExpectedSavingUnits
	}

	// No usage-grade cache measurement means there is no measured cache to
	// lose. The gate stays out of the way (the first turn of a session, an
	// upstream that never reports cache usage, or a provider without prompt
	// caching), preserving the pre-gate behavior. This is what makes the
	// defaults safe: a skip requires a measured negative, never a guess.
	if eval.MeasuredCacheReadTokens <= 0 {
		return eval
	}
	switch {
	case eval.CompressibleTokens <= 0:
		eval.Skip, eval.Reason = true, CacheAwareReasonNoRanges
	case eval.ExpectedSavedTokens <= 0:
		eval.Skip, eval.Reason = true, CacheAwareReasonNoSaving
	case eval.ExpectedSavedTokens < cfg.MinSavingTokens:
		eval.Skip, eval.Reason = true, CacheAwareReasonBelowMinSaving
	case eval.ExpectedSavedTokens < int64(float64(eval.CompressibleTokens)*cfg.MinSavingRatio):
		eval.Skip, eval.Reason = true, CacheAwareReasonBelowMinSavingRatio
	case econ.ExpectedSavingUnits <= 0:
		eval.Skip, eval.Reason = true, CacheAwareReasonNoSaving
	case econ.OneTimeCostUnits >= econ.ExpectedSavingUnits*cfg.MaxCacheLossRatio:
		// Skip at parity (default MaxCacheLossRatio = 1.0): the fold is only
		// enabled when the one-time cost is clearly recovered by the saving.
		eval.Skip, eval.Reason = true, CacheAwareReasonCacheCost
	}
	return eval
}

// compressibleRanges returns the fold candidates the kernel offered for this
// turn. Nudge ranges are the pre-emergency recommendation; LastRanges is the
// post-emergency view snapshot, used when the nudge path produced none.
func compressibleRanges(result core.ProcessResult) []core.RangeStat {
	if result.Nudge != nil && len(result.Nudge.CompressibleRanges) > 0 {
		return result.Nudge.CompressibleRanges
	}
	return result.State.LastRanges
}

// estimateSummaryTokens bounds the summary cost. The core rejects a summary
// larger than MaxSummaryTokens, and larger than MaxCompressionRatio of the
// source; using the tighter bound is the smallest defensible estimate of what
// the replacement will cost. With both bounds unset there is no known ceiling,
// so the estimate equals the source and the gate cannot claim a saving.
func estimateSummaryTokens(compressible int64, rangeCount int, cfg core.Config) int64 {
	if compressible <= 0 || rangeCount <= 0 {
		return 0
	}
	estimate := compressible
	if cfg.MaxCompressionRatio > 0 {
		if ratio := int64(math.Ceil(float64(compressible) * cfg.MaxCompressionRatio)); ratio < estimate {
			estimate = ratio
		}
	}
	if cfg.MaxSummaryTokens > 0 {
		if summaryCap := int64(rangeCount) * cfg.MaxSummaryTokens; summaryCap < estimate {
			estimate = summaryCap
		}
	}
	if estimate < 0 {
		estimate = 0
	}
	if estimate > compressible {
		estimate = compressible
	}
	return estimate
}

// stablePrefixTokens counts the bytes a fold does NOT rewrite: the client
// system prompt, the client's original tools, and every message before the
// earliest compressible range. It uses the same token estimator the core uses
// for range sizes (core.CountMessageTokens) so the two sides of the decision
// are commensurable.
//
// An unresolvable range start returns 0: the conservative interpretation is
// that the fold begins at the head and the whole measured cache is at risk.
func stablePrefixTokens(req *wire.Request, messages []core.Message, ranges []core.RangeStat) int64 {
	if req == nil || len(ranges) == 0 {
		return 0
	}
	first := -1
	for _, r := range ranges {
		idx, ok := messageIndexByRef(messages, r.StartRef)
		if !ok {
			continue
		}
		if first < 0 || idx < first {
			first = idx
		}
	}
	if first < 0 {
		return 0
	}
	var tokens int64
	for i := 0; i < first && i < len(messages); i++ {
		tokens += core.CountMessageTokens(messages[i])
	}
	tokens += core.EstimateTokens(req.System)
	if len(req.Tools) > 0 {
		if raw, err := json.Marshal(req.Tools); err == nil {
			tokens += core.EstimateTokens(string(raw))
		}
	}
	return tokens
}

// messageIndexByRef resolves a kernel range endpoint against the rendered
// view. The core renders a stable ref on every message, but a range may also
// arrive with a RawID or a canonical message key; all spellings are accepted.
func messageIndexByRef(messages []core.Message, ref string) (int, bool) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return 0, false
	}
	for i, msg := range messages {
		if msg.Ref == ref || msg.RawID == ref || core.MessageKey(msg) == ref {
			return i, true
		}
	}
	return 0, false
}

// measuredCacheReadTokens returns the cache_read measurement the trigger
// persisted on the last settled turn. State.Nudge.LastCacheReadTokens is the
// authoritative record (billion-context stamped cache ledger); State.Usage is
// the legacy fallback so a v2 state decoded by this build still reports a
// measurement. The value is capped by the settled input_tokens: a provider can
// never report more cached tokens than the request it priced. Without a
// usage-grade measurement the gate sees zero and allows compression.
func measuredCacheReadTokens(state core.State) int64 {
	read := state.Nudge.LastCacheReadTokens
	if read <= 0 && state.Usage != nil {
		read = state.Usage.CacheReadTokens
	}
	if read <= 0 {
		return 0
	}
	input := int64(0)
	if state.Usage != nil {
		input = state.Usage.InputTokens
	}
	if input > 0 && read > input {
		read = input
	}
	if read < 0 {
		return 0
	}
	return read
}

// invalidatedPrefixTokens is the measured cached prefix that sits after the
// retained stable prefix and would therefore be re-paid after a fold.
func invalidatedPrefixTokens(cacheRead, stablePrefix int64) int64 {
	if cacheRead <= 0 {
		return 0
	}
	invalidated := cacheRead - stablePrefix
	if invalidated < 0 {
		return 0
	}
	if invalidated > cacheRead {
		return cacheRead
	}
	return invalidated
}

// observeCacheAware emits the gate's decision and metrics. It is emitted for
// both outcomes so a ledger can compare allowed and skipped requests.
func (e *Engine) observeCacheAware(p *Prepared, eval cacheAwareEval) {
	if e == nil || p == nil {
		return
	}
	event := Event{
		Kind:                    EventPrepared,
		Protocol:                string(p.Protocol),
		Model:                   p.Model,
		RequestID:               p.RequestID,
		SessionRef:              sessionRef(p.SessionKey),
		CacheAwareEvaluated:     true,
		CacheAwareSkip:          eval.Skip,
		CacheAwareReason:        eval.Reason,
		CompressibleTokens:      eval.CompressibleTokens,
		SummaryEstimateTokens:   eval.SummaryTokens,
		ExpectedSavedTokens:     eval.ExpectedSavedTokens,
		StablePrefixTokens:      eval.StablePrefixTokens,
		InvalidatedPrefixTokens: eval.InvalidatedPrefixTokens,
		CacheReadMeterTokens:    eval.MeasuredCacheReadTokens,
		CacheLossTokens:         eval.CacheLossTokens,
		CacheLossRatio:          eval.CacheLossRatio,
		SummaryCostTokens:       eval.SummaryCostTokens,
		OneTimeCostUnits:        eval.OneTimeCostUnits,
		PerTurnSavingUnits:      eval.PerTurnSavingUnits,
		ExpectedSavingUnits:     eval.ExpectedSavingUnits,
		BreakevenTurns:          eval.BreakevenTurns,
		ExpectedTurns:           eval.ExpectedTurns,
		Result:                  "cache_aware_allow",
	}
	if eval.Skip {
		event.Result = "cache_aware_skip"
		event.Error = eval.Reason
	}
	e.observe(event)
}
