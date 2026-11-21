package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// ErrNoDecision reports that a Prepared request has no pending nudge decision.
var ErrNoDecision = errors.New("engine: no nudge decision is pending")

// renderedTailPosition is the post-render placement probe used by
// ApplyDirective. It is a variable so the misplacement fail-open path can be
// exercised with a probe that reports a body the renderer would never produce;
// production always calls wire.RenderedTailPosition.
var renderedTailPosition = wire.RenderedTailPosition

// preparedRender is the immutable render context captured by Prepare so the
// gateway can re-render the SAME request at the SAME injection point after the
// side-channel decision. It never contains the decision prompt: that prompt is
// ephemeral and only travels on the side channel.
type preparedRender struct {
	messages     []core.Message
	tools        []wire.ToolDef
	systemAppend string
	notes        []string
}

// renderPreparedBody re-renders the prepared request. includeTools=false drops
// the compression tool surface, the doctrine and any nudge; includeTools=true
// keeps the stable compression surface and appends nudgeText as the ephemeral
// trailing turn.
func (e *Engine) renderPreparedBody(p *Prepared, includeTools bool, nudgeText string) ([]byte, error) {
	if p == nil || p.render == nil {
		return nil, ErrNotEligible
	}
	adapter, err := wire.NewAdapter(p.Protocol)
	if err != nil {
		return nil, err
	}
	opts := wire.RenderOptions{NudgeText: nudgeText}
	if includeTools {
		opts.Tools = append([]wire.ToolDef(nil), p.render.tools...)
	}
	if p.Protocol == core.ProtocolAnthropic {
		opts.StableSystem = p.AnchoredSystem
		opts.SystemNotes = append([]string(nil), p.render.notes...)
		if includeTools && p.render.systemAppend != "" {
			opts.SystemNotes = append(opts.SystemNotes, p.render.systemAppend)
		}
		opts.CacheMarks = p.CacheMarks
		opts.CacheSystem = p.StampSystemCacheControl
		opts.NudgePlacement = wire.TailBeforeTrailingSystemRun
	} else if includeTools {
		opts.SystemAppend = p.render.systemAppend
	}
	return adapter.RenderRequest(p.Request, p.render.messages, opts)
}

// DecisionRequestBody builds the non-streaming side-channel request: the
// current conversation plus the decision prompt as one ephemeral trailing user
// turn, no tools, no compression tools, and a small output budget. The
// decision prompt never enters the main request, so the stable prefix cache is
// untouched.
func (e *Engine) DecisionRequestBody(p *Prepared) ([]byte, error) {
	if p == nil || p.DecisionPrompt == "" {
		return nil, ErrNoDecision
	}
	body, err := e.renderPreparedBody(p, false, p.DecisionPrompt)
	if err != nil {
		return nil, err
	}
	return patchDecisionBody(body, p.Protocol, p.DecisionMaxTokens)
}

// patchDecisionBody forces the side request to be non-streaming, removes the
// tool surface (and reasoning knobs that would burn the tiny output budget),
// and sets the protocol-native small output limit.
func patchDecisionBody(body []byte, protocol core.Protocol, maxTokens int) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("engine: decode decision body: %w", err)
	}
	if obj == nil {
		return nil, fmt.Errorf("engine: decision body is not a JSON object")
	}
	delete(obj, "tools")
	delete(obj, "tool_choice")
	delete(obj, "functions")
	delete(obj, "function_call")
	delete(obj, "additional_tools")
	delete(obj, "prompt_cache_key")
	delete(obj, "prompt_cache_retention")
	obj["stream"] = false
	switch protocol {
	case core.ProtocolAnthropic:
		// FYT's Claude models spend the entire side-call output budget on
		// reasoning when thinking is left implicit, which yields an empty text
		// block and an unparseable decision. Disable it explicitly.
		obj["thinking"] = map[string]any{"type": "disabled"}
		delete(obj, "interleaved_thinking")
		obj["max_tokens"] = maxTokens
	case core.ProtocolOpenAIResponses:
		delete(obj, "reasoning")
		obj["max_output_tokens"] = maxTokens
	default:
		delete(obj, "reasoning_effort")
		delete(obj, "reasoning")
		delete(obj, "thinking")
		// Match the OpenAI lane's field choice: preserve an existing
		// max_completion_tokens name, otherwise use max_tokens.
		if _, ok := obj["max_completion_tokens"]; ok {
			obj["max_completion_tokens"] = maxTokens
		} else {
			obj["max_tokens"] = maxTokens
		}
	}
	encoded, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("engine: encode decision body: %w", err)
	}
	return encoded, nil
}

