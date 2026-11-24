package engine

// Proactive pre-forward compression ("preflight"), ported from
// billion-context src/preflight.ts preflightCompress.
//
// The relay's regular compression lane is reactive: the model must call the
// compress tool after a nudge. That is too rare and too small to hold a long
// session under the window (a measured 100k/50-turn A/B folded almost nothing
// and cost +30% because cache broke anyway). Preflight is the proactive lane:
// when the estimated payload crosses the model window's soft target, the relay
// itself selects the highest-payoff viable ranges and folds them in the
// background before forwarding, repeating rounds until the payload is under
// target or no round pays.
//
// Faithful to the reference:
//   - trigger: estimated payload vs the effective window; only over the target
//     (default 75%), never every turn;
//   - viable ranges only (min tokens, resolvable/dead refs excluded,
//     protected/recent zone excluded), largest-first outside the recent zone;
//   - ONE summary call per round covering several disjoint ranges, not one call
//     per range;
//   - apply returned per-range summaries atomically, discard on failure
//     (fail-open: the caller forwards the raw or best-effort body);
//   - re-render the outbound body from the folded view, preserving the stable
//     prefix/cache marks and the tool/doctrine surface; the summary exchange
//     never reaches the client.
//
// Cache protection is the relay-specific addition: a fold rewrites every byte
// after its start point, so it invalidates the cached prefix from there. The
// selection therefore
//   - prefers ranges whose start is at/after the last cache breakpoint (no
//     invalidated prefix at all),
//   - otherwise only folds a cached-prefix-rewriting range when the saved
//     tokens clear the invalidation cost under the same computeFoldEconomics
//     model the cache-aware gate uses,
//   - and always keeps the client system anchor and the cache_control mark plan
//     byte-stable, so the part of the prefix before the earliest fold survives.
//
// The hard wall (default 95%) overrides the cache preference: an over-window
// payload is not forwardable, so availability wins and the relay folds
// cache-breaking ranges too (recent-zone protection is relaxed first, hard
// protected tool groups stay excluded).
//
// Preflight is disabled unless context_compression.preflight.enabled is set, so
// production behavior is unchanged by default.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// Preflight sentinel errors. Every one means "do not fold this round"; callers
// treat them as fail-open and forward the current body.
var (
	// ErrNoPreflight reports that no preflight plan is pending (the payload is
	// under target, nothing viable remains, or preflight is disabled).
	ErrNoPreflight = errors.New("engine: no preflight plan is pending")
	// ErrEmptyPreflight reports that no usable summary was returned.
	ErrEmptyPreflight = errors.New("engine: preflight returned no usable summary")
)

// PreflightReason codes are stable, content-free identifiers for logs/tests.
const (
	PreflightReasonDisabled      = "preflight_disabled"
	PreflightReasonUnderTarget   = "under_target"
	PreflightReasonNoWindow      = "no_context_window"
	PreflightReasonNoRanges      = "no_viable_ranges"
	PreflightReasonCacheCost     = "cache_cost_exceeds_saving"
	PreflightReasonRoundBudget   = "round_budget_exhausted"
	PreflightReasonGainTooSmall  = "gain_below_min_gain"
	PreflightReasonSummarizeFail = "summary_failed"
	// PreflightReasonBelowMinRange reports that every viable range is below
	// min_compress_range_chars (5000 chars by default).
	PreflightReasonBelowMinRange = "below_min_compress_range"
	// PreflightReasonApplied is stamped on the turn's trigger/nudge when a fold
	// already happened proactively: the reactive nudge is suppressed for the
	// rest of the turn so preflight and nudge never double-fire.
	PreflightReasonApplied = "preflight_applied"
)

// PreflightMarker opens the ephemeral summary prompt. The marker is host-owned
// (like DirectiveMarker) and exists so a live log can identify the request
// without reading prompt content.
const PreflightMarker = "[roost-preflight-compress]"

// PreflightRange is one selected range of a preflight plan.
type PreflightRange struct {
	// StartRef and EndRef are the kernel's stable message refs.
	StartRef string
	EndRef   string
	// Tokens is the range's raw source mass (kernel range.tokens).
	Tokens int64
	// Chars is the range's raw character count (the unit of
	// min_compress_range_chars; 5000 by default).
	Chars    int64
	Messages int
	// ToolRatio is the share of tool-call/tool-result messages.
	ToolRatio float64
	// CacheSafe reports that folding this range starts at or after the last
	// cache breakpoint, so the cached prefix stays byte-identical.
	CacheSafe bool
	// InvalidatedTokens is T: cached prefix tokens rewritten (and therefore
	// re-read at the input price) by folding this range.
	InvalidatedTokens int64
	// ExpectedSavedTokens is the raw saving this range is expected to produce
	// (range mass minus the bounded summary estimate).
	ExpectedSavedTokens int64
}

// PreflightPlan is one round's preflight plan handed to the gateway. The
// gateway performs one non-streaming upstream call with RequestBody, parses the
// summaries and calls ApplyPreflight.
type PreflightPlan struct {
	// Ranges are the disjoint ranges this round folds, largest-first outside
	// the recent zone.
	Ranges []PreflightRange
	// PayloadTokens is the estimated payload before this round; TargetTokens
	// and WallTokens are the window bands it is measured against.
	PayloadTokens int64
	TargetTokens  int64
	WallTokens    int64
	// Round is the 1-based round number and MaxRounds the per-request budget.
	Round     int
	MaxRounds int
	// Hard reports that the payload reached the wall band: the round may fold
	// cache-breaking ranges (availability wins over cache).
	Hard bool
	// Relaxed reports that the recent-zone soft protection was relaxed for this
	// round (the hard-protected tool groups stay excluded).
	Relaxed bool
	// RequestBody is the non-streaming summary request body. It carries the
	// same conversation (with message refs) plus the explicit range list, no
	// tools, and a bounded output budget. When the external summary provider is
	// enabled it is rendered for that provider's protocol/model.
	RequestBody []byte
	// MainRequestBody is the main-protocol/client-model variant of
	// RequestBody. It is populated only when an external provider is enabled
	// and fallback_to_main is on, so a fallback retry never sends the external
	// provider's model or wire shape to the main upstream.
	MainRequestBody []byte
	// SummaryMaxTokens is the request's output budget.
	SummaryMaxTokens int64
	// ExpectedSavingTokens is the round's expected raw saving.
	ExpectedSavingTokens int64
	// CacheSafe/CacheBreaking count the selected ranges by cache posture.
	CacheSafe     int
	CacheBreaking int
	// InvalidatedTokens is T for the round: the cached prefix the earliest
	// selected fold rewrites.
	InvalidatedTokens int64
}

