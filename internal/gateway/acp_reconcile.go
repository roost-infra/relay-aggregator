package gateway

// ACP fold-state reconciliation bridge.
//
// The relay re-derives message identity from the client's resent bytes on every
// turn. When a client re-serializes unchanged history (agent restart/resume,
// tool_result re-encoding, whitespace churn, an id re-mint), the content-hash
// ids covered by a fold stop matching, the originals re-enter the wire unfolded
// while the summaries stay, and the model can no longer anchor new compress
// ranges (billion-context #1921 / #1908 death spiral).
//
// The reconciliation algorithm itself already lives in internal/context/core
// (a full port of upstream src/fold-reconcile.ts, with its own tests). This
// file adapts it to the ACP kernel types: convert the ACP state/messages, run
// the pass before the turn pipeline, and copy back only the fields the pass
// owns (block coverage ids, the ref map and the fold lineage bookkeeping). The
// kernel state keeps its other fields untouched.

import (
	"encoding/json"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

// acpReconcileFold runs one fold-reconciliation pass over the decoded inbound
// messages. It returns a new state (the input is never mutated) and the
// content-free pass result.
func acpReconcileFold(state *acp.CompressionState, messages []acp.CoreMessage, mode core.ReconcileMode) (*acp.CompressionState, core.ReconcileResult) {
	if state == nil {
		return nil, core.ReconcileResult{Kind: core.ReconcileKindNoop}
	}
	var lineage core.Lineage
	if len(state.Fold) > 0 {
		_ = json.Unmarshal(state.Fold, &lineage)
	}
	before := acpStateToCore(state, lineage)
	after, result := core.ReconcileTurn(acpMessagesToCore(messages), before, mode, core.Config{})
	if mode == core.ReconcileOff {
		return state, result
	}

	next := *state
	next.Blocks = acpBlocksFromCore(after.Blocks, state.Blocks)
	next.MessageRefs = acp.MessageRefMap{
		ByRaw: after.Refs.ByRaw,
		ByRef: after.Refs.ByRef,
	}
	if encoded, err := json.Marshal(after.Lineage); err == nil {
		next.Fold = encoded
	}
	if encoded, err := json.Marshal(after.Transcript); err == nil && after.Transcript != nil {
		next.Transcript = encoded
	}
	return &next, result
}

func acpMessagesToCore(messages []acp.CoreMessage) []core.Message {
	out := make([]core.Message, 0, len(messages))
	for i := range messages {
		message := &messages[i]
		out = append(out, core.Message{
			RawID:       message.ID,
			Role:        string(message.Role),
			ContentType: string(message.ContentType),
			Text:        acpDerefString(message.Text),
			ToolName:    acpDerefString(message.ToolName),
			ToolCallID:  acpDerefString(message.ToolCallID),
		})
	}
	return out
}

func acpStateToCore(state *acp.CompressionState, lineage core.Lineage) core.State {
	blocks := make([]core.Block, 0, len(state.Blocks))
	for _, block := range state.Blocks {
		if block == nil {
			continue
		}
		blocks = append(blocks, core.Block{
			BlockID:             block.BlockID,
			RunID:               block.RunID,
			Tier:                block.Tier,
			Topic:               acpDerefString(block.Topic),
			Summary:             block.Summary,
			DirectMessageIDs:    append([]string(nil), block.DirectMessageIDs...),
			EffectiveMessageIDs: append([]string(nil), block.EffectiveMessageIDs...),
			DirectBlockIDs:      append([]string(nil), block.DirectBlockIDs...),
			CreatedAt:           block.CreatedAt,
			SurvivedCount:       block.SurvivedCount,
			Generation:          string(block.Generation),
			Expanded:            acpDerefBool(block.Expanded),
			Active:              block.Active,
		})
	}
	out := core.State{
		Blocks: blocks,
		Refs: core.RefMap{
			ByRaw: acpCopyMap(state.MessageRefs.ByRaw),
			ByRef: acpCopyMap(state.MessageRefs.ByRef),
		},
		Lineage: lineage,
	}
	if len(state.Transcript) > 0 {
		var transcript core.Transcript
		if json.Unmarshal(state.Transcript, &transcript) == nil {
			out.Transcript = &transcript
		}
	}
	return out
}

// acpBlocksFromCore copies the reconciled coverage back onto the original ACP
// blocks. Fields the reconciliation does not own (compressed tokens, ref
// spans, seq intervals, retirement markers, previous summaries) are preserved
// verbatim from the incoming block with the same id.
func acpBlocksFromCore(blocks []core.Block, original []*acp.CompressionBlock) []*acp.CompressionBlock {
	existing := make(map[string]*acp.CompressionBlock, len(original))
	for _, block := range original {
		if block != nil {
			existing[block.BlockID] = block
		}
	}
	out := make([]*acp.CompressionBlock, 0, len(blocks))
	for i := range blocks {
		source := blocks[i]
		var block acp.CompressionBlock
		if prior, ok := existing[source.BlockID]; ok && prior != nil {
			block = *prior
		}
		block.BlockID = source.BlockID
		block.RunID = source.RunID
		block.Tier = source.Tier
		block.Topic = acpStringPtr(source.Topic)
		block.Summary = source.Summary
		block.DirectMessageIDs = append([]string(nil), source.DirectMessageIDs...)
		block.EffectiveMessageIDs = append([]string(nil), source.EffectiveMessageIDs...)
		block.DirectBlockIDs = append([]string(nil), source.DirectBlockIDs...)
		block.CreatedAt = source.CreatedAt
		block.SurvivedCount = source.SurvivedCount
		block.Generation = acp.BlockGeneration(source.Generation)
		block.Active = source.Active
		if source.Expanded {
			value := true
			block.Expanded = &value
		} else if block.Expanded == nil {
			block.Expanded = nil
		}
		out = append(out, &block)
	}
	return out
}

func acpCopyMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func acpDerefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func acpDerefBool(value *bool) bool {
	return value != nil && *value
}

func acpStringPtr(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// acpReconcileHook builds the adapter hook. It returns nil when reconciliation
// is off, so the adapter skips the pass entirely.
func (h *Handler) acpReconcileHook(cfg config.ACPConfig, requestID, model string) func(*acp.CompressionState, []acp.CoreMessage) (*acp.CompressionState, string) {
	mode := core.ResolveReconcileMode(cfg.Reconcile)
	if mode == core.ReconcileOff {
		return nil
	}
	return func(state *acp.CompressionState, messages []acp.CoreMessage) (*acp.CompressionState, string) {
		next, result := acpReconcileFold(state, messages, mode)
		if next == nil {
			return nil, ""
		}
		switch result.Kind {
		case core.ReconcileKindReanchored, core.ReconcileKindUnmatched, core.ReconcileKindNativeCompaction:
			level := observability.LevelInfo
			if result.Kind != core.ReconcileKindReanchored {
				level = observability.LevelWarn
			}
			h.log(level, "acp fold reconciled", observability.Fields{
				RequestID:           requestID,
				Model:               model,
				Status:              string(result.Kind),
				ErrorCode:           "acp_fold_reconcile",
				ACPReconcileKind:    string(result.Kind),
				ACPReconcileClaims:  int64(result.Claims),
				ACPReconcileMissing: int64(result.Missing),
			})
		}
		return next, string(result.Kind)
	}
}
