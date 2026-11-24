package observability

import (
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"
)

// NewLogger returns the production JSON logger. It writes one JSON object per
// line and only ever emits the fields declared in Fields.
//
// Log records are field-allowlisted: there is no variadic or map-based
// attributes argument, so prompt text, completions, keys and raw
// Authorization headers have no path into the log stream. A nil Writer and a
// nil Now are replaced with io.Discard and time.Now.
func NewLogger(opts Options) Logger {
	writer := opts.Writer
	if writer == nil {
		writer = io.Discard
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &jsonLogger{writer: writer, minLevel: opts.MinLevel, now: now}
}

// NewNopLogger returns a logger that discards every record.
func NewNopLogger() Logger { return nopLogger{} }

type nopLogger struct{}

func (nopLogger) Log(context.Context, Level, string, Fields) {}

// jsonLogger writes one JSON object per line. The mutex keeps records from
// interleaving when several goroutines share the same writer.
type jsonLogger struct {
	mu       sync.Mutex
	writer   io.Writer
	minLevel Level
	now      func() time.Time
}

func (l *jsonLogger) Log(_ context.Context, level Level, msg string, fields Fields) {
	if level < l.minLevel {
		return
	}
	record := make(map[string]any, 24)
	record["ts"] = l.now().UTC().Format(time.RFC3339Nano)
	record["level"] = levelName(level)
	record["msg"] = msg
	addLogFields(record, fields)
	line, err := json.Marshal(record)
	if err != nil {
		// The record only contains strings, numbers and a timestamp, so this
		// cannot happen in practice. Discard rather than emit a partial line.
		return
	}
	line = append(line, '\n')
	l.mu.Lock()
	_, _ = l.writer.Write(line)
	l.mu.Unlock()
}

// addLogFields copies the non-zero allowlisted fields into the record. Empty
// strings and zero numbers are omitted. AmountMinor is a pointer precisely so
// that "cost unknown" (nil, omitted) stays distinguishable from a known zero
// cost (non-nil 0, emitted).
func addLogFields(record map[string]any, f Fields) {
	addString(record, "request_id", f.RequestID)
	addString(record, "attempt_id", f.AttemptID)
	addString(record, "subject_ref", f.SubjectRef)
	addString(record, "model", f.Model)
	addString(record, "upstream_id", f.UpstreamID)
	addString(record, "strategy", f.Strategy)
	addString(record, "status", f.Status)
	addString(record, "phase", f.Phase)
	addString(record, "result", f.Result)
	addString(record, "error_code", f.ErrorCode)
	addString(record, "warning", f.Warning)
	addString(record, "currency", f.Currency)
	addString(record, "config_version", f.ConfigVersion)
	addString(record, "cost_status", f.CostStatus)
	if f.HTTPStatus != 0 {
		record["http_status"] = f.HTTPStatus
	}
	if f.LatencyMS != 0 {
		record["latency_ms"] = f.LatencyMS
	}
	if f.InputTokens != 0 {
		record["input_tokens"] = f.InputTokens
	}
	if f.OutputTokens != 0 {
		record["output_tokens"] = f.OutputTokens
	}
	if f.CacheReadTokens != 0 {
		record["cache_read_tokens"] = f.CacheReadTokens
	}
	if f.CacheWriteTokens != 0 {
		record["cache_write_tokens"] = f.CacheWriteTokens
	}
	if f.AmountMinor != nil {
		record["cost_minor"] = *f.AmountMinor
	}
	if f.BillableInputTokens != 0 {
		record["billable_input_tokens"] = f.BillableInputTokens
	}
	if f.UpstreamInputTokens != 0 {
		record["upstream_input_tokens"] = f.UpstreamInputTokens
	}
	if f.CompressionRounds != 0 {
		record["compression_rounds"] = f.CompressionRounds
	}
	if f.CompressionSavedTokens != 0 {
		record["compression_saved_tokens"] = f.CompressionSavedTokens
	}
	if f.CompressionNetGainMinor != 0 {
		record["compression_net_gain_minor"] = f.CompressionNetGainMinor
	}
	if f.CompressionCacheLossMinor != 0 {
		record["compression_cache_loss_minor"] = f.CompressionCacheLossMinor
	}
	addString(record, "billing_mode", f.BillingMode)
	addString(record, "compression_status", f.CompressionStatus)
	addString(record, "tokenizer_source", f.TokenizerSource)
	addString(record, "tokenizer_confidence", f.TokenizerConfidence)
	if f.TokenizerFactor != 0 {
		record["tokenizer_factor"] = f.TokenizerFactor
	}
	addString(record, "billing_fallback", f.BillingFallback)
	if f.DirectivePresent != nil {
		record["directive_present"] = *f.DirectivePresent
	}
	addString(record, "directive_placement", f.DirectivePlacement)
	if f.ContextBodyBytes != 0 {
		record["context_body_bytes"] = f.ContextBodyBytes
	}
	addString(record, "injected_tools", f.InjectedTools)
	addString(record, "trigger_decision", f.TriggerDecision)
	addString(record, "trigger_reason", f.TriggerReason)
	if f.TriggerGrowth != 0 {
		record["trigger_growth_tokens"] = f.TriggerGrowth
	}
	if f.TriggerBaseline != 0 {
		record["trigger_baseline_tokens"] = f.TriggerBaseline
	}
	if f.TriggerPending != 0 {
		record["trigger_pending_tokens"] = f.TriggerPending
	}
	if f.TriggerIdle != 0 {
		record["trigger_idle_rounds"] = f.TriggerIdle
	}
	if f.TriggerSuppressed {
		record["trigger_suppressed"] = true
	}
	addString(record, "decision_ladder", f.DecisionLadder)
	if f.DecisionFallback {
		record["decision_fallback"] = true
	}
	if f.FoldReused {
		record["fold_reused"] = true
	}
	if f.CacheLossUnits != 0 {
		record["cache_loss_units"] = f.CacheLossUnits
	}
	if f.CacheSavingUnits != 0 {
		record["cache_saving_units"] = f.CacheSavingUnits
	}
	if f.BreakevenTurns != 0 {
		record["breakeven_turns"] = f.BreakevenTurns
	}
	addString(record, "prefix_hash", f.PrefixHash)
	addString(record, "full_prefix_hash", f.FullPrefixHash)
	if f.StableMessages != 0 {
		record["stable_messages"] = f.StableMessages
	}
	if f.TotalMessages != 0 {
		record["total_messages"] = f.TotalMessages
	}
	addString(record, "cache_mark_positions", f.CacheMarkPositions)
	if f.SystemCached {
		record["system_cached"] = true
	}
	if f.ToolsCached {
		record["tools_cached"] = true
	}
	if f.ClientMaxTokens != 0 {
		record["client_max_tokens"] = f.ClientMaxTokens
	}
	if f.RequiredOutputTokens != 0 {
		record["required_output_tokens"] = f.RequiredOutputTokens
	}
	if f.FoldSeamCompared {
		record["fold_seam_first_diff"] = f.FoldSeamFirstDiff
		record["fold_seam_stable"] = f.FoldSeamStable
		record["fold_seam_stable_messages"] = f.FoldSeamStableMessages
	}
	addString(record, "fold_seam_role", f.FoldSeamRole)
	if f.FoldSeamFoldBytes != 0 {
		record["fold_seam_fold_bytes"] = f.FoldSeamFoldBytes
	}
	if f.FoldSeamReuseBytes != 0 {
		record["fold_seam_reuse_bytes"] = f.FoldSeamReuseBytes
	}
	if f.FoldSeamShared != 0 {
		record["fold_seam_shared"] = f.FoldSeamShared
	}
	addString(record, "fold_seam_fold_marks", f.FoldSeamFoldMarks)
	addString(record, "fold_seam_reuse_marks", f.FoldSeamReuseMarks)
	// Preflight (proactive pre-forward compression) diagnostics: rounds, range
	// counts, token bands and cache geometry. Content-free.
	if f.PreflightEvaluated {
		record["preflight_evaluated"] = true
	}
	if f.PreflightRound != 0 {
		record["preflight_round"] = f.PreflightRound
	}
	if f.PreflightRanges != 0 {
		record["preflight_ranges"] = f.PreflightRanges
	}
	if f.PreflightPayloadTokens != 0 {
		record["preflight_payload_tokens"] = f.PreflightPayloadTokens
	}
	if f.PreflightTargetTokens != 0 {
		record["preflight_target_tokens"] = f.PreflightTargetTokens
	}
	if f.PreflightSavedTokens != 0 {
		record["preflight_saved_tokens"] = f.PreflightSavedTokens
	}
	if f.PreflightCacheSafe != 0 {
		record["preflight_cache_safe"] = f.PreflightCacheSafe
	}
	if f.PreflightCacheBreaking != 0 {
		record["preflight_cache_breaking"] = f.PreflightCacheBreaking
	}
	if f.PreflightInvalidated != 0 {
		record["preflight_invalidated_tokens"] = f.PreflightInvalidated
	}
	if f.PreflightSummaryTokens != 0 {
		record["preflight_summary_tokens"] = f.PreflightSummaryTokens
	}
	if f.PreflightEstimatedSaving != 0 {
		record["preflight_estimated_saving"] = f.PreflightEstimatedSaving
	}
	if f.PreflightCalls != 0 {
		record["preflight_calls"] = f.PreflightCalls
	}
	addString(record, "preflight_result", f.PreflightResult)
	addString(record, "preflight_provider", f.PreflightProvider)
	if f.PreflightCostMinor != nil {
		record["preflight_cost_minor"] = *f.PreflightCostMinor
	}
	addString(record, "tool", f.ToolName)
	if f.ToolCalls != 0 {
		record["tool_calls"] = f.ToolCalls
	}
	if f.ToolPages != 0 {
		record["tool_pages"] = f.ToolPages
	}
	if f.ToolSeconds != 0 {
		record["tool_seconds"] = f.ToolSeconds
	}
	if f.ToolChars != 0 {
		record["tool_chars"] = f.ToolChars
	}
	if f.ToolRounds != 0 {
		record["tool_rounds"] = f.ToolRounds
	}
	if f.ToolFailures != 0 {
		record["tool_failures"] = f.ToolFailures
	}
	if f.ToolChargeAmountMinor != 0 {
		record["tool_charge_amount_minor"] = f.ToolChargeAmountMinor
	}
	if f.ToolProviderCostMicro != 0 {
		record["tool_provider_cost_micro"] = f.ToolProviderCostMicro
	}
	// Causal-memory adapter diagnostics (content-free).
	if f.MemoryRetrievedCount != 0 {
		record["memory_retrieved_count"] = f.MemoryRetrievedCount
	}
	if f.MemoryInjectedTokens != 0 {
		record["memory_injected_tokens"] = f.MemoryInjectedTokens
	}
	if f.MemoryInjectedChars != 0 {
		record["memory_injected_chars"] = f.MemoryInjectedChars
	}
	addString(record, "memory_write_status", f.MemoryWriteStatus)
	if f.MemoryDurationMS != 0 {
		record["memory_duration_ms"] = f.MemoryDurationMS
	}
	addString(record, "memory_tool_kind", f.MemoryToolKind)
	addString(record, "memory_tool_status", f.MemoryToolStatus)
	// Relay-side acp adapter diagnostics (content-free).
	addString(record, "acp_protocol", f.ACPProtocol)
	if f.ACPShadow {
		record["acp_shadow"] = true
	}
	if f.ACPApplied {
		record["acp_applied"] = true
	}
	if f.ACPTokensBefore != 0 {
		record["acp_tokens_before"] = f.ACPTokensBefore
	}
	if f.ACPTokensAfter != 0 {
		record["acp_tokens_after"] = f.ACPTokensAfter
	}
	if f.ACPTokensSaved != 0 {
		record["acp_tokens_saved"] = f.ACPTokensSaved
	}
	if f.ACPNudge {
		record["acp_nudge"] = true
	}
	addString(record, "acp_nudge_reason", f.ACPNudgeReason)
	if f.ACPNudgeChars != 0 {
		record["acp_nudge_chars"] = f.ACPNudgeChars
	}
	addString(record, "acp_reconcile_kind", f.ACPReconcileKind)
	if f.ACPReconcileClaims != 0 {
		record["acp_reconcile_claims"] = f.ACPReconcileClaims
	}
	if f.ACPReconcileMissing != 0 {
		record["acp_reconcile_missing"] = f.ACPReconcileMissing
	}
	if f.ACPSnapshotRendered {
		record["acp_snapshot_rendered"] = true
	}
	addString(record, "acp_snapshot_reason", f.ACPSnapshotReason)
	addString(record, "acp_token_source", f.ACPTokenSource)
	if f.ACPCacheRound != 0 {
		record["acp_cache_round"] = f.ACPCacheRound
	}
	if f.ACPInputTokens != 0 {
		record["acp_input_tokens"] = f.ACPInputTokens
	}
	if f.ACPCachedTokens != 0 {
		record["acp_cached_tokens"] = f.ACPCachedTokens
	}
	if f.ACPCacheHitPercent != 0 {
		record["acp_cache_hit_percent"] = f.ACPCacheHitPercent
	}
	if f.ACPNewContent != 0 {
		record["acp_new_content"] = f.ACPNewContent
	}
	if f.ACPCompressRepay != 0 {
		record["acp_compress_repay"] = f.ACPCompressRepay
	}
	if f.ACPTTLRepay != 0 {
		record["acp_ttl_repay"] = f.ACPTTLRepay
	}
	if f.ACPFoldsCredited != 0 {
		record["acp_folds_credited"] = f.ACPFoldsCredited
	}
	if f.ACPFoldCount != 0 {
		record["acp_fold_count"] = f.ACPFoldCount
	}
	if f.ACPGrossSaved != 0 {
		record["acp_fold_gross_saved"] = f.ACPGrossSaved
	}
	if f.ACPRepayCost != 0 {
		record["acp_fold_repay_cost"] = f.ACPRepayCost
	}
	if f.ACPSummaryCost != 0 {
		record["acp_fold_summary_cost"] = f.ACPSummaryCost
	}
	if f.ACPNetTokens != 0 {
		record["acp_fold_net_tokens"] = f.ACPNetTokens
	}
	if f.ACPPaidBack != 0 {
		record["acp_fold_paid_back"] = f.ACPPaidBack
	}
	if f.ACPNotPaidBack != 0 {
		record["acp_fold_not_paid_back"] = f.ACPNotPaidBack
	}
	if f.ACPUnobserved != 0 {
		record["acp_fold_unobserved"] = f.ACPUnobserved
	}
	addString(record, "acp_body_hash", f.ACPBodyHash)
	if f.ACPDiffBytes != 0 {
		record["acp_diff_bytes"] = f.ACPDiffBytes
	}
	if f.ACPVersion != 0 {
		record["acp_version"] = f.ACPVersion
	}
	addString(record, "acp_decision", f.ACPDecision)
}

func addString(record map[string]any, key, value string) {
	if value != "" {
		record[key] = value
	}
}

func levelName(level Level) string {
	switch level {
	case LevelDebug:
		return "debug"
	case LevelInfo:
		return "info"
	case LevelWarn:
		return "warn"
	case LevelError:
		return "error"
	default:
		return "unknown"
	}
}