// PreflightOutcome reports one applied round.
type PreflightOutcome struct {
	Applied       bool
	Round         int
	Ranges        int
	PayloadBefore int64
	PayloadAfter  int64
	SavedTokens   int64
	TargetTokens  int64
	// NeedsAnotherRound reports that the payload is still over target, the
	// round gained at least MinGainTokens, and the round budget is not spent.
	NeedsAnotherRound bool
}

// preflightCandidate is one viable range plus its cache geometry.
type preflightCandidate struct {
	stat        core.RangeStat
	startIdx    int
	endIdx      int
	chars       int64
	cacheSafe   bool
	invalidated int64
	expected    int64
}

// preflightWireOverhead returns the token estimate the payload gate adds to the
// message view: the forwarded system (the sticky anchor when one exists) plus
// the advertised tool definitions. It is memoized on the Prepared value.
func (e *Engine) preflightWireOverhead(p *Prepared) int64 {
	if p == nil || p.Request == nil {
		return 0
	}
	if p.preflightOverheadReady {
		return p.preflightOverhead
	}
	systemText := p.Request.System
	if p.AnchoredSystem != nil {
		if anchored := wire.SystemTextValue(p.AnchoredSystem.Value); core.EstimateTokens(anchored) > core.EstimateTokens(systemText) {
			systemText = anchored
		}
	}
	total := core.EstimateTokens(systemText)
	tools := p.Request.Tools
	if p.render != nil && len(p.render.tools) > 0 {
		tools = p.render.tools
	}
	if len(tools) > 0 {
		if raw, err := json.Marshal(tools); err == nil {
			total += core.EstimateTokens(string(raw))
		}
	}
	p.preflightOverhead = total
	p.preflightOverheadReady = true
	return total
}

// PreflightPayloadTokens returns the estimated outbound payload in tokens: the
// raw (uncalibrated) message view plus the wire overhead. It is the number the
// target/wall bands are compared against. The billing calibration factor is
// deliberately NOT applied: a default prior before any real measurement would
// under-size the payload against a window expressed in provider tokens.
func (e *Engine) PreflightPayloadTokens(p *Prepared) int64 {
	if p == nil {
		return 0
	}
	payload := p.RawContextTokens
	if payload <= 0 {
		payload = p.ContextTokens
	}
	if payload <= 0 {
		payload = p.BillableInputTokens
	}
	if payload < 0 {
		payload = 0
	}
	return payload + e.preflightWireOverhead(p)
}

// preflightWindowBands resolves the window and its target/wall tokens.
func (e *Engine) preflightWindowBands(p *Prepared) (window, target, wall int64, ok bool) {
	if p == nil {
		return 0, 0, 0, false
	}
	window = p.ContextWindow
	if window <= 0 {
		window = e.coreCfg.ContextWindow
	}
	if window <= 0 {
		return 0, 0, 0, false
	}
	target = int64(math.Round(float64(window) * e.preflight.TargetPct))
	if p.targetReductionPercent > 0 {
		target = (p.RawInputTokens*int64(100-p.targetReductionPercent) + 99) / 100
	}
	wall = int64(math.Round(float64(window) * e.preflight.WallPct))
	if target < 1 {
		target = 1
	}
	if wall < target {
		wall = target
	}
	return window, target, wall, true
}

// PreflightPlan returns this request's next preflight round, or nil when the
// request must be forwarded as-is. It never mutates state or performs IO; the
// gateway calls it once per round.
func (e *Engine) PreflightPlan(p *Prepared) *PreflightPlan {
	if e == nil || !e.preflight.Enabled || p == nil || p.Shadow || p.Request == nil {
		return nil
	}
	_, target, wall, ok := e.preflightWindowBands(p)
	if !ok {
		return nil
	}
	payload := e.PreflightPayloadTokens(p)
	if payload <= target {
		return nil
	}
	if p.preflightRound >= e.preflight.MaxRounds {
		e.observePreflight(p, Event{
			Result:                 "preflight_skip",
			Error:                  PreflightReasonRoundBudget,
			PreflightEvaluated:     true,
			PreflightRound:         p.preflightRound,
			PreflightPayloadTokens: payload,
			PreflightTargetTokens:  target,
			PreflightResult:        PreflightReasonRoundBudget,
			PreflightSummaryTokens: 0,
		})
		return nil
	}
	hard := payload >= wall

	candidates, belowMin := e.preflightCandidates(p, false)
	relaxed := false
	if len(candidates) == 0 && hard {
		// Nothing foldable outside the protected recent zone and the payload is
		// already past the wall: relax the soft zone (oldest-first within it).
		// Hard-protected tool groups and the pinned first user stay excluded.
		var relaxedBelowMin int
		candidates, relaxedBelowMin = e.preflightCandidates(p, true)
		relaxed = len(candidates) > 0
		belowMin = relaxedBelowMin
	}
	if len(candidates) == 0 {
		reason := PreflightReasonNoRanges
		if belowMin > 0 {
			// Ranges exist but every one is below min_compress_range_chars:
			// never fold them (a summary call on a tiny span is pure cost).
			reason = PreflightReasonBelowMinRange
		}
		e.observePreflight(p, Event{
			Result:                 "preflight_skip",
			Error:                  reason,
			PreflightEvaluated:     true,
			PreflightRound:         p.preflightRound,
			PreflightPayloadTokens: payload,
			PreflightTargetTokens:  target,
			PreflightResult:        reason,
		})
		return nil
	}

	selected, cacheBreaking, invalidated := e.selectPreflightRanges(p, candidates, hard)
	if len(selected) == 0 {
		e.observePreflight(p, Event{
			Result:                 "preflight_skip",
			Error:                  PreflightReasonCacheCost,
			PreflightEvaluated:     true,
			PreflightRound:         p.preflightRound,
			PreflightPayloadTokens: payload,
			PreflightTargetTokens:  target,
			PreflightResult:        PreflightReasonCacheCost,
		})
		return nil
	}

	plan := &PreflightPlan{
		Ranges:               make([]PreflightRange, 0, len(selected)),
		PayloadTokens:        payload,
		TargetTokens:         target,
		WallTokens:           wall,
		Round:                p.preflightRound + 1,
		MaxRounds:            e.preflight.MaxRounds,
		Hard:                 hard,
		Relaxed:              relaxed,
		CacheBreaking:        cacheBreaking,
		InvalidatedTokens:    invalidated,
		SummaryMaxTokens:     e.preflightSummaryBudget(len(selected)),
		ExpectedSavingTokens: 0,
	}
	for _, c := range selected {
		if c.cacheSafe {
			plan.CacheSafe++
		}
		plan.ExpectedSavingTokens += c.expected
		plan.Ranges = append(plan.Ranges, PreflightRange{
			StartRef:            c.stat.StartRef,
			EndRef:              c.stat.EndRef,
			Tokens:              c.stat.Tokens,
			Chars:               c.chars,
			Messages:            c.stat.Messages,
			ToolRatio:           c.stat.ToolRatio,
			CacheSafe:           c.cacheSafe,
			InvalidatedTokens:   c.invalidated,
			ExpectedSavedTokens: c.expected,
		})
	}
	external := e != nil && e.preflight.SummaryProvider.Enabled
	body, err := e.preflightRequestBodyFor(p, plan, external)
	if err != nil {
		e.observePreflight(p, Event{
			Result:                 "preflight_skip",
			Error:                  PreflightReasonSummarizeFail,
			PreflightEvaluated:     true,
			PreflightRound:         p.preflightRound,
			PreflightPayloadTokens: payload,
			PreflightTargetTokens:  target,
			PreflightResult:        "render_failed",
		})
		return nil
	}
	plan.RequestBody = body
	if external && e.preflight.SummaryProvider.FallbackToMain {
		// Prepare the main-protocol/client-model body now so the gateway's
		// fallback retry cannot accidentally send the external provider's model
		// or wire shape to the main upstream.
		if mainBody, mainErr := e.preflightRequestBodyFor(p, plan, false); mainErr == nil {
			plan.MainRequestBody = mainBody
		}
	}
	e.observePreflight(p, Event{
		Result:                   "preflight_plan",
		PreflightEvaluated:       true,
		PreflightRound:           plan.Round,
		PreflightRanges:          len(plan.Ranges),
		PreflightPayloadTokens:   payload,
		PreflightTargetTokens:    target,
		PreflightCacheSafe:       plan.CacheSafe,
		PreflightCacheBreaking:   plan.CacheBreaking,
		PreflightInvalidated:     invalidated,
		PreflightSummaryTokens:   plan.SummaryMaxTokens,
		PreflightEstimatedSaving: plan.ExpectedSavingTokens,
		PreflightResult:          "plan",
	})
	return plan
}

