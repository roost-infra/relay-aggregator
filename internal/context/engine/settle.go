package engine

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/internal/context/tokenize"
)

// Usage is the engine's protocol-neutral token accounting view. It mirrors the
// fields the wire adapters report and the billing layer charges.
type Usage struct {
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
}

// Normalize clamps negative provider values to zero.
func (u Usage) Normalize() Usage {
	if u.Input < 0 {
		u.Input = 0
	}
	if u.Output < 0 {
		u.Output = 0
	}
	if u.CacheRead < 0 {
		u.CacheRead = 0
	}
	if u.CacheWrite < 0 {
		u.CacheWrite = 0
	}
	return u
}

// CompressionSummary is the content-free audit view of a compressed request.
type CompressionSummary struct {
	Applied              bool
	Rounds               int
	BeforeTokens         int64
	AfterTokens          int64
	BillableInputTokens  int64
	UpstreamInputTokens  int64
	UpstreamOutputTokens int64
	CacheReadTokens      int64
}

// SettleInfo is the dual-accounting result of one completed request.
type SettleInfo struct {
	// BillableUsage is what the client is charged under billing_mode=original:
	// the original request input plus the delivered output.
	BillableUsage Usage
	// UpstreamUsage is the final upstream call's reported usage.
	UpstreamUsage Usage
	// ChargeUsage is the usage the billing layer should price. It equals
	// BillableUsage for "original" and UpstreamUsage for "compressed".
	ChargeUsage Usage
	BillingMode string
	// SavingsTokens is the input-token difference between the original
	// estimate and the compressed upstream meter; UserShareTokens is the part
	// credited back to the user via the savings-share policy.
	SavingsTokens   int64
	UserShareTokens int64
	Compression     *CompressionSummary
	// TokenizerSource, TokenizerConfidence and TokenizerFactor describe the
	// estimate behind BillableUsage. They are recorded on the settlement log and
	// in the ledger row (never sent to the console platform).
	TokenizerSource     tokenize.Source
	TokenizerConfidence tokenize.Confidence
	TokenizerFactor     float64
	TokenizerSamples    int64
	// BillingFallback is the reason code recorded when the tokenizer could not
	// vouch for the estimate, so ChargeUsage was forced to the compressed
	// upstream usage. Empty when billing charged the requested mode.
	BillingFallback string
	// CacheLossTokens is the measured invalidation premium of the fold in
	// input-token-equivalent units (the cached prefix re-read at the input
	// price). It is priced into basis.cache_loss_minor and subtracted from the
	// compression net gain.
	CacheLossTokens int64
}

// Settle finalizes accounting for a prepared request. It fills the pending
// compression audit records with the actual upstream usage and persists them
// through session.Store. Persistence failures are returned but must be treated
// as non-fatal by the caller (fail-open accounting).
//
// Settle is idempotent for one *Prepared value.
// DefaultOriginalBufferBPS is the conservative buffer applied to the original
// input estimate when a compressed request is billed in original mode. The
// tokenizer is an estimator; a small upward buffer keeps compression-spread
// billing from undercharging when the estimate is a few percent low. It is not
// applied to uncompressed requests (there the upstream usage is authoritative).
const DefaultOriginalBufferBPS int64 = 200 // 2%

// DefaultSavingsShareBPS is the user's share of the compression savings.
// Billing V2 contract §1 settings ships compression.user_share_bps = 2500
// (25%), which keeps the counterfactual net gain positive for every launch
// model. The share is expressed in input tokens before pricing.
const DefaultSavingsShareBPS int64 = 2500

// applyOriginalBuffer rounds the original estimate up by the buffer and keeps
// overflow safe.
func applyOriginalBuffer(input int64) int64 {
	if input <= 0 {
		return input
	}
	buffered := input + (input*DefaultOriginalBufferBPS+9999)/10000
	if buffered < input {
		return input
	}
	return buffered
}

// savingsShare computes the saved input tokens and the user's share of them.
// bps is the configured share (0..10000).
//
// Billing V2 contract §6 defines the saving against the buffered original
// input: before_b = before + ceil(before × 200 / 10000), saved = max(0,
// before_b − after). The buffer protects against a low tokenizer estimate, so it
// is part of the counterfactual saving and not only of the charge.
func savingsShare(billable, upstream Usage, bps int64) (saved, userShare int64) {
	saved = applyOriginalBuffer(billable.Input) - upstream.Input
	if saved < 0 {
		saved = 0
	}
	if saved == 0 {
		return 0, 0
	}
	if bps < 0 {
		bps = 0
	}
	if bps > 10000 {
		bps = 10000
	}
	userShare = saved * bps / 10000
	if userShare < 0 {
		userShare = 0
	}
	return saved, userShare
}

