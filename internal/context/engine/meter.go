package engine

import (
	"context"
	"encoding/json"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// effectiveTokenCount is the port of billion-context src/server.ts
// effectiveTokenCount, restricted to the two calibers this relay has: the
// upstream's own input_tokens from the previous settled turn, and the local
// estimate fallback for the no-usage case.
//
// tokenCount drives the nudge decision ("should we compress?"). It MUST be the
// real context size, never an estimate: estimates undercount CJK text 3-4x and
// never trigger compression for Chinese sessions. The upstream's input_tokens
// from the PREVIOUS turn is known by now (the response came back). The first
// turn of a session has no history, so it feeds 0 and cannot trigger anyway.
//
// The estimate caliber exists for upstreams that NEVER report usage
// (ChatGPT-login backends, #728): feeding 0 forever would blind the nudge and
// no compression trigger would fire until overflow. It uses the PREVIOUS turn's
// locally measured outbound payload, capped by this request's inbound bound
// (billion-context: min(localInputEstimate, estimateCoreMessagesUpper(msgs))).
// A fresh session has neither, so the first turn stays 0.
func effectiveTokenCount(state core.State, inboundUpper int64) (int64, string) {
	if state.Usage != nil && state.Usage.InputSource == core.UsageSourceUpstream && state.Usage.InputTokens > 0 {
		return state.Usage.InputTokens, core.UsageSourceUpstream
	}
	var local int64
	if state.Usage != nil {
		local = state.Usage.LocalEstimate
	}
	if local <= 0 {
		return 0, core.UsageSourceEstimate
	}
	if inboundUpper > 0 && inboundUpper < local {
		return inboundUpper, core.UsageSourceEstimate
	}
	return local, core.UsageSourceEstimate
}

// estimateOutboundTokens measures this turn's outbound payload (messages +
// system + tools) with the local tokenizer. The next turn reads it back through
// effectiveTokenCount when no upstream usage exists. A tokenizer failure
// contributes 0 for that component rather than failing the request.
func (e *Engine) estimateOutboundTokens(
	ctx context.Context,
	req *wire.Request,
	messageTokens int64,
	system *wire.SystemOverride,
	systemAppend string,
	tools []wire.ToolDef,
) int64 {
	total := messageTokens
	if total < 0 {
		total = 0
	}
	systemText := req.System
	if system != nil {
		systemText = wire.SystemTextValue(system.Value)
	}
	systemText = appendOutboundSystemText(systemText, systemAppend)
	if systemText != "" {
		if count, err := e.tokenizer.CountText(ctx, req.Model, systemText); err == nil && count.Tokens > 0 {
			total += count.Tokens
		}
	}
	if len(tools) > 0 {
		if raw, err := json.Marshal(tools); err == nil {
			if count, err := e.tokenizer.CountText(ctx, req.Model, string(raw)); err == nil && count.Tokens > 0 {
				total += count.Tokens
			}
		}
	}
	return total
}

// appendOutboundSystemText mirrors the renderer's system join for the local
// estimate: the doctrine is appended with one blank line when present.
func appendOutboundSystemText(base, extra string) string {
	if extra == "" {
		return base
	}
	if base == "" {
		return extra
	}
	return base + "\n\n" + extra
}
