package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
	"github.com/JingxuanC/relay-aggregator/internal/memory"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/pricing"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	"github.com/JingxuanC/relay-aggregator/internal/tools"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// relayToolContext is the per-request state of the internal Roost tool loop.
// It is never shared between requests.
type relayToolContext struct {
	registry  *tools.Registry
	protocol  wire.Protocol
	model     string
	orgID     string
	userID    string
	requestID string
	// injected is the set of Roost tool names actually advertised on this
	// request. A call outside this set is client-owned, which is what makes the
	// client win a name collision.
	injected map[string]bool
	// body is the request body with the injected definitions.
	body            []byte
	estimatedTokens int64

	usage         tools.Usage
	charges       []tools.Charge
	callsExecuted int
	rounds        int
	failures      int64
}

// toolCallKind classifies one upstream response's tool calls.
type toolCallKind int

const (
	toolCallsNone toolCallKind = iota
	toolCallsClient
	toolCallsRoost
	toolCallsMixed
)

func (c *relayToolContext) active() bool {
	return c != nil && c.registry != nil && len(c.injected) > 0
}

func (c *relayToolContext) owns(name string) bool {
	return c != nil && c.injected[name]
}

func (c *relayToolContext) classify(calls []wire.ToolCall) toolCallKind {
	if len(calls) == 0 {
		return toolCallsNone
	}
	roost, client := 0, 0
	for _, call := range calls {
		if c.owns(call.Name) {
			roost++
		} else {
			client++
		}
	}
	switch {
	case roost == 0:
		return toolCallsClient
	case client == 0:
		return toolCallsRoost
	default:
		return toolCallsMixed
	}
}

func (c *relayToolContext) canExecuteMore() bool {
	if c == nil || c.registry == nil {
		return false
	}
	return c.rounds < c.registry.MaxRounds() && c.callsExecuted < c.registry.MaxCallsPerRequest()
}

// prepareToolContext injects the enabled Roost definitions into the request
// body. A nil context means the request takes the original byte-for-byte path.
// Model-decided memory tools require an explicit session header (when
// memory.require_session is true, the default); without one they are removed
// from this request's advertised surface and cannot be executed.
func (h *Handler) prepareToolContext(protocol upstream.Protocol, model, requestID, orgID, userID string, sessionPresent, skipMemory bool, body []byte) (*relayToolContext, error) {
	registry := h.deps.Tools
	if registry == nil || !registry.Enabled() || !registry.AllowsModel(model) {
		return nil, nil
	}
	if skipMemory || (h.memorySessionRequired() && !sessionPresent) {
		registry = registry.Without(memory.ToolNames()...)
		if registry == nil || !registry.Enabled() {
			return nil, nil
		}
	}
	injectedBody, injected, err := tools.InjectTools(body, engineProtocol(protocol), registry.Definitions())
	if err != nil {
		return nil, err
	}
	if len(injected) == 0 {
		return nil, nil
	}
	names := make(map[string]bool, len(injected))
	for _, name := range injected {
		names[name] = true
	}
	delta := len(injectedBody) - len(body)
	if delta < 0 {
		delta = 0
	}
	return &relayToolContext{
		registry:        registry,
		protocol:        engineProtocol(protocol),
		model:           model,
		orgID:           orgID,
		userID:          userID,
		requestID:       requestID,
		injected:        names,
		body:            injectedBody,
		estimatedTokens: (int64(delta) + 3) / 4,
	}, nil
}