// ApplyDirective finalizes the model's "yes" against the live range view,
// wraps the directive with the reference's wire-text chain, and injects it into
// the MAIN body at the ephemeral tail (before any trailing system run). It keeps
// the compression tools, so the model can execute the compress call in this
// turn. ok=false means the live view yielded no target; the caller then skips
// compression.
//
// The rendered body is verified before it replaces p.Body: the directive marker
// must actually be present and must be the last non-system message. A render
// that drops or buries the directive returns an error, which the gateway treats
// as a failed decision and fails open instead of forwarding a request that
// silently cannot compress (billion-context prepares the directive itself and
// has no equivalent failure mode; the assertion exists because this relay
// re-renders the body after Prepare).
func (e *Engine) ApplyDirective(p *Prepared, decision core.Decision) (bool, error) {
	if p == nil || p.DecisionPrompt == "" {
		return false, ErrNoDecision
	}
	startRef, endRef, ok := core.ResolveDecisionRange(decision, p.DecisionRanges)
	if !ok {
		p.DecisionPrompt = ""
		return false, nil
	}
	directive := core.WrapNudgeText(core.DirectiveText(startRef, endRef, decision.Topic), nudgeReason(p))
	body, err := e.renderPreparedBody(p, true, directive)
	if err != nil {
		return false, err
	}
	position, err := renderedTailPosition(p.Protocol, body, core.DirectiveMarker)
	if err != nil {
		return false, fmt.Errorf("engine: verify directive placement: %w", err)
	}
	if !position.EphemeralTail() {
		reason := directivePlacementReason(position)
		e.observeDirective(p, "directive_misplaced", reason, body, position)
		return false, fmt.Errorf("engine: directive is not at the ephemeral tail: %s", reason)
	}
	e.observeDirective(p, "directive_injected", "", body, position)
	p.Body = body
	e.observePrefix(p, prefixStageDirective, body)
	p.NudgeDirective = directive
	p.DecisionPrompt = ""
	return true, nil
}

// observeDirective records the content-free directive diagnostics: whether the
// assembled marker reached the rendered body, where it sits, how large the body
// is and which compression tools went with it.
func (e *Engine) observeDirective(p *Prepared, result, errorCode string, body []byte, position wire.TailPosition) {
	e.observe(Event{
		Kind:               EventDirective,
		Protocol:           string(p.Protocol),
		Model:              p.Model,
		RequestID:          p.RequestID,
		SessionRef:         sessionRef(p.SessionKey),
		Result:             result,
		Error:              errorCode,
		DirectivePresent:   position.Found,
		BodyBytes:          int64(len(body)),
		InjectedToolNames:  toolNamesCSV(p.InjectedTools),
		DirectiveTailIndex: position.Index,
		DirectiveTailTotal: position.Total,
		DirectiveTailAfter: position.After,
	})
}

// nudgeReason returns the reason the nudge was armed with. The reference passes
// this exact string to withFirstSightDrain, where the kernel's
// " [first-sight mass]" marker arms the batched-drain note.
func nudgeReason(p *Prepared) string {
	if p == nil || p.Nudge == nil {
		return ""
	}
	return p.Nudge.Reason
}

// directivePlacementReason renders a content-free description of a directive
// placement failure for the observer.
func directivePlacementReason(position wire.TailPosition) string {
	if !position.Found {
		return "marker_missing"
	}
	return "not_last_non_system"
}