// PreflightRequestBody returns the summary request body for a plan. It exists
// for callers that prefer to build the body lazily; PreflightPlan already fills
// plan.RequestBody.
func (e *Engine) PreflightRequestBody(p *Prepared, plan *PreflightPlan) ([]byte, error) {
	if plan == nil {
		return nil, ErrNoPreflight
	}
	if len(plan.RequestBody) > 0 {
		return plan.RequestBody, nil
	}
	return e.preflightRequestBody(p, plan)
}

// preflightSummaryBudget sizes one round's output budget: enough for one
// bounded summary per selected range, floored and capped.
func (e *Engine) preflightSummaryBudget(ranges int) int64 {
	if ranges < 1 {
		ranges = 1
	}
	perRange := e.coreCfg.MaxSummaryTokens
	if perRange <= 0 {
		perRange = 1024
	}
	budget := perRange * int64(ranges)
	if budget < PreflightSummaryTokensFloor {
		budget = PreflightSummaryTokensFloor
	}
	if budget > PreflightSummaryTokensCeiling {
		budget = PreflightSummaryTokensCeiling
	}
	return budget
}

// preflightCandidates builds the viable, resolvable range list for one round.
// relaxRecent re-runs the kernel pipeline with the soft recent-zone protection
// disabled, mirroring the reference's #330 relax probe.
// It returns the candidates and the number of viable ranges it rejected for
// being below min_compress_range_chars, so the caller can report that specific
// skip reason instead of a generic "no viable ranges".
func (e *Engine) preflightCandidates(p *Prepared, relaxRecent bool) ([]preflightCandidate, int) {
	if p == nil || len(p.WorkingMessages) == 0 {
		return nil, 0
	}
	ranges := e.preflightRangeStats(p, relaxRecent)
	if len(ranges) == 0 {
		return nil, 0
	}
	cachedTokens := measuredCacheReadTokens(p.State)
	markEnd := e.preflightCachedPrefixEnd(p)
	overhead := e.preflightWireOverhead(p)

	out := make([]preflightCandidate, 0, len(ranges))
	belowMin := 0
	seen := make(map[string]bool, len(ranges))
	for _, stat := range ranges {
		startRef := strings.TrimSpace(stat.StartRef)
		endRef := strings.TrimSpace(stat.EndRef)
		if startRef == "" || endRef == "" || stat.Tokens <= 0 {
			continue
		}
		key := startRef + ":" + endRef
		if seen[key] {
			continue
		}
		// Dead refs (tombstoned by a compaction archive) can never fold; the
		// resolver check also rejects ranges whose endpoints left the view.
		if isDeadRef(p.State, startRef) || isDeadRef(p.State, endRef) {
			continue
		}
		startIdx, endIdx, err := e.kernel.ResolveBoundaries(startRef, endRef, p.WorkingMessages, p.State)
		if err != nil || startIdx < 0 || endIdx < startIdx || endIdx >= len(p.WorkingMessages) {
			continue
		}
		// The character floor is measured on the REAL span text, not on the
		// token estimate: a fold below it is not worth a summary call (and the
		// reference's apply side rejects it). Ranges from older persisted
		// states may lack Chars, so it is derived from the resolved span.
		chars := stat.Chars
		if chars <= 0 {
			chars = rangeChars(p.WorkingMessages[startIdx : endIdx+1])
		}
		if e.coreCfg.MinCompressRangeChars > 0 && chars < e.coreCfg.MinCompressRangeChars {
			belowMin++
			continue
		}
		seen[key] = true

		candidate := preflightCandidate{stat: stat, startIdx: startIdx, endIdx: endIdx, chars: chars}
		candidate.expected = stat.Tokens - estimateSummaryTokens(stat.Tokens, 1, e.coreCfg)
		if candidate.expected < 0 {
			candidate.expected = 0
		}
		// T is the cached prefix AFTER the fold start that the rewrite forces
		// back through the provider. A start at/after the last cache breakpoint
		// leaves the cached prefix untouched (cache-safe). A provider with a
		// measured cache but no explicit breakpoint (automatic prefix caching)
		// is treated conservatively: the cached prefix covers the whole view,
		// because the real boundary is unknown.
		if cachedTokens > 0 && startIdx < markEnd {
			candidate.invalidated = cachedTokens - tokensBeforeIndex(p.WorkingMessages, startIdx, overhead)
			if candidate.invalidated < 0 {
				candidate.invalidated = 0
			}
			if candidate.invalidated > cachedTokens {
				candidate.invalidated = cachedTokens
			}
			candidate.cacheSafe = candidate.invalidated == 0
		} else {
			candidate.cacheSafe = true
		}
		out = append(out, candidate)
	}
	return out, belowMin
}