// compressionChargeInput applies the savings-share policy to the buffered
// original input. The charge never drops below the compressed upstream meter.
//
// A full share (10000 bps) is a pure pass-through: the client receives every
// saving and pays the actual upstream meter, so the conservative
// original-estimate buffer (which protects a partial-share margin) no longer
// applies.
func compressionChargeInput(billableInput, upstreamInput, userShare, bps int64) int64 {
	if bps >= 10000 {
		return upstreamInput
	}
	charge := applyOriginalBuffer(billableInput) - userShare
	if charge < upstreamInput {
		charge = upstreamInput
	}
	return charge
}

func (e *Engine) Settle(ctx context.Context, p *Prepared, upstream Usage) (info *SettleInfo, err error) {
	if e == nil || p == nil {
		return nil, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			info = nil
			err = fmt.Errorf("engine: settle panic: %v", recovered)
		}
	}()
	p.mu.Lock()
	if p.settled {
		info = e.settleInfo(p, upstream)
		p.mu.Unlock()
		return info, nil
	}
	p.settled = true
	p.mu.Unlock()

	upstream = upstream.Normalize()
	mode := p.BillingMode
	if mode == "" {
		mode = e.cfg.BillingMode
	}
	billable := Usage{
		Input:  p.BillableInputTokens,
		Output: upstream.Output,
	}
	charge := billable
	if mode == BillingModeCompressed {
		charge = upstream
	}
	if p.Shadow {
		charge = upstream
	}
	if p.FailedOpen {
		// The request was reissued from the client's original body after a
		// compression failure: there is no saved context and no compression to
		// audit, so bill the real upstream usage instead of the estimate.
		billable = upstream
		charge = upstream
	}
	compressionApplied := !p.FailedOpen && (p.Applied || len(p.Compressions) > 0)

	// Resolve the tokenizer provenance before any calibration update: the
	// settle-time confidence must describe the estimate that was just charged,
	// not the post-observation state.
	source, confidence, factor, samples, _ := e.tokenizerProvenance(p, upstream, mode, compressionApplied)
	billingFallback := ""
	switch {
	case compressionApplied && p.BillableInputTokens <= 0:
		// No original estimate exists at all: the compressed upstream meter is
		// the only defensible charge.
		charge = upstream
		billingFallback = BillingFallbackTokenizerLowConfidence
	case compressionApplied && !p.Shadow && mode == BillingModeOriginal:
		// Compression-spread billing: charge the original estimate with a
		// conservative buffer, then credit the user's share of the saved input
		// tokens back. The platform keeps the remaining share. The charge never
		// drops below the compressed upstream meter.
		bps := e.cfg.savingsShareBPS()
		_, userShare := savingsShare(billable, upstream, bps)
		charge.Input = compressionChargeInput(billable.Input, upstream.Input, userShare, bps)
	}

	// Learn from an uncompressed request: its raw (uncalibrated) estimate and
	// the upstream usage describe the same bytes. A failed-open request
	// qualifies too, because the gateway reissued the client's original body; a
	// request whose compression was applied does not, since its upstream input
	// is the compressed transcript.
	if e.tokenizer != nil && !compressionApplied && p.BillableInputTokens > 0 && upstream.Input > 0 {
		observed := p.RawInputTokens
		if observed <= 0 {
			observed = p.BillableInputTokens
		}
		e.tokenizer.ObserveActual("", p.Model, calibrationProtocol(p.Protocol), observed, upstream.Input)
	}

	savedTokens, userShareTokens := savingsShare(billable, upstream, e.cfg.savingsShareBPS())
	if !compressionApplied {
		savedTokens, userShareTokens = 0, 0
	}
	info = &SettleInfo{
		BillableUsage:       billable,
		UpstreamUsage:       upstream,
		ChargeUsage:         charge,
		BillingMode:         mode,
		SavingsTokens:       savedTokens,
		UserShareTokens:     userShareTokens,
		TokenizerSource:     source,
		TokenizerConfidence: confidence,
		TokenizerFactor:     factor,
		TokenizerSamples:    samples,
		BillingFallback:     billingFallback,
	}
	if compressionApplied {
		info.CacheLossTokens = p.CacheLossTokens
	}
	if !p.FailedOpen && (p.Applied || len(p.Compressions) > 0) {
		info.Compression = &CompressionSummary{
			Applied:              p.Applied,
			Rounds:               p.Rounds,
			BeforeTokens:         p.BeforeTokens,
			AfterTokens:          p.AfterTokens,
			BillableInputTokens:  p.BillableInputTokens,
			UpstreamInputTokens:  upstream.Input,
			UpstreamOutputTokens: upstream.Output,
			CacheReadTokens:      upstream.CacheRead,
		}
	}

	var persistErr error
	records := append([]session.CompressionRecord(nil), p.Compressions...)
	for i := range records {
		record := records[i]
		if record.UpstreamInputTokens == 0 {
			record.UpstreamInputTokens = upstream.Input
		}
		if record.UpstreamOutputTokens == 0 {
			record.UpstreamOutputTokens = upstream.Output
		}
		if record.CacheReadTokens == 0 {
			record.CacheReadTokens = upstream.CacheRead
		}
		if record.BillableTokens == 0 {
			record.BillableTokens = p.BillableInputTokens
		}
		if err := e.store.SaveCompression(ctx, p.SessionKey, record); err != nil && persistErr == nil {
			persistErr = fmt.Errorf("engine: save compression record: %w", err)
		}
	}

	// Persist the upstream's own input_tokens as the next turn's decision meter
	// (billion-context effectiveTokenCount). This is the one number that makes
	// the nudge/growth gate fire on real context size instead of a local
	// estimate; the value describes the request that was actually charged.
	if !p.Shadow {
		if usageErr := e.recordUpstreamUsage(ctx, p, upstream); usageErr != nil && persistErr == nil {
			persistErr = usageErr
		}
	}

	saved := int64(0)
	if !p.FailedOpen {
		saved = billable.Input - upstream.Input
		if saved < 0 {
			saved = 0
		}
	}
	ratio := cacheReadRatio(upstream)
	event := Event{
		Kind:                EventSettled,
		Protocol:            string(p.Protocol),
		Model:               p.Model,
		SessionRef:          sessionRef(p.SessionKey),
		Result:              "settled",
		BillableInputTokens: billable.Input,
		UpstreamInputTokens: upstream.Input,
		OutputTokens:        upstream.Output,
		CacheReadTokens:     upstream.CacheRead,
		TokensSaved:         saved,
		Rounds:              p.Rounds,
		CacheReadRatio:      ratio,
		TokenizerSource:     source.String(),
		TokenizerConfidence: confidence.String(),
		TokenizerFactor:     factor,
		BillingFallback:     billingFallback,
	}
	if p.FailedOpen {
		event.Result = "fail_open"
	}
	if p.Shadow {
		event.Shadow = true
		event.Kind = EventShadow
		event.Result = "shadow_settled"
	}
	e.observe(event)
	return info, persistErr
}