// runAttemptsWithTools is the outer loop around the existing retry and
// compression loops. It intercepts responses whose only tool calls belong to
// the Roost registry, executes them with the platform provider, appends the
// tool results and re-sends upstream. The client only sees the model's final
// answer.
//
// Fail-open rules (Phase 1):
//   - no Roost calls: the response is forwarded unchanged;
//   - client-only calls: forwarded unchanged;
//   - mixed client + Roost calls: forwarded unchanged (the design's fail-open);
//   - a budget exhaustion appends tool_result errors and sends one final round
//     without the Roost tools, so a hidden tool_use cannot leak to the client.
func (h *Handler) runAttemptsWithTools(
	ctx context.Context,
	requestID string,
	req *relayRequest,
	body []byte,
	originalBody []byte,
	forwardHeaders http.Header,
	currency, strategy string,
	snap router.Snapshot,
	initial router.Decision,
	mode pricing.Mode,
	inputEstimate, outputCap int64,
	requestStart time.Time,
	sse *sseWriter,
	prepared *engine.Prepared,
	toolCtx *relayToolContext,
	acpTurn *acpTurn,
) loopResult {
	acpLoop := acpTurn != nil && acpTurn.toolsOn && !acpTurn.shadow
	if !toolCtx.active() && !acpLoop {
		return h.runAttemptsWithCompression(ctx, requestID, req, body, originalBody, forwardHeaders, currency, strategy, snap, initial, mode, inputEstimate, outputCap, requestStart, sse, prepared, nil)
	}
	if toolCtx == nil {
		toolCtx = &relayToolContext{
			protocol:  engineProtocol(req.protocol),
			model:     req.model,
			requestID: requestID,
			injected:  map[string]bool{},
		}
	}
	defer h.logToolUsage(requestID, req.model, toolCtx)

	costs := &attemptCosts{}
	var hold *streamCapture
	if req.stream {
		hold = newStreamCapture(req.protocol, sse)
	}
	deliver := func(result loopResult) loopResult {
		if hold != nil {
			hold.replay()
		}
		costs.apply(&result)
		// The breakdown is attached on every exit path so a fail-open response
		// after some successful calls still settles exactly those calls.
		result.ToolCharges = toolCtx.billingCharges()
		return result
	}

	currentBody := body
	finalRoundSent := false
	for {
		if hold != nil {
			hold.lines = nil
		}
		result := h.runAttemptsWithCompression(ctx, requestID, req, currentBody, originalBody, forwardHeaders, currency, strategy, snap, initial, mode, inputEstimate, outputCap, requestStart, sse, prepared, hold)
		costs.add(result.Attempts)

		var calls []wire.ToolCall
		var parseErr error
		if req.stream {
			if result.Stream == nil || !result.Stream.SawDone {
				return deliver(result)
			}
			calls, parseErr = tools.ParseStreamToolCalls(engineProtocol(req.protocol), hold.lines)
		} else {
			if result.Success == nil {
				return deliver(result)
			}
			calls, parseErr = tools.ParseResponseToolCalls(engineProtocol(req.protocol), result.Success.Body)
		}
		if parseErr != nil {
			h.log(observability.LevelWarn, "roost tool response parse failed", observability.Fields{
				RequestID: requestID, Model: req.model, Status: "fail_open", ErrorCode: "tool_parse_failed",
			})
			return deliver(result)
		}

		kind := classifyToolCalls(toolCtx, acpTurn, calls)
		switch kind {
		case toolCallsNone, toolCallsClient:
			return deliver(result)
		case toolCallsMixed:
			h.log(observability.LevelWarn, "roost and client tool calls mixed", observability.Fields{
				RequestID: requestID, Model: req.model, Status: "fail_open", ErrorCode: "mixed_tool_calls",
			})
			return deliver(result)
		}

		if finalRoundSent {
			// The Roost tools were already withdrawn; a further call cannot be
			// executed without unbounded looping. Forward the response as a
			// last-resort fail-open.
			h.log(observability.LevelWarn, "roost tool call after final round", observability.Fields{
				RequestID: requestID, Model: req.model, Status: "fail_open", ErrorCode: "round_limit",
			})
			return deliver(result)
		}

		toolCtx.rounds++
		remaining := 8 - toolCtx.callsExecuted
		if toolCtx.registry != nil {
			remaining = toolCtx.registry.MaxCallsPerRequest() - toolCtx.callsExecuted
		}
		execute := len(calls)
		if execute > remaining {
			execute = remaining
		}
		results := make([][]byte, len(calls))
		if execute > 0 {
			copy(results, h.executeRoostToolCalls(ctx, toolCtx, acpTurn, calls[:execute]))
		}
		for i := execute; i < len(calls); i++ {
			results[i] = tools.LimitErrorContent(calls[i].Name)
			toolCtx.failures++
		}

		offerTools := toolCtx.rounds < 4 && toolCtx.callsExecuted < 8
		if toolCtx.registry != nil {
			offerTools = toolCtx.canExecuteMore()
		}
		// Re-advertise the compression tools only while the fold budget allows.
		// They are removed once the budget is spent, the request is on its final
		// round, or ACP is not driving this turn: a call rendered against the
		// pre-tool conversation would drop the exchange we just appended.
		keepCompression := offerTools && acpTurn != nil && !acpTurn.shadow &&
			acpTurn.toolsOn && acpTurn.folds < acpTurn.maxFolds
		remove := make(map[string]bool, len(toolCtx.injected)+4)
		if !keepCompression {
			for _, name := range wire.CompressionToolNames() {
				remove[name] = true
			}
		}
		if !offerTools {
			for name := range toolCtx.injected {
				remove[name] = true
			}
			finalRoundSent = true
		}
		if acpTurn != nil {
			acpTurn.dropTools(remove)
		}
		baseBody := currentBody
		if acpTurn != nil && len(acpTurn.compacted) > 0 {
			baseBody = acpTurn.compacted
			acpTurn.compacted = nil
		} else if len(result.FinalRequestBody) > 0 {
			// Compression may have rewritten the request in an inner round;
			// append the tool exchange to what the model actually saw.
			baseBody = result.FinalRequestBody
		}
		followup, err := tools.BuildFollowup(toolCtx.protocol, baseBody, calls, results, remove)
		if err != nil {
			h.log(observability.LevelWarn, "roost tool follow-up render failed", observability.Fields{
				RequestID: requestID, Model: req.model, Status: "fail_open", ErrorCode: "tool_render_failed",
			})
			return deliver(result)
		}
		// Per-round budget: the reservation covers one extra round of input
		// headroom. A follow-up beyond that basis cannot be settled against the
		// reservation, so stop advertising tools, make this the final round and
		// record why. Fail-open: the client still gets the answer.
		if acpTurn != nil && acpTurn.reservedInputBasis > 0 && estimateBodyTokens(followup) > acpTurn.reservedInputBasis {
			h.log(observability.LevelWarn, "acp follow-up over reservation basis", observability.Fields{
				RequestID: requestID, Model: req.model, Status: "final_round",
				ErrorCode:      "acp_followup_over_basis",
				ACPTokensAfter: estimateBodyTokens(followup),
			})
			finalRoundSent = true
			for name := range toolCtx.injected {
				remove[name] = true
			}
			for _, name := range wire.CompressionToolNames() {
				remove[name] = true
			}
			if rebuilt, rebuildErr := tools.BuildFollowup(toolCtx.protocol, baseBody, calls, results, remove); rebuildErr == nil {
				followup = rebuilt
			}
		}
		currentBody = followup
	}
}