// preflightRangeStats returns the kernel's compressible ranges for this view,
// optionally with the soft recent-zone protection relaxed.
func (e *Engine) preflightRangeStats(p *Prepared, relaxRecent bool) []core.RangeStat {
	if !relaxRecent {
		if p.Nudge != nil && len(p.Nudge.CompressibleRanges) > 0 {
			return core.ViableRanges(p.Nudge.CompressibleRanges)
		}
		return core.ViableRanges(p.State.LastRanges)
	}
	cfg := e.coreCfg
	cfg.PreserveRecentMessages = 0
	cfg.PreserveRecentTokens = 0
	result := e.kernel.ProcessTurn(p.WorkingMessages, p.State, cfg, p.DecisionTokens)
	if result.Nudge == nil {
		return nil
	}
	return core.ViableRanges(result.Nudge.CompressibleRanges)
}

// preflightCachedPrefixEnd returns the message index of the last cache
// breakpoint currently present in the view. It is the boundary a fold must start
// at or after to leave the cached prefix untouched. When the view carries no
// breakpoint but the provider reported cached tokens (automatic prefix
// caching), the cached prefix is assumed to cover the whole view and len is
// returned — the conservative interpretation, never a guess that a rewrite is
// free.
func (e *Engine) preflightCachedPrefixEnd(p *Prepared) int {
	if p == nil {
		return 0
	}
	keys := make(map[string]bool, len(p.State.CacheMarks)+len(p.CacheMarks))
	for _, key := range p.State.CacheMarks {
		keys[key] = true
	}
	for key := range p.CacheMarks {
		keys[key] = true
	}
	if len(keys) == 0 {
		return len(p.WorkingMessages)
	}
	last := 0
	for i, msg := range p.WorkingMessages {
		if keys[core.MessageKey(msg)] {
			last = i + 1
		}
	}
	if last == 0 {
		// Every mark refers to a message that left the view (for example the
		// whole marked prefix was folded earlier). Treat the cache as covering
		// the view rather than as free to rewrite.
		return len(p.WorkingMessages)
	}
	return last
}

// selectPreflightRanges orders candidates largest-first (cache-safe first) and
// trims them to one round's batch. In the soft band only rounds whose expected
// saving clears the invalidation cost are returned; in the hard band cache
// economics is reported but availability wins.
func (e *Engine) selectPreflightRanges(p *Prepared, candidates []preflightCandidate, hard bool) (selected []preflightCandidate, cacheBreaking int, invalidated int64) {
	sort.SliceStable(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		if left.cacheSafe != right.cacheSafe {
			return left.cacheSafe
		}
		if left.stat.Tokens != right.stat.Tokens {
			return left.stat.Tokens > right.stat.Tokens
		}
		return left.startIdx < right.startIdx
	})

	batch := e.preflight.BatchRanges
	if batch < 1 {
		batch = 1
	}
	// Stop selecting ranges after their estimated savings reach the requested budget.
	var expected int64
	var budget int64
	if p.targetReductionPercent > 0 {
		_, target, _, _ := e.preflightWindowBands(p)
		budget = e.PreflightPayloadTokens(p) - target
	}
	// Cache-safe ranges never invalidate the cached prefix: take the largest
	// ones first.
	for _, candidate := range candidates {
		if len(selected) >= batch || (budget > 0 && expected >= budget) {
			break
		}
		if candidate.cacheSafe && (budget == 0 || expected+candidate.expected <= budget) {
			selected = append(selected, candidate)
			expected += candidate.expected
		}
	}
	// Cache-breaking ranges are admitted only when the round's aggregate
	// economics clears the invalidation premium (soft band), or unconditionally
	// in the hard band (the payload is not forwardable otherwise).
	for _, candidate := range candidates {
		if len(selected) >= batch || (budget > 0 && expected >= budget) {
			break
		}
		if candidate.cacheSafe || (budget > 0 && expected+candidate.expected > budget) {
			continue
		}
		trial := append(append([]preflightCandidate(nil), selected...), candidate)
		if !hard && !e.preflightRoundPays(trial) {
			continue
		}
		selected = trial
		expected += candidate.expected
	}
	if len(selected) == 0 {
		return nil, 0, 0
	}
	totalInvalidated := int64(0)
	for _, candidate := range selected {
		if candidate.cacheSafe {
			continue
		}
		cacheBreaking++
		if candidate.invalidated > totalInvalidated {
			totalInvalidated = candidate.invalidated
		}
	}
	if !hard && !e.preflightRoundPays(selected) {
		return nil, 0, 0
	}
	return selected, cacheBreaking, totalInvalidated
}

// preflightRoundPays reports whether one round's expected raw saving clears the
// cached-prefix invalidation cost. A cache-safe round always pays (nothing is
// invalidated). For cache-breaking rounds the one-time invalidation premium is
// (w-r)·T in input-token-equivalent units — the cached tokens the rewrite
// forces back through the provider at the input price instead of the cache-read
// price — and the round is admitted only when the raw tokens it removes are at
// least that large. This is the requirement's "saved tokens must clear the
// cache-loss cost" rule, deliberately not the multi-turn payback horizon the
// nudge gate uses: preflight exists to keep an over-target session under the
// window, so a one-time break-even is already worth it.
func (e *Engine) preflightRoundPays(selected []preflightCandidate) bool {
	if len(selected) == 0 {
		return false
	}
	var saved, invalidated int64
	for _, candidate := range selected {
		saved += candidate.expected
		if !candidate.cacheSafe && candidate.invalidated > invalidated {
			invalidated = candidate.invalidated
		}
	}
	if saved <= 0 {
		return false
	}
	if invalidated <= 0 {
		return true
	}
	cfg := e.cacheAware
	price := PriceProfile{
		Write:  cfg.CacheWritePriceRatio,
		Read:   cfg.CacheReadPriceRatio,
		Output: cfg.OutputPriceRatio,
	}.Normalized()
	premium := (price.Write - price.Read) * float64(invalidated)
	if premium <= 0 || math.IsNaN(premium) || math.IsInf(premium, 0) {
		return true
	}
	return float64(saved) >= premium
}