// tokenizerProvenance resolves the tokenizer metadata recorded for a
// settlement and applies the billing-degradation policy. It is shared by Settle
// and the idempotent replay path so both report identical numbers.
//
// The compressed upstream input is not comparable to the original estimate, so
// the estimate/actual drift rule is deliberately evaluated with no pair here:
// only the confidence, the calibration sample count and the factor drift can
// force the compressed meter.
func (e *Engine) tokenizerProvenance(p *Prepared, upstream Usage, mode string, compressionApplied bool) (source tokenize.Source, confidence tokenize.Confidence, factor float64, samples int64, forceCompressed bool) {
	source = p.TokenSource
	if !source.Valid() {
		source = tokenize.SourceFallback
	}
	confidence = p.TokenConfidence
	if !confidence.Valid() {
		confidence = tokenize.ConfidenceUnknown
	}
	factor = p.TokenFactor
	if e.tokenizer != nil {
		protocol := calibrationProtocol(p.Protocol)
		samples = e.tokenizer.Samples("", p.Model, protocol)
		if factor <= 0 || math.IsNaN(factor) || math.IsInf(factor, 0) {
			factor = e.tokenizer.Factor("", p.Model, protocol)
		}
		confidence, _ = e.tokenizer.ConfidenceResult(confidence, factor, samples, 0, 0)
	}
	return source, confidence, factor, samples, false
}