// toolNamesCSV lists the intercepted tool names in a stable order. Tool names
// are relay-owned identifiers, never prompt content.
func toolNamesCSV(tools map[string]bool) string {
	if len(tools) == 0 {
		return ""
	}
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// renderDirectiveBody keeps only the compress tool and forces it via
// tool_choice. The reference relies on the directive text alone; in practice a
// model can otherwise spend the round on acp_status/search_context and hit the
// loop limit without ever folding.
func (e *Engine) renderDirectiveBody(p *Prepared, directive string) ([]byte, error) {
	if p == nil || p.render == nil {
		return nil, ErrNotEligible
	}
	adapter, err := wire.NewAdapter(p.Protocol)
	if err != nil {
		return nil, err
	}
	// Offer only the compress tool but let the model construct its arguments.
	// Forcing tool_choice makes Anthropic models emit an empty input object.
	// The reference keeps the FULL ACP tool surface on the directive turn.
	// Narrowing it to compress (or forcing tool_choice) makes FYT's Haiku emit
	// an empty tool input, so keep every compression tool and let the directive
	// choose compress.
	opts := wire.RenderOptions{NudgeText: directive, Tools: append([]wire.ToolDef(nil), p.render.tools...)}
	if p.Protocol == core.ProtocolAnthropic {
		opts.StableSystem = p.AnchoredSystem
		opts.SystemNotes = append([]string(nil), p.render.notes...)
		if p.render.systemAppend != "" {
			opts.SystemNotes = append(opts.SystemNotes, p.render.systemAppend)
		}
		opts.CacheMarks = p.CacheMarks
		opts.CacheSystem = p.StampSystemCacheControl
	} else {
		opts.SystemAppend = p.render.systemAppend
	}
	return adapter.RenderRequest(p.Request, p.render.messages, opts)
}

// ApplyAdvisory is the reference ladder's failure fallback: inject the legacy
// advisory nudge (keeping compression tools) after the decision call failed.
// The advisory text carries the same wrapper chain as the directive, exactly
// like the reference's fallback arm.
func (e *Engine) ApplyAdvisory(p *Prepared) error {
	if p == nil || p.Nudge == nil || !p.Nudge.ShouldInject {
		return nil
	}
	advisory := core.WrapNudgeText(core.NudgeText(*p.Nudge), p.Nudge.Reason)
	body, err := e.renderPreparedBody(p, true, advisory)
	if err != nil {
		return err
	}
	p.Body = body
	e.observePrefix(p, prefixStageAdvisory, body)
	p.DecisionPrompt = ""
	return nil
}

// DisableCompression is the fail-open path for a declined/failed decision: the
// main request is reverted to the no-compression body, no compression tool
// surface is advertised, and any compression tool call is no longer
// intercepted. For a session with no active fold the body is the client's
// original bytes, byte-identical to the compression-disabled path; a session
// with a persisted fold keeps its compressed prefix so the cache survives.
func (e *Engine) DisableCompression(p *Prepared) {
	if p == nil {
		return
	}
	p.DecisionPrompt = ""
	p.NudgeDirective = ""
	p.InjectedTools = nil
	switch {
	case activeBlocks(p.State) == 0:
		p.Body = append([]byte(nil), p.OriginalBody...)
	case len(p.noCompressionBody) > 0:
		p.Body = append([]byte(nil), p.noCompressionBody...)
	default:
		p.Body = append([]byte(nil), p.OriginalBody...)
	}
	e.observePrefix(p, prefixStageNoCompression, p.Body)
}

// HasPendingDecision reports whether the gateway must run the side-channel
// decision before forwarding p.
func (p *Prepared) HasPendingDecision() bool {
	return p != nil && p.DecisionPrompt != ""
}

// NudgeDecisionConfig returns the engine's resolved decision policy.
func (e *Engine) NudgeDecisionConfig() NudgeDecisionConfig {
	if e == nil {
		return DefaultNudgeDecisionConfig()
	}
	return e.decision
}