// preflightRequestBody renders the summary body for the engine's configured
// summary lane: the external provider body when one is enabled, otherwise the
// main-upstream body.
func (e *Engine) preflightRequestBody(p *Prepared, plan *PreflightPlan) ([]byte, error) {
	return e.preflightRequestBodyFor(p, plan, e != nil && e.preflight.SummaryProvider.Enabled)
}

// preflightRequestBodyFor renders the non-streaming summary call: the same
// conversation with every message ref-tagged, plus the explicit range list as
// one ephemeral trailing user turn, no tools and a bounded output budget. When
// the payload is already past the wall the conversation itself may be
// unforwardable, so the request switches to the selected span contents only.
//
// When external is true the body is rendered for the configured external
// provider's wire protocol and model. A synthetic base request is used so
// client-scoped fields (model, metadata, cache keys, vendor extensions) never
// leave the relay for the external summary service. external=false always
// renders the main-upstream body, which the fallback retry needs.
func (e *Engine) preflightRequestBodyFor(p *Prepared, plan *PreflightPlan, external bool) ([]byte, error) {
	if p == nil || p.Request == nil || plan == nil {
		return nil, ErrNoPreflight
	}
	// Past the wall the conversation itself may not fit the summary call, so
	// only the selected span contents are sent. Either way it stays ONE call.
	spanOnly := plan.PayloadTokens >= plan.WallTokens
	prompt := preflightSummaryPrompt(plan, spanOnly)

	target := p.Protocol
	request := p.Request
	opts := wire.RenderOptions{NudgeText: prompt}
	modelOverride := ""
	if external {
		provider := e.preflight.SummaryProvider
		target = provider.CoreProtocol()
		modelOverride = provider.Model
		request = &wire.Request{
			Protocol:    target,
			Model:       provider.Model,
			MaxTokens:   plan.SummaryMaxTokens,
			System:      p.Request.System,
			SystemValue: p.Request.SystemValue,
		}
	} else if p.Protocol == core.ProtocolAnthropic {
		opts.StableSystem = p.AnchoredSystem
		opts.SystemNotes = append([]string(nil), p.TailNotes...)
		opts.CacheMarks = p.CacheMarks
		opts.CacheSystem = p.StampSystemCacheControl
		opts.NudgePlacement = wire.TailBeforeTrailingSystemRun
	}
	adapter, err := wire.NewAdapter(target)
	if err != nil {
		return nil, err
	}
	messages := preflightConversationMessages(p, plan)
	if spanOnly {
		messages = e.preflightSpanMessages(p, plan)
	}
	body, err := adapter.RenderRequest(request, messages, opts)
	if err != nil {
		return nil, fmt.Errorf("engine: render preflight summary request: %w", err)
	}
	return patchPreflightSummaryBody(body, target, plan.SummaryMaxTokens, modelOverride)
}

// preflightConversationMessages returns the current working view with a ref tag
// on every message, so the model can map the requested spans onto the
// conversation unambiguously (assistant messages carry no textual ref
// otherwise).
func preflightConversationMessages(p *Prepared, plan *PreflightPlan) []core.Message {
	messages := make([]core.Message, 0, len(p.WorkingMessages))
	for _, msg := range p.WorkingMessages {
		copied := msg
		if ref := strings.TrimSpace(msg.Ref); ref != "" {
			copied.Text = tagPreflightRef(msg.Text, ref)
		}
		messages = append(messages, copied)
	}
	return messages
}

// preflightSpanMessages renders only the selected spans. It is the wall-band
// fallback: the summary call must itself fit the window even when the full
// conversation does not.
func (e *Engine) preflightSpanMessages(p *Prepared, plan *PreflightPlan) []core.Message {
	var b strings.Builder
	for i := range plan.Ranges {
		span := plan.Ranges[i]
		fmt.Fprintf(&b, "=== span %d: %s\u2013%s (%d messages, ~%d tokens) ===\n",
			i+1, span.StartRef, span.EndRef, span.Messages, span.Tokens)
		start, end, err := e.kernel.ResolveBoundaries(span.StartRef, span.EndRef, p.WorkingMessages, p.State)
		if err != nil || start < 0 || end < start {
			continue
		}
		for idx := start; idx <= end && idx < len(p.WorkingMessages); idx++ {
			msg := p.WorkingMessages[idx]
			label := msg.Role
			switch {
			case strings.EqualFold(msg.ContentType, "tool-call"):
				label = "assistant tool-call " + msg.ToolName
			case strings.EqualFold(msg.ContentType, "tool-result"):
				label = "tool result " + msg.ToolName
			case strings.EqualFold(msg.ContentType, "reasoning"):
				label = "assistant reasoning"
			}
			text := msg.Text
			if ref := strings.TrimSpace(msg.Ref); ref != "" {
				text = tagPreflightRef(text, ref)
			}
			fmt.Fprintf(&b, "[%s] %s\n", label, text)
		}
		b.WriteString("\n")
	}
	return []core.Message{{Role: "user", ContentType: "text", Text: b.String()}}
}

// tagPreflightRef strips the message's own leading ref tag and re-adds it, so
// the summary conversation is idempotent.
func tagPreflightRef(text, ref string) string {
	tag := "[ref=" + ref + "]"
	if strings.HasPrefix(text, "[ref=") {
		if end := strings.IndexByte(text, ']'); end >= 0 {
			inside := text[len("[ref="):end]
			if strings.EqualFold(strings.TrimSpace(inside), ref) {
				rest := strings.TrimLeft(text[end+1:], "\n ")
				if rest == "" {
					return tag
				}
				return tag + " " + rest
			}
		}
	}
	if text == "" {
		return tag
	}
	return tag + " " + text
}