func (e *Engine) settleInfo(p *Prepared, upstream Usage) *SettleInfo {
	mode := p.BillingMode
	if mode == "" {
		mode = e.cfg.BillingMode
	}
	billable := Usage{Input: p.BillableInputTokens, Output: upstream.Output}
	charge := billable
	if mode == BillingModeCompressed || p.Shadow || p.FailedOpen {
		charge = upstream
	}
	if p.FailedOpen {
		billable = upstream
	}
	compressionApplied := !p.FailedOpen && (p.Applied || len(p.Compressions) > 0)
	source, confidence, factor, samples, _ := e.tokenizerProvenance(p, upstream, mode, compressionApplied)
	fallback := ""
	switch {
	case compressionApplied && p.BillableInputTokens <= 0:
		charge = upstream
		fallback = BillingFallbackTokenizerLowConfidence
	case compressionApplied && !p.Shadow && mode == BillingModeOriginal:
		bps := e.cfg.savingsShareBPS()
		_, userShare := savingsShare(billable, upstream, bps)
		charge.Input = compressionChargeInput(billable.Input, upstream.Input, userShare, bps)
	}
	savedTokens, userShareTokens := savingsShare(billable, upstream, e.cfg.savingsShareBPS())
	if !compressionApplied {
		savedTokens, userShareTokens = 0, 0
	}
	info := &SettleInfo{
		BillableUsage:       billable,
		UpstreamUsage:       upstream,
		ChargeUsage:         charge,
		BillingMode:         mode,
		SavingsTokens:       savedTokens,
		UserShareTokens:     userShareTokens,
		TokenizerSource:     source,
		TokenizerConfidence: confidence,
		TokenizerFactor:     factor,
		TokenizerSamples:    samples,
		BillingFallback:     fallback,
	}
	if compressionApplied {
		info.CacheLossTokens = p.CacheLossTokens
	}
	return info
}

// recordUpstreamUsage stores the upstream-reported input_tokens (and cache
// components) on the session so the next turn's nudge/compression decision
// sizes on a real measurement. The state is re-read under the per-session lock
// and only the meter fields are updated, so a concurrent Prepare's compression
// state is merged rather than overwritten.
//
// The meter is advisory: every failure is swallowed here (the caller only logs
// it) because accounting must never fail a settled request. A zero input report
// keeps the previous measurement instead of erasing it.
func (e *Engine) recordUpstreamUsage(ctx context.Context, p *Prepared, usage Usage) error {
	if e == nil || e.store == nil || p == nil || usage.Input <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlock, err := e.store.Lock(ctx, p.SessionKey, e.cfg.StoreTTL)
	if err != nil {
		return nil
	}
	defer unlock()
	state, found, err := e.store.Load(ctx, p.SessionKey)
	if err != nil || !found {
		return nil
	}
	debugState("settle.before", p.SessionKey, state)
	meter := state.EnsureUsage()
	meter.InputTokens = usage.Input
	meter.InputSource = core.UsageSourceUpstream
	meter.CacheReadTokens = usage.CacheRead
	meter.CacheWriteTokens = usage.CacheWrite
	// Persist the cache-read measurement the trigger/economics gate consumes
	// next turn (billion-context stamped cache ledger / src/cache-keepalive.ts).
	state.Nudge.LastCacheReadTokens = usage.CacheRead
	state.Nudge.LastCacheReadAt = time.Now().Unix()
	// The snapshot keeps the same measurement: the render and the meter must
	// agree on what the last upstream turn actually measured
	// (billion-context session.stats.lastInputTokens).
	state = core.SetTranscriptInputTokens(state, usage.Input)
	err = e.store.Save(ctx, p.SessionKey, state, e.cfg.StoreTTL)
	debugState("settle.after", p.SessionKey, state)
	return err
}

// cacheReadRatio approximates the provider's cached-input share. Chat and
// Responses report cached tokens inside Input; Anthropic reports them as a
// separate component, so both shapes are handled without double counting. In
// the exclusive (Anthropic) shape the denominator is the full prompt meter:
// uncached input + cache read + cache write.
func cacheReadRatio(u Usage) float64 {
	if u.CacheRead <= 0 {
		return 0
	}
	denominator := u.Input
	if u.CacheRead > u.Input {
		denominator = u.Input + u.CacheRead + u.CacheWrite
	}
	if denominator <= 0 {
		return 0
	}
	ratio := float64(u.CacheRead) / float64(denominator)
	if ratio > 1 {
		return 1
	}
	return ratio
}