// executeRoostToolCalls runs one round's calls in order. Every call produces a
// tool_result; a provider failure never aborts the user request. Only a
// successful call contributes to the usage counters.
// estimateBodyTokens is the same conservative byte/4 estimate the pipeline uses
// before the upstream reports authoritative usage.
func estimateBodyTokens(body []byte) int64 {
	return int64((len(body) + 3) / 4)
}

func classifyToolCalls(toolCtx *relayToolContext, turn *acpTurn, calls []wire.ToolCall) toolCallKind {
	if len(calls) == 0 {
		return toolCallsNone
	}
	owned, client := 0, 0
	for _, call := range calls {
		if toolCallOwned(toolCtx, turn, call.Name) {
			owned++
		} else {
			client++
		}
	}
	switch {
	case owned == 0:
		return toolCallsClient
	case client == 0:
		return toolCallsRoost
	default:
		return toolCallsMixed
	}
}

func toolCallOwned(toolCtx *relayToolContext, turn *acpTurn, name string) bool {
	if turn != nil && turn.toolsOn && !turn.shadow && acpOwnsTool(name) && turn.ownsTool(name) {
		// Once the fold budget is spent the tool is no longer advertised; a
		// late call is treated as a client-owned call and forwarded untouched.
		if name == acp.CompressToolName && !turn.canFold() {
			return false
		}
		return true
	}
	return toolCtx != nil && toolCtx.owns(name)
}

func (h *Handler) executeRoostToolCalls(ctx context.Context, toolCtx *relayToolContext, acpTurn *acpTurn, calls []wire.ToolCall) [][]byte {
	results := make([][]byte, len(calls))
	for i, call := range calls {
		started := h.now()
		if acpTurn != nil && acpOwnsTool(call.Name) {
			results[i] = h.executeACPTool(ctx, acpTurn, call)
			toolCtx.callsExecuted++
			continue
		}
		if toolCtx.registry == nil {
			results[i] = tools.ErrorContent(call.Name, tools.ErrorCodeUnknownTool, "tool is not available")
			toolCtx.failures++
			continue
		}
		result, err := toolCtx.registry.Execute(ctx, tools.Call{
			ID:        call.ID,
			Name:      call.Name,
			Input:     json.RawMessage(call.Arguments),
			Model:     toolCtx.model,
			OrgID:     toolCtx.orgID,
			UserID:    toolCtx.userID,
			RequestID: toolCtx.requestID,
		})
		latency := h.now().Sub(started).Milliseconds()
		toolCtx.callsExecuted++
		// Success is independent of billability: a free tool (model-decided
		// memory) is a successful call and still contributes content-free usage.
		succeeded := err == nil && result.ErrorCode == ""
		if succeeded {
			if result.Usage.Empty() {
				result.Usage = tools.Usage{Calls: 1}
			}
			toolCtx.usage.Add(result.Usage)
			// One charge per executed successful billable call. A free tool is
			// never in the price book, so ChargeFor returns false.
			if charge, ok := toolCtx.registry.ChargeFor(call.Name, result.Usage); ok && result.Billable {
				toolCtx.charges = append(toolCtx.charges, charge)
			}
		} else {
			toolCtx.failures++
		}
		if len(result.Content) == 0 {
			result.Content = tools.ErrorContent(call.Name, tools.ErrorCodeProviderError, "tool produced no result")
		}
		results[i] = result.Content

		status := "ok"
		code := result.ErrorCode
		failed := int64(0)
		if !succeeded {
			status = "error"
			failed = 1
			if code == "" {
				code = tools.ErrorCodeProviderError
			}
		}
		h.log(observability.LevelInfo, "tool call", observability.Fields{
			RequestID:    toolCtx.requestID,
			SubjectRef:   toolCtx.orgID,
			Model:        toolCtx.model,
			ToolName:     call.Name,
			Status:       status,
			ErrorCode:    code,
			HTTPStatus:   result.HTTPStatus,
			LatencyMS:    latency,
			ToolCalls:    result.Usage.Calls,
			ToolPages:    result.Usage.Pages,
			ToolSeconds:  result.Usage.Seconds,
			ToolChars:    result.Usage.Characters,
			ToolFailures: failed,
			ToolRounds:   toolCtx.rounds,
		})
		if h.memoryModelDecided() && h.isMemoryTool(call.Name) {
			// Content-free memory-specific record: tool name, stable kind,
			// outcome, latency and metered calls only. Arguments and results are
			// never logged.
			kind := memoryKindOf(call)
			h.log(observability.LevelInfo, "memory tool call", observability.Fields{
				RequestID:        toolCtx.requestID,
				SubjectRef:       toolCtx.orgID,
				Model:            toolCtx.model,
				ToolName:         call.Name,
				MemoryToolKind:   kind,
				MemoryToolStatus: status,
				Status:           status,
				ErrorCode:        code,
				LatencyMS:        latency,
				ToolCalls:        result.Usage.Calls,
				ToolFailures:     failed,
				ToolRounds:       toolCtx.rounds,
			})
		}
	}
	return results
}