// preflightSummaryPrompt builds the explicit range-list instruction.
func preflightSummaryPrompt(plan *PreflightPlan, spanOnly bool) string {
	var b strings.Builder
	b.WriteString(PreflightMarker + " Proactive compression \u2014 answer ONLY this. Do not continue the task and do not call any tools.\n\n")
	if spanOnly {
		b.WriteString("The span contents are provided below, each message prefixed with its stable [ref=mNNNNN] tag. ")
	} else {
		b.WriteString("The conversation above carries a stable [ref=mNNNNN] tag on every message. ")
	}
	b.WriteString("The session context exceeds the model's window, so the spans listed below must be replaced by self-contained summaries now.\n\n")
	b.WriteString("Rules:\n")
	b.WriteString("- A summary is the only surviving record of its span: a later reader must be able to continue without reopening the originals.\n")
	b.WriteString("- Preserve exact file paths with line numbers, function/type/command signatures, exact error text, decisions and their reasons, versions, config keys and still-open objectives.\n")
	for _, rule := range append(append([]string{}, core.KeepRules...), core.DropRules...) {
		rule = strings.TrimSpace(rule)
		if rule == "" {
			continue
		}
		b.WriteString("- " + rule + "\n")
	}
	b.WriteString("- Each summary must be far shorter than its span, and written in the conversation's primary language.\n")
	b.WriteString("- Never invent a reference.\n\n")
	b.WriteString("Output ONLY one JSON object, nothing else (no prose, no code fence):\n")
	b.WriteString(`{"summaries":[{"start_ref":"mNNNNN","end_ref":"mNNNNN","summary":"...","topic":"short topic"}]}`)
	b.WriteString("\nOne entry per span, using exactly the start_ref/end_ref pairs shown. Order does not matter.\n\n")
	b.WriteString("Spans to summarize:\n")
	for i, span := range plan.Ranges {
		shape := "mixed content"
		switch {
		case span.ToolRatio >= 0.66:
			shape = "mostly tool output"
		case span.ToolRatio <= 0.33:
			shape = "mostly conversation text"
		}
		fmt.Fprintf(&b, "%d. %s\u2013%s \u2014 %d messages, about %d tokens, %s\n",
			i+1, span.StartRef, span.EndRef, span.Messages, span.Tokens, shape)
	}
	return b.String()
}

// patchPreflightSummaryBody forces the side request to be non-streaming,
// removes the tool surface (and reasoning knobs that would burn the output
// budget), sets the protocol-native output limit and, for an external provider,
// overrides the model. It mirrors the nudge decision's patch so both side
// channels share one shape.
func patchPreflightSummaryBody(body []byte, protocol core.Protocol, maxTokens int64, modelOverride string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("engine: decode preflight body: %w", err)
	}
	if obj == nil {
		return nil, fmt.Errorf("engine: preflight body is not a JSON object")
	}
	for _, key := range []string{
		"tools", "tool_choice", "functions", "function_call", "additional_tools",
		"prompt_cache_key", "prompt_cache_retention", "stream_options",
	} {
		delete(obj, key)
	}
	obj["stream"] = false
	if modelOverride = strings.TrimSpace(modelOverride); modelOverride != "" {
		obj["model"] = modelOverride
	}
	if maxTokens <= 0 {
		maxTokens = PreflightSummaryTokensFloor
	}
	switch protocol {
	case core.ProtocolAnthropic:
		obj["thinking"] = map[string]any{"type": "disabled"}
		delete(obj, "interleaved_thinking")
		obj["max_tokens"] = maxTokens
	case core.ProtocolOpenAIResponses:
		delete(obj, "reasoning")
		obj["max_output_tokens"] = maxTokens
	default:
		delete(obj, "reasoning_effort")
		delete(obj, "reasoning")
		if strings.TrimSpace(modelOverride) != "" {
			// The external provider is an OpenAI-wire DeepSeek endpoint, where
			// thinking defaults ON. Disable it: one summary call must spend its
			// whole output budget on the JSON answer, not on chain-of-thought.
			obj["thinking"] = map[string]any{"type": "disabled"}
		} else {
			delete(obj, "thinking")
		}
		if _, ok := obj["max_completion_tokens"]; ok {
			obj["max_completion_tokens"] = maxTokens
		} else {
			obj["max_tokens"] = maxTokens
		}
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("engine: encode preflight body: %w", err)
	}
	return encoded, nil
}

// ParsePreflightSummaries parses the model's display text into per-range
// summaries. The parse is deliberately tolerant about framing (code fences,
// a bare array, surrounding whitespace) but strict about identity: a returned
// range must match one of the requested start/end pairs exactly, and empty or
// duplicate summaries are dropped. Missing entries simply mean those ranges are
// not folded this round.
func ParsePreflightSummaries(raw string, requested []PreflightRange) []core.Range {
	if len(requested) == 0 {
		return nil
	}
	payload := extractPreflightJSON(raw)
	if payload == "" {
		return nil
	}
	type entry struct {
		StartRef string `json:"start_ref"`
		EndRef   string `json:"end_ref"`
		Summary  string `json:"summary"`
		Topic    string `json:"topic"`
	}
	var entries []entry
	var object struct {
		Summaries []entry `json:"summaries"`
	}
	if err := json.Unmarshal([]byte(payload), &object); err == nil && len(object.Summaries) > 0 {
		entries = object.Summaries
	} else if err := json.Unmarshal([]byte(payload), &entries); err != nil {
		return nil
	}
	if len(entries) == 0 {
		return nil
	}

	type span struct {
		start, end string
	}
	allowed := make(map[string]span, len(requested))
	order := make([]string, 0, len(requested))
	for _, req := range requested {
		start := core.NormalizeRef(req.StartRef)
		end := core.NormalizeRef(req.EndRef)
		if start == "" || end == "" {
			continue
		}
		key := start + "\x00" + end
		allowed[key] = span{start: start, end: end}
		order = append(order, key)
	}
	got := make(map[string]core.Range, len(entries))
	for _, item := range entries {
		start := core.NormalizeRef(item.StartRef)
		end := core.NormalizeRef(item.EndRef)
		key := start + "\x00" + end
		if _, ok := allowed[key]; !ok {
			continue
		}
		summary := strings.TrimSpace(item.Summary)
		if summary == "" {
			continue
		}
		if _, exists := got[key]; exists {
			continue
		}
		got[key] = core.Range{
			StartRef: start,
			EndRef:   end,
			Summary:  summary,
			Topic:    strings.TrimSpace(item.Topic),
		}
	}
	out := make([]core.Range, 0, len(got))
	for _, key := range order {
		if value, ok := got[key]; ok {
			out = append(out, value)
		}
	}
	return out
}

