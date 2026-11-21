package gateway

// ACP snapshot render + transcript.
//
// The relay used to re-derive message identity from the client's resent bytes
// every turn. Upstream replaced that with a server-authoritative transcript
// (billion-context #3756): once a row exists, the outbound bytes for it never
// change, and the client's live messages only ride the tail. The algorithm is
// already ported in internal/context/core (snapshot.go / transcript.go); this
// file adapts it to the ACP kernel types and wires the two hooks:
//
//   - snapshot: replace the decoded inbound messages with the merged view
//     before the turn pipeline renders the wire body;
//   - transcript append: record the client's messages after an accepted turn.
//
// The lane is opt-in via acp.snapshot (off|shadow|on). "shadow" computes and
// logs the view but still forwards the client messages; the transcript is
// recorded either way so the lane can be turned on without a cold start.

import (
	"encoding/json"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

// The legacy engine allows 4096 transcript rows / 2 MiB. The ACP session
// record shares the acpstore 1 MiB state cap with the blocks, summaries and
// fold lineage, so the transcript window is tighter here.
const (
	transcriptMaxMessages = 512
	transcriptMaxBytes    = 512 << 10
)

// acpSnapshotMode resolves the configured snapshot lane.
func acpSnapshotMode(cfg config.ACPConfig) string {
	switch cfg.Snapshot {
	case "on", "shadow":
		return cfg.Snapshot
	case "off", "":
		return "off"
	default:
		return "off"
	}
}

// acpSnapshotView builds the merged view for the decoded inbound messages. It
// returns the view and the raw core result for telemetry.
func acpSnapshotView(state *acp.CompressionState, messages []acp.CoreMessage) (core.SnapshotView, error) {
	if state == nil {
		return core.SnapshotView{Reason: "no-state", Messages: acpMessagesToCore(messages)}, nil
	}
	var lineage core.Lineage
	if len(state.Fold) > 0 {
		_ = json.Unmarshal(state.Fold, &lineage)
	}
	coreState := acpStateToCore(state, lineage)
	view := core.BuildSnapshotView(acpMessagesToCore(messages), coreState)
	return view, nil
}

// acpSnapshotHook builds the adapter hook. It returns nil when the lane is off.
func (h *Handler) acpSnapshotHook(cfg config.ACPConfig, requestID, model string) func(*acp.CompressionState, []acp.CoreMessage) (acp.RelaySnapshotResult, bool) {
	return h.acpSnapshotHookWith(cfg, requestID, model, true)
}

// acpSnapshotHookQuiet is the refreshFold variant: it computes the same view but
// does not emit a second set of snapshot events for the inner round.
func (h *Handler) acpSnapshotHookQuiet(cfg config.ACPConfig) func(*acp.CompressionState, []acp.CoreMessage) (acp.RelaySnapshotResult, bool) {
	return h.acpSnapshotHookWith(cfg, "", "", false)
}

func (h *Handler) acpSnapshotHookWith(cfg config.ACPConfig, requestID, model string, emit bool) func(*acp.CompressionState, []acp.CoreMessage) (acp.RelaySnapshotResult, bool) {
	mode := acpSnapshotMode(cfg)
	if mode == "off" {
		return nil
	}
	return func(state *acp.CompressionState, messages []acp.CoreMessage) (acp.RelaySnapshotResult, bool) {
		view, err := acpSnapshotView(state, messages)
		if err != nil {
			h.log(observability.LevelWarn, "acp snapshot failed", observability.Fields{
				RequestID: requestID, Model: model, Status: "fail_open",
				ErrorCode: "acp_snapshot_failed", ACPSnapshotReason: "build-failed",
			})
			return acp.RelaySnapshotResult{Messages: messages, Reason: "build-failed"}, true
		}
		result := acp.RelaySnapshotResult{
			Messages: messages,
			Rendered: view.Rendered,
			Reason:   view.Reason,
		}
		if view.Rendered {
			result.Messages = coreMessagesToACP(view.Messages)
			if emit {
				h.log(observability.LevelInfo, "acp snapshot rendered", observability.Fields{
					RequestID: requestID, Model: model, Status: mode,
					ACPSnapshotRendered: true,
				})
			}
		} else if emit {
			h.log(observability.LevelDebug, "acp snapshot degraded", observability.Fields{
				RequestID: requestID, Model: model, Status: mode,
				ACPSnapshotReason: view.Reason,
			})
		}
		if mode == "shadow" {
			// Shadow observes the would-be view but forwards the client's own
			// messages, exactly like the reconcile shadow mode.
			result.Messages = messages
			result.Rendered = false
			if view.Rendered {
				result.Reason = "shadow"
			}
		}
		return result, true
	}
}

// acpAppendTranscript records the client's messages for the next turn's
// snapshot render. The transcript lives in the ACP state as opaque JSON.
func acpAppendTranscript(state *acp.CompressionState, messages []acp.CoreMessage) *acp.CompressionState {
	if state == nil || len(messages) == 0 {
		return state
	}
	var lineage core.Lineage
	if len(state.Fold) > 0 {
		_ = json.Unmarshal(state.Fold, &lineage)
	}
	coreState := acpStateToCore(state, lineage)
	updated := core.AppendTranscript(coreState, acpMessagesToCore(messages), core.Config{
		TranscriptMaxMessages: transcriptMaxMessages,
		TranscriptMaxBytes:    transcriptMaxBytes,
	})
	next := *state
	if encoded, err := json.Marshal(updated.Transcript); err == nil && updated.Transcript != nil {
		next.Transcript = encoded
	}
	if encoded, err := json.Marshal(updated.Lineage); err == nil {
		next.Fold = encoded
	}
	return &next
}

// coreMessagesToACP converts a merged snapshot view back to kernel messages.
// Ref annotations are render-time state, so they are dropped here.
func coreMessagesToACP(messages []core.Message) []acp.CoreMessage {
	out := make([]acp.CoreMessage, 0, len(messages))
	for i := range messages {
		source := &messages[i]
		text := source.Text
		message := acp.CoreMessage{
			ID:          source.RawID,
			Role:        acp.MessageRole(source.Role),
			ContentType: acp.MessageContentType(source.ContentType),
			Text:        &text,
			ToolName:    acpStringPtr(source.ToolName),
			ToolCallID:  acpStringPtr(source.ToolCallID),
		}
		if message.ID == "" {
			message.ID = source.Ref
		}
		out = append(out, message)
	}
	return out
}