// isMemoryTool reports whether tool is owned by the memory provider.
func (h *Handler) isMemoryTool(tool string) bool {
	if h.deps.Tools == nil {
		return false
	}
	provider, ok := h.deps.Tools.ProviderFor(tool)
	return ok && provider.Name() == memory.ProviderName
}

// memoryKindOf returns the model-supplied memory_write kind for the content-free
// log. Only the stable enum is retained; no argument text is logged.
func memoryKindOf(call wire.ToolCall) string {
	if call.Name != memory.ToolMemoryWrite {
		return ""
	}
	var args struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
		return ""
	}
	switch args.Kind {
	case memory.MemoryWriteKindDecision, memory.MemoryWriteKindRemember:
		return args.Kind
	default:
		return ""
	}
}

// billingCharges converts the per-call metering into the settlement contract
// shape. The returned slice is a copy; the loop context stays request-local.
func (c *relayToolContext) billingCharges() []billing.ToolCharge {
	if c == nil || len(c.charges) == 0 {
		return nil
	}
	out := make([]billing.ToolCharge, 0, len(c.charges))
	for _, charge := range c.charges {
		out = append(out, billing.ToolCharge{
			Tool:              charge.Tool,
			Unit:              string(charge.Unit),
			Quantity:          charge.Quantity,
			UnitPriceMicro:    charge.UnitPriceMicro,
			AmountMinor:       charge.AmountMinor,
			ProviderCostMicro: charge.ProviderCostMicro,
			Status:            charge.Status,
		})
	}
	return out
}

// addReservationMinor folds the priced-tool headroom into the token
// reservation. It returns false only on arithmetic overflow. Free mode and a
// non-tool request add exactly zero, so a disabled tool surface never
// over-reserves.
func (c *relayToolContext) addReservationMinor(amount int64) (int64, bool) {
	if !c.active() || !c.registry.Priced() {
		return amount, true
	}
	extra, ok := c.registry.ReservationMinor()
	if !ok {
		return 0, false
	}
	return tools.AddAmount(amount, extra)
}

// logToolUsage records the request's content-free tool metering and, in priced
// mode, the aggregate settlement breakdown.
func (h *Handler) logToolUsage(requestID, model string, toolCtx *relayToolContext) {
	if toolCtx == nil || (toolCtx.callsExecuted == 0 && toolCtx.failures == 0) {
		return
	}
	var chargeAmount, providerCost int64
	for _, charge := range toolCtx.charges {
		chargeAmount += charge.AmountMinor
		providerCost += charge.ProviderCostMicro
	}
	h.log(observability.LevelInfo, "tool usage", observability.Fields{
		RequestID:             requestID,
		Model:                 model,
		Status:                "tool_loop",
		ToolCalls:             toolCtx.usage.Calls,
		ToolPages:             toolCtx.usage.Pages,
		ToolSeconds:           toolCtx.usage.Seconds,
		ToolChars:             toolCtx.usage.Characters,
		ToolRounds:            toolCtx.rounds,
		ToolFailures:          toolCtx.failures,
		ToolChargeAmountMinor: chargeAmount,
		ToolProviderCostMicro: providerCost,
	})
}