// extractPreflightJSON returns the first balanced JSON object or array in raw,
// tolerating a ```json fence and surrounding prose.
func extractPreflightJSON(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "```") {
		if newline := strings.IndexByte(s, '\n'); newline >= 0 {
			s = s[newline+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '{':
			if candidate := balancedJSON(s[i:], '{', '}'); candidate != "" {
				return candidate
			}
		case '[':
			if candidate := balancedJSON(s[i:], '[', ']'); candidate != "" {
				return candidate
			}
		}
		if s[i] == '{' || s[i] == '[' {
			return ""
		}
	}
	return ""
}

// balancedJSON returns the balanced JSON value starting at s[0], respecting
// string literals and escapes.
func balancedJSON(s string, open, close byte) string {
	depth := 0
	inString := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case open:
			depth++
		case close:
			depth--
			if depth == 0 {
				return s[:i+1]
			}
		}
	}
	return ""
}

// ApplyPreflight commits one round's parsed summaries, refreshes the view and
// re-renders the outbound body from the folded view. The batch is applied
// atomically; when the kernel rejects the combined batch the commit degrades to
// per-range best-effort (the reference's per-range commit path). On any error
// the caller forwards the current (unfolded) body unchanged.
func (e *Engine) ApplyPreflight(ctx context.Context, p *Prepared, plan *PreflightPlan, summaries []core.Range) (outcome *PreflightOutcome, err error) {
	if e == nil || p == nil || plan == nil {
		return nil, ErrNoPreflight
	}
	if len(summaries) == 0 {
		return nil, ErrEmptyPreflight
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			outcome = nil
			err = fmt.Errorf("engine: apply preflight panic: %v", recovered)
		}
	}()

	ranges := bindPreflightSummaries(plan, summaries)
	if len(ranges) == 0 {
		return nil, ErrEmptyPreflight
	}

	before := e.PreflightPayloadTokens(p)
	state, apply, applyErr := e.kernel.ApplyCompression(ranges, p.WorkingMessages, p.State, e.coreCfg)
	if applyErr != nil || apply.BlocksCreated == 0 {
		state, apply, applyErr = e.applyPreflightBestEffort(ranges, p)
		if applyErr != nil || apply.BlocksCreated == 0 {
			if applyErr == nil {
				applyErr = ErrEmptyPreflight
			}
			return nil, applyErr
		}
	}

	// Rebuild the outbound view from the folded state. A render failure must not
	// leave the request half-folded, so every mutable field the rebuild touches
	// is saved first and restored on failure.
	savedState := p.State
	savedWorking := p.WorkingMessages
	savedView := p.ViewMessages
	savedNudge := p.Nudge
	savedContextTokens := p.ContextTokens
	savedRawContextTokens := p.RawContextTokens
	savedCacheMarks := p.CacheMarks
	restore := func() {
		p.State = savedState
		p.WorkingMessages = savedWorking
		p.ViewMessages = savedView
		p.Nudge = savedNudge
		p.ContextTokens = savedContextTokens
		p.RawContextTokens = savedRawContextTokens
		p.CacheMarks = savedCacheMarks
	}

	p.State = state
	e.refreshWorking(ctx, p)
	after := e.PreflightPayloadTokens(p)
	if p.targetReductionPercent > 0 && (after < plan.TargetTokens || after >= before) {
		restore()
		return nil, ErrNoPreflight
	}

	body, renderErr := e.renderPreflightFoldBody(p)
	if renderErr != nil {
		restore()
		return nil, renderErr
	}

	p.Applied = true
	p.Body = body
	p.DecisionPrompt = ""
	p.NudgeDirective = ""
	// One compression chance per turn: the proactive fold already happened, so
	// the reactive nudge/decision path is suppressed for this turn. The
	// gateway's ordering (preflight before the decision side call) plus this
	// stamp means preflight and nudge can never double-fire; a fail-open
	// preflight leaves these fields untouched and the nudge path runs as
	// before.
	e.suppressNudgeAfterPreflight(p)
	e.observePrefix(p, prefixStagePreflight, body)
	e.recordFoldSeam(p, body)

	// Fold accounting, mirroring the model tool loop: the upstream meter that
	// armed the fold is the growth reference for the next turn's re-fold guard.
	if p.DecisionTokens > 0 {
		p.State.Nudge.LastCompressionBaselineTokens = p.DecisionTokens
	} else if before > 0 {
		p.State.Nudge.LastCompressionBaselineTokens = before
	}
	p.State.Nudge.LastCompressionTurn = p.State.Nudge.TurnIndex
	p.compressionSeq++
	p.Compressions = append(p.Compressions, session.CompressionRecord{
		RequestID:      compressionRecordID(p, p.compressionSeq),
		Ranges:         append([]core.Range(nil), ranges...),
		BeforeTokens:   before,
		AfterTokens:    after,
		BillableTokens: p.BillableInputTokens,
	})
	p.preflightRound++
	p.PreflightRounds = p.preflightRound
	p.PreflightRanges += apply.BlocksCreated
	saved := before - after
	if saved < 0 {
		saved = 0
	}
	p.PreflightSavedTokens += saved

	if saveErr := e.saveState(ctx, p); saveErr != nil {
		// The fold is valid for THIS request; a failed save only costs a
		// re-fold next turn, so the request continues (fail-open accounting).
		e.observe(Event{
			Kind:       EventFailOpen,
			Protocol:   string(p.Protocol),
			Model:      p.Model,
			RequestID:  p.RequestID,
			SessionRef: sessionRef(p.SessionKey),
			Result:     "preflight_save_failed",
			Error:      "store_error",
		})
	}

	outcome = &PreflightOutcome{
		Applied:       true,
		Round:         plan.Round,
		Ranges:        apply.BlocksCreated,
		PayloadBefore: before,
		PayloadAfter:  after,
		SavedTokens:   saved,
		TargetTokens:  plan.TargetTokens,
	}
	outcome.NeedsAnotherRound = after > plan.TargetTokens &&
		saved >= e.preflight.MinGainTokens &&
		p.preflightRound < e.preflight.MaxRounds

	e.observePreflight(p, Event{
		Result:                   "preflight_applied",
		PreflightEvaluated:       true,
		PreflightRound:           plan.Round,
		PreflightRanges:          apply.BlocksCreated,
		PreflightPayloadTokens:   before,
		PreflightTargetTokens:    plan.TargetTokens,
		PreflightSavedTokens:     saved,
		PreflightCacheSafe:       plan.CacheSafe,
		PreflightCacheBreaking:   plan.CacheBreaking,
		PreflightInvalidated:     plan.InvalidatedTokens,
		PreflightEstimatedSaving: plan.ExpectedSavingTokens,
		PreflightSummaryTokens:   plan.SummaryMaxTokens,
		PreflightResult:          "applied",
	})
	return outcome, nil
}

