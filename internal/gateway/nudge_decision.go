package gateway

import (
	"context"
	"fmt"
	"net/http"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// applyNudgeDecision runs the two-phase (model-decided) nudge flow for one
// prepared request. It is a side-channel call to the SAME upstream/model the
// main request is about to use, with the session's stable conversation plus the
// decision prompt and a tiny output budget. The answer never enters the main
// request: a strict "yes" injects a program-finalized directive, "no" removes
// compression from this turn, and any failure follows the configured fallback
// (default: no compression). It is fail-open by construction and never returns
// an error to the client path.
func (h *Handler) applyNudgeDecision(
	ctx context.Context,
	requestID string,
	req *relayRequest,
	prepared *engine.Prepared,
	route router.Decision,
	forwardHeaders http.Header,
) {
	compression := h.deps.ContextCompression
	if compression == nil || prepared == nil || prepared.Shadow || !prepared.HasPendingDecision() {
		return
	}
	policy := compression.NudgeDecisionConfig()
	decisionBody, err := compression.DecisionRequestBody(prepared)
	if err != nil {
		h.nudgeDecisionFailOpen(prepared, requestID, req, policy, "decision_body: "+err.Error())
		return
	}
	up, ok := h.deps.Catalog.Upstream(route.UpstreamID)
	if !ok {
		h.nudgeDecisionFailOpen(prepared, requestID, req, policy, "unknown_upstream")
		return
	}
	attempts := policy.MaxAttempts
	if attempts < 1 {
		attempts = 1
	}
	lastDetail := "decision_failed"
	for attempt := 0; attempt < attempts; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, policy.Timeout)
		result := h.deps.Upstreams.Do(attemptCtx, upstream.AttemptRequest{
			UpstreamID:     up.ID,
			Protocol:       req.protocol,
			Model:          req.model,
			RequestID:      requestID,
			Body:           decisionBody,
			ForwardHeaders: forwardHeaders,
			Deadline:       h.attemptDeadline(attemptCtx, up.Timeout),
		})
		cancel()

		if result.Phase != upstream.PhaseCompleted {
			lastDetail = nudgeDecisionAttemptDetail(result)
			continue
		}
		raw := core.ExtractDecisionText(prepared.Protocol, result.Body)
		decision, parseErr := core.ParseDecision(raw)
		if parseErr != nil {
			lastDetail = "parse: " + parseErr.Error()
			continue
		}
		if !decision.Compress {
			// The model vetoed compression: the main request goes out exactly
			// as the no-compression path would render it. A parsed "no" resets
			// the failure ladder (nudge-decide.ts recordDecision ok=true).
			compression.DisableCompression(prepared)
			h.recordDecisionOutcome(ctx, prepared, engine.DecisionNo)
			h.log(observability.LevelInfo, "nudge decision", observability.Fields{
				RequestID: requestID, Model: req.model, UpstreamID: up.ID,
				Status: "nudge_decision_no",
			})
			return
		}
		applied, applyErr := compression.ApplyDirective(prepared, decision)
		if applyErr != nil {
			lastDetail = "apply: " + applyErr.Error()
			continue
		}
		if !applied {
			// Yes with no live target: nothing to inject, and never invent a
			// span. Skip compression for this turn.
			compression.DisableCompression(prepared)
			h.recordDecisionOutcome(ctx, prepared, engine.DecisionYes)
			h.log(observability.LevelInfo, "nudge decision", observability.Fields{
				RequestID: requestID, Model: req.model, UpstreamID: up.ID,
				Status: "nudge_decision_no_target",
			})
			return
		}
		h.recordDecisionOutcome(ctx, prepared, engine.DecisionYes)
		h.log(observability.LevelInfo, "nudge decision", observability.Fields{
			RequestID: requestID, Model: req.model, UpstreamID: up.ID,
			Status: "nudge_decision_yes",
			Result: decision.Range,
		})
		return
	}

	// Every attempt failed: this is one hard decision round for the ladder.
	h.recordDecisionOutcome(ctx, prepared, engine.DecisionFailed)
	h.nudgeDecisionFailOpen(prepared, requestID, req, policy, lastDetail)
}

// recordDecisionOutcome persists the decision ladder result. It is
// best-effort: the user request must never fail because ladder bookkeeping
// could not be saved.
func (h *Handler) recordDecisionOutcome(ctx context.Context, prepared *engine.Prepared, outcome engine.DecisionOutcome) {
	if h.deps.ContextCompression == nil || prepared == nil {
		return
	}
	if err := h.deps.ContextCompression.RecordDecisionOutcome(ctx, prepared, outcome); err != nil {
		h.log(observability.LevelWarn, "nudge decision ladder", observability.Fields{
			RequestID: prepared.RequestID, Model: prepared.Model,
			Status: "decision_ladder_save_failed", ErrorCode: "store_error",
		})
	}
}

// nudgeDecisionFailOpen applies the configured fallback after every decision
// attempt failed. It never returns an error: the user request continues with
// no compression (default) or the legacy advisory nudge.
func (h *Handler) nudgeDecisionFailOpen(
	prepared *engine.Prepared,
	requestID string,
	req *relayRequest,
	policy engine.NudgeDecisionConfig,
	detail string,
) {
	compression := h.deps.ContextCompression
	if compression == nil || prepared == nil {
		return
	}
	status := "nudge_decision_failed"
	if policy.Fallback == core.DecisionFallbackAdvisory {
		if err := compression.ApplyAdvisory(prepared); err == nil {
			status = "nudge_decision_fallback_advisory"
		}
	}
	if status == "nudge_decision_failed" {
		compression.DisableCompression(prepared)
	}
	h.log(observability.LevelWarn, "nudge decision", observability.Fields{
		RequestID: requestID, Model: req.model, Status: status, ErrorCode: truncateLogDetail(detail),
	})
}

func nudgeDecisionAttemptDetail(result upstream.AttemptResult) string {
	if result.Err != nil {
		return result.Err.Error()
	}
	if result.HTTPStatus != 0 {
		return fmt.Sprintf("HTTP %d", result.HTTPStatus)
	}
	return "upstream " + string(result.Phase)
}

// truncateLogDetail bounds decision failure text in logs.
func truncateLogDetail(detail string) string {
	const limit = 240
	if len(detail) <= limit {
		return detail
	}
	return detail[:limit]
}
