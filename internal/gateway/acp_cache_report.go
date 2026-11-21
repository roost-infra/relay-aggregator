package gateway

// ACP cache report: the upstream `acp_cache` surface (billion-context
// src/cache-ledger.ts buildSessionCacheReport + kernel cache-report). The
// session ledger recorded on the ACP state is fed to the already-ported
// BuildCacheReport/FormatCacheReport, so the report (hit attribution per
// request + per-fold P&L with breakeven/PAID BACK) is derived from provider
// measurements only — the module never invents numbers.

import (
	"context"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

const (
	// acpCacheToolName is the model-callable report tool (upstream `acp_cache`).
	acpCacheToolName = "acp_cache"
	// acpCacheReportMaxChars bounds the tool result returned to the model.
	acpCacheReportMaxChars = 12000
)

// acpPriceProfile converts the optional config profile into the kernel shape.
// Nil values keep the upstream defaults (w=1, r=0.1, q=4).
func acpPriceProfile(cfg config.ACPConfig) *acp.PriceProfile {
	if cfg.PriceProfile == nil {
		return nil
	}
	profile := &acp.PriceProfile{
		W: cfg.PriceProfile.W,
		R: cfg.PriceProfile.R,
		Q: cfg.PriceProfile.Q,
	}
	if profile.W == nil && profile.R == nil && profile.Q == nil {
		return nil
	}
	return profile
}

// buildACPCacheReport builds the session report from the state ledger.
func buildACPCacheReport(state *acp.CompressionState, profile *acp.PriceProfile, now int64) acp.CacheReport {
	if state == nil {
		return acp.BuildCacheReport(nil, nil, acp.CacheReportOptions{PriceProfile: profile, Now: func() int64 { return now }})
	}
	return acp.BuildCacheReport(state.CacheSamples, state.FoldEvents, acp.CacheReportOptions{
		PriceProfile: profile,
		Now:          func() int64 { return now },
	})
}

// formatACPCacheReport renders the human report (upstream `/acp-cache`).
func formatACPCacheReport(state *acp.CompressionState, profile *acp.PriceProfile, label string) (string, acp.CacheReport) {
	report := buildACPCacheReport(state, profile, time.Now().UnixMilli())
	text := acp.FormatCacheReport(report, &label, nil)
	if len(text) > acpCacheReportMaxChars {
		text = text[:acpCacheReportMaxChars] + "\n...[truncated]"
	}
	return text, report
}

// acpCacheToolDef is the model-facing definition of the report tool.
func acpCacheToolDef() wire.ToolDef {
	return wire.ToolDef{
		Name:        acpCacheToolName,
		Description: "Report prompt-cache health for this session: per-request hit attribution and per-fold economics (breakeven turns, PAID BACK). Call it when the user asks about cache hits, compression cost or whether folding paid off.",
		Schema:      map[string]any{"type": "object", "properties": map[string]any{}},
	}
}

// logACPCacheEconomics emits the compact per-fold P&L after an accepted turn
// that produced folds. Content-free: counters and verdicts only.
func (h *Handler) logACPCacheEconomics(turn *acpTurn, loop loopResult) {
	if turn == nil || turn.state == nil || len(turn.state.FoldEvents) == 0 {
		return
	}
	profile := acpPriceProfile(h.acp.cfg)
	report := buildACPCacheReport(turn.state, profile, time.Now().UnixMilli())
	econ := report.Economics
	input, cached, _ := acceptedUsage(loop)
	hit := 0.0
	if input > 0 {
		hit = float64(cached) / float64(input) * 100
	}
	h.log(observability.LevelInfo, "acp cache economics", observability.Fields{
		RequestID:          turn.requestID,
		Model:              turn.model,
		Status:             "report",
		ACPCacheHitPercent: hit,
		ACPFoldCount:       int64(econ.Folds),
		ACPGrossSaved:      int64(econ.GrossSaved),
		ACPRepayCost:       int64(econ.RepayCost),
		ACPSummaryCost:     int64(econ.SummaryCost),
		ACPNetTokens:       int64(econ.NetTokens),
		ACPPaidBack:        int64(econ.PaidBackCount),
		ACPNotPaidBack:     int64(econ.NotPaidBackCount),
		ACPUnobserved:      int64(econ.UnobservedCount),
	})
}

// executeACPCacheTool returns the formatted report as a tool result.
func (h *Handler) executeACPCacheTool(ctx context.Context, turn *acpTurn) []byte {
	_ = ctx
	label := turn.model
	text, _ := formatACPCacheReport(turn.state, acpPriceProfile(h.acp.cfg), label)
	encoded, err := jsonMarshalString(text)
	if err != nil {
		return []byte(`{"ok":false,"error":"report failed"}`)
	}
	return encoded
}

// jsonMarshalString wraps the report in the same result envelope the other
// ACP tools use.
func jsonMarshalString(text string) ([]byte, error) {
	payload := struct {
		OK     bool   `json:"ok"`
		Report string `json:"report"`
	}{OK: true, Report: text}
	return jsonEncodeNoEscape(payload)
}

// acpOwnsTool is the gateway-side ownership check: the kernel tools plus the
// gateway-only cache report tool.
func acpOwnsTool(name string) bool {
	return acp.IsGatewayTool(name) || name == acpCacheToolName
}

// trimForLog keeps a multi-line report usable in one log line when needed.
func trimForLog(text string) string {
	return strings.ReplaceAll(text, "\n", " | ")
}