// suppressNudgeAfterPreflight stamps a successfully applied preflight fold onto
// the Prepared record: the reactive trigger is disarmed (reason
// preflight_applied), the nudge is marked as not injectable and any pending
// model decision is cleared. The gateway runs preflight BEFORE the decision
// side call, so this is what guarantees the two compression lanes cannot both
// fire in one turn. A fail-open preflight returns before this point and leaves
// the nudge path exactly as Prepare decided it.
func (e *Engine) suppressNudgeAfterPreflight(p *Prepared) {
	if p == nil {
		return
	}
	p.DecisionPrompt = ""
	p.NudgeDirective = ""
	p.Trigger.Armed = false
	p.Trigger.Reason = PreflightReasonApplied
	if p.Nudge == nil {
		return
	}
	nudge := *p.Nudge
	nudge.ShouldInject = false
	nudge.Reason = PreflightReasonApplied
	p.Nudge = &nudge
}

// applyPreflightBestEffort commits each range on its own so one rejected range
// cannot discard the round's other summaries.
func (e *Engine) applyPreflightBestEffort(ranges []core.Range, p *Prepared) (core.State, core.ApplyResult, error) {
	state := p.State
	result := core.ApplyResult{}
	var lastErr error
	for _, r := range ranges {
		next, applied, err := e.kernel.ApplyCompression([]core.Range{r}, p.WorkingMessages, state, e.coreCfg)
		if err != nil || applied.BlocksCreated == 0 {
			lastErr = err
			continue
		}
		state = next
		result.BlocksCreated += applied.BlocksCreated
		result.TokensCompressed += applied.TokensCompressed
	}
	if result.BlocksCreated == 0 {
		if lastErr == nil {
			lastErr = ErrEmptyPreflight
		}
		return p.State, result, lastErr
	}
	return state, result, nil
}

// bindPreflightSummaries keeps only summaries that match a planned range exactly
// and have a non-empty body.
func bindPreflightSummaries(plan *PreflightPlan, summaries []core.Range) []core.Range {
	if plan == nil {
		return nil
	}
	allowed := make(map[string]bool, len(plan.Ranges))
	for _, span := range plan.Ranges {
		allowed[core.NormalizeRef(span.StartRef)+"\x00"+core.NormalizeRef(span.EndRef)] = true
	}
	out := make([]core.Range, 0, len(summaries))
	seen := make(map[string]bool, len(summaries))
	for _, summary := range summaries {
		start := core.NormalizeRef(summary.StartRef)
		end := core.NormalizeRef(summary.EndRef)
		key := start + "\x00" + end
		if !allowed[key] || seen[key] {
			continue
		}
		body := strings.TrimSpace(summary.Summary)
		if body == "" {
			continue
		}
		seen[key] = true
		out = append(out, core.Range{StartRef: start, EndRef: end, Summary: body, Topic: strings.TrimSpace(summary.Topic)})
	}
	return out
}

// renderPreflightFoldBody re-renders the main request from the folded view,
// preserving the stable system anchor, the cache_control mark plan and the
// tool/doctrine surface Prepare decided for this turn. No nudge or directive is
// injected: the fold already happened, and the summary exchange stays
// out-of-band.
func (e *Engine) renderPreflightFoldBody(p *Prepared) ([]byte, error) {
	if p == nil || p.render == nil {
		return nil, ErrNotEligible
	}
	adapter, err := wire.NewAdapter(p.Protocol)
	if err != nil {
		return nil, err
	}
	opts := wire.RenderOptions{Tools: append([]wire.ToolDef(nil), p.render.tools...)}
	if p.Protocol == core.ProtocolAnthropic {
		opts.StableSystem = p.AnchoredSystem
		opts.SystemNotes = append([]string(nil), p.render.notes...)
		if p.render.systemAppend != "" {
			opts.SystemNotes = append(opts.SystemNotes, p.render.systemAppend)
		}
		opts.CacheMarks = e.foldCacheMarks(p)
		opts.CacheSystem = p.StampSystemCacheControl
		opts.NudgePlacement = wire.TailBeforeTrailingSystemRun
	} else {
		opts.SystemAppend = p.render.systemAppend
	}
	return adapter.RenderRequest(p.Request, p.WorkingMessages, opts)
}

// observePreflight stamps the preflight identity fields on an event and emits
// it, so every emit site stays content-free by construction.
func (e *Engine) observePreflight(p *Prepared, event Event) {
	if e == nil || p == nil {
		return
	}
	if event.Kind == "" {
		event.Kind = EventPrepared
	}
	event.Protocol = string(p.Protocol)
	event.Model = p.Model
	event.RequestID = p.RequestID
	event.SessionRef = sessionRef(p.SessionKey)
	e.observe(event)
}

// isDeadRef reports whether a ref was tombstoned by a compaction archive.
func isDeadRef(state core.State, ref string) bool {
	ref = core.NormalizeRef(ref)
	if ref == "" || len(state.DeadRefs) == 0 {
		return false
	}
	for _, dead := range state.DeadRefs {
		if core.NormalizeRef(dead) == ref {
			return true
		}
	}
	return false
}

// tokensBeforeIndex is the payload prefix size before message index idx: the
// wire overhead plus every earlier message's token estimate.
// rangeChars is the raw character count of a resolved span. It is the unit of
// min_compress_range_chars (billion-context counts msg.text.length), so a range
// is measured by its survivable text size, not by a token estimate.
func rangeChars(messages []core.Message) int64 {
	var total int64
	for _, msg := range messages {
		total += int64(utf8.RuneCountInString(msg.Text))
	}
	return total
}

func tokensBeforeIndex(messages []core.Message, idx int, overhead int64) int64 {
	total := overhead
	if idx > len(messages) {
		idx = len(messages)
	}
	for i := 0; i < idx; i++ {
		total += core.CountMessageTokens(messages[i])
	}
	return total
}
