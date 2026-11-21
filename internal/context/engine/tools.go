package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// ToolTurn is the outcome of inspecting one upstream response for compression
// tool calls.
type ToolTurn struct {
	// Done means no compression tool needed to run: the response is final and
	// may be forwarded to the client unchanged.
	Done bool
	// FollowupBody is the request body for the next upstream round when Done is
	// false.
	FollowupBody []byte
	// Calls names the compression tools that were executed, in order.
	Calls []string
	// Rounds is the number of compression rounds executed so far.
	Rounds int
}

// HandleUpstreamResponse inspects a non-stream upstream response. If the model
// called an injected compression tool (and only compression tools), the tools
// are executed against the core/state and a follow-up request body is rendered.
// Client tool calls pass through untouched (Done=true).
func (e *Engine) HandleUpstreamResponse(ctx context.Context, p *Prepared, body []byte) (turn *ToolTurn, err error) {
	if e == nil || p == nil || p.Shadow {
		return &ToolTurn{Done: true}, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			turn = nil
			err = fmt.Errorf("engine: handle response panic: %v", recovered)
			e.observe(Event{Kind: EventFailOpen, Protocol: string(p.Protocol), Model: p.Model, Result: "panic", Error: "panic"})
		}
	}()

	adapter, err := wire.NewAdapter(p.Protocol)
	if err != nil {
		return nil, err
	}
	usage, calls, err := adapter.ParseResponse(body)
	if err != nil {
		return nil, err
	}
	if usage != nil {
		p.UpstreamUsage = usageFromWire(*usage)
	}
	return e.handleCalls(ctx, p, adapter, calls)
}

// HandleStreamToolCalls inspects the buffered SSE lines of one completed
// upstream stream. The caller must only invoke it once the stream reached its
// terminal event; incomplete streams must be forwarded as-is.
//
// The lines are the exact sink lines the relay would have forwarded (chat
// "data: ..." lines, or every raw native line).
func (e *Engine) HandleStreamToolCalls(ctx context.Context, p *Prepared, lines [][]byte) (turn *ToolTurn, err error) {
	if e == nil || p == nil || p.Shadow {
		return &ToolTurn{Done: true}, nil
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			turn = nil
			err = fmt.Errorf("engine: handle stream panic: %v", recovered)
			e.observe(Event{Kind: EventFailOpen, Protocol: string(p.Protocol), Model: p.Model, Result: "panic", Error: "panic"})
		}
	}()

	adapter, err := wire.NewAdapter(p.Protocol)
	if err != nil {
		return nil, err
	}
	acc := wire.NewStreamAcc(p.Protocol)
	for _, line := range lines {
		if _, _, parseErr := adapter.ParseStreamLine(line, acc); parseErr != nil {
			return nil, parseErr
		}
	}
	if acc.HasUsage() {
		p.UpstreamUsage = usageFromWire(acc.Usage())
	}
	calls := acc.FinishedToolCalls()
	// A terminal stream can omit the per-call completion marker. Never risk
	// forwarding an injected compression tool call to the client: if any
	// injected call is present, treat the whole set as actionable.
	for _, call := range acc.ToolCalls() {
		if p.InjectedTools[call.Name] {
			calls = acc.ToolCalls()
			break
		}
	}
	return e.handleCalls(ctx, p, adapter, calls)
}

// UpstreamUsage returns the last observed upstream usage for p.
func (p *Prepared) UpstreamUsageValue() Usage {
	if p == nil {
		return Usage{}
	}
	return p.UpstreamUsage
}

func usageFromWire(u wire.Usage) Usage {
	return Usage{
		Input:      u.Input,
		Output:     u.Output,
		CacheRead:  u.CacheRead,
		CacheWrite: u.CacheWrite,
	}.Normalize()
}

func (e *Engine) handleCalls(ctx context.Context, p *Prepared, adapter wire.Adapter, calls []wire.ToolCall) (*ToolTurn, error) {
	if p.ToolLoopStopped {
		// The fold is already applied; this round was rendered without the
		// compression tools. Never forward a compression tool call from a
		// previous body, but otherwise pass the response through.
		return &ToolTurn{Done: true, Rounds: p.Rounds}, nil
	}
	if len(calls) == 0 {
		return &ToolTurn{Done: true, Rounds: p.Rounds}, nil
	}
	var compressionCalls []wire.ToolCall
	mixed := false
	for _, call := range calls {
		if p.InjectedTools[call.Name] {
			compressionCalls = append(compressionCalls, call)
		} else {
			// A client-owned tool call. The relay cannot execute it, so mixing
			// it with compression calls is not supported: fail open instead of
			// silently dropping the client's call.
			mixed = true
		}
	}
	if len(compressionCalls) == 0 {
		// Only client tools (or no tools): the response is forwarded unchanged.
		return &ToolTurn{Done: true, Rounds: p.Rounds}, nil
	}
	if mixed {
		if p.Applied {
			return e.finalizeCompressedLoop(ctx, p, adapter)
		}
		return nil, ErrMixedToolCalls
	}
	if p.Rounds >= p.MaxRounds || p.MaxRounds <= 0 {
		if p.Applied {
			// billion-context keeps the already-applied fold when the tool loop
			// budget is exhausted; it stops injecting the compression tools and
			// lets the model answer over the compressed view. Rolling the state
			// back and resending the original body (the old fail-open) threw
			// away the fold and destroyed the next turn's cache prefix.
			return e.finalizeCompressedLoop(ctx, p, adapter)
		}
		return nil, ErrRoundLimit
	}

	results, err := e.executeToolCalls(ctx, p, compressionCalls)
	if err != nil {
		return nil, err
	}
	messages := cloneCoreMessages(p.WorkingMessages)
	for _, call := range compressionCalls {
		messages = append(messages, toolCallMessage(p.Protocol, call))
	}
	for i, call := range compressionCalls {
		var resultJSON []byte
		if i < len(results) {
			resultJSON = results[i]
		}
		if len(resultJSON) == 0 {
			resultJSON = []byte(`{"ok":false,"error":{"code":"tool_error","message":"tool produced no result"}}`)
		}
		messages, err = adapter.RenderToolResult(call, resultJSON, messages)
		if err != nil {
			return nil, err
		}
	}

	// One fold per turn (billion-context: one compress per nudge re-fire). A
	// successful fold clears the growth baseline, so there is no measured
	// increment left to fold in this turn. Continuing the loop would re-offer
	// the compression tools, let the model call compress again (rejected by the
	// guard) and rewrite the wire — the exact 2-3-round churn that invalidates
	// the Anthropic cache prefix. The final round keeps the tool_use/tool_result
	// pair (the wire requires a result for every call) but drops the whole
	// compression surface so no second fold can run.
	if p.Applied {
		p.Rounds++
		return e.finalizeFoldRound(ctx, p, adapter, messages)
	}

	tools, injected := injectCompressionTools(p.Request.Tools)
	if len(injected) == 0 {
		return nil, ErrNoCompressionTools
	}
	// The follow-up keeps the hidden tools available for a second compression
	// and re-renders the same stable head: p.Request is the client's original
	// request, so it never contains the doctrine that the first render injected
	// as a trailing note. The nudge is intentionally not repeated (it applies to
	// the first turn only), but the standing notes are: they are wire-ephemeral
	// and must sit at the same offset on every round so the cached prefix holds.
	renderOpts := wire.RenderOptions{
		Tools: tools,
	}
	if p.Protocol == core.ProtocolAnthropic {
		renderOpts.StableSystem = p.AnchoredSystem
		renderOpts.SystemNotes = append([]string(nil), p.TailNotes...)
		renderOpts.CacheMarks = p.CacheMarks
		renderOpts.CacheSystem = p.StampSystemCacheControl
		renderOpts.NudgePlacement = wire.TailBeforeTrailingSystemRun
	} else if injected[wire.ToolCompress] {
		renderOpts.SystemAppend = core.SystemDoctrine
	}
	body, err := adapter.RenderRequest(p.Request, messages, renderOpts)
	if err != nil {
		return nil, err
	}
	p.WorkingMessages = messages
	p.Rounds++
	e.observePrefix(p, prefixStageToolRound, body)

	if saveErr := e.saveState(ctx, p); saveErr != nil {
		return nil, fmt.Errorf("engine: save state after tool round: %w", saveErr)
	}

	names := make([]string, 0, len(compressionCalls))
	for _, call := range compressionCalls {
		names = append(names, call.Name)
	}
	e.observe(Event{
		Kind:       EventTool,
		Protocol:   string(p.Protocol),
		Model:      p.Model,
		Result:     "executed",
		Tool:       strings.Join(names, ","),
		Rounds:     p.Rounds,
		SessionRef: sessionRef(p.SessionKey),
	})
	return &ToolTurn{FollowupBody: body, Calls: names, Rounds: p.Rounds}, nil
}

// executeToolCalls runs every compression tool and returns one JSON result per
// call, in order. A tool-level failure is reported to the model as a result
// object; it is not an engine failure.
func (e *Engine) executeToolCalls(ctx context.Context, p *Prepared, calls []wire.ToolCall) ([][]byte, error) {
	results := make([][]byte, len(calls))
	for i, call := range calls {
		input, err := call.Input()
		if err != nil {
			results[i] = toolError("invalid_arguments", err.Error(), nil)
			continue
		}
		switch call.Name {
		case wire.ToolCompress:
			results[i] = e.executeCompress(ctx, p, input)
		case wire.ToolDecompress:
			results[i] = e.executeDecompress(ctx, p, input)
		case wire.ToolSearchContext:
			results[i] = e.executeSearch(p, input)
		case wire.ToolACPStatus:
			results[i] = e.executeStatus(p)
		default:
			results[i] = toolError("unknown_tool", "unknown compression tool", nil)
		}
		var probe struct {
			OK    bool `json:"ok"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(results[i], &probe) == nil && !probe.OK {
			code := probe.Error.Code
			if code == "" {
				code = "tool_error"
			}
			e.observe(Event{
				Kind:       EventTool,
				Protocol:   string(p.Protocol),
				Model:      p.Model,
				RequestID:  p.RequestID,
				SessionRef: sessionRef(p.SessionKey),
				Result:     call.Name,
				Error:      code,
			})
		}
	}
	return results, nil
}

func (e *Engine) executeCompress(ctx context.Context, p *Prepared, input map[string]any) []byte {
	// Cache/prefix stability guard: once a session has an active compression
	// block, do not re-compress the same history just because the model asks.
	// A stateless client resends the full transcript every turn; without this
	// guard the model re-summarises the same range, changing the upstream prefix
	// and destroying the provider's prompt cache. Only a genuinely new increment
	// (growth since the last compression) may open a new block.
	if activeBlocks(p.State) > 0 {
		view := e.countMessages(ctx, p.WorkingMessages, p.Model)
		// Measure against the meter the last fold was armed from
		// (NudgeState.LastCompressionBaselineTokens), not against the number of
		// tokens the fold removed. The old comparison was meaningless and
		// allowed the model to re-fold the same history every round.
		baseline := p.State.Nudge.LastCompressionBaselineTokens
		if baseline <= 0 {
			baseline = p.State.Nudge.BaselineTokens
		}
		if baseline <= 0 {
			baseline = p.ContextTokens
		}
		floor := core.EffectiveGrowthFloorTokens(e.coreCfg)
		if floor <= 0 {
			floor = e.coreCfg.GrowthFloorTokens
		}
		if view-baseline < floor {
			payload := map[string]any{
				"ok":    false,
				"error": map[string]any{"code": "no_new_increment", "message": "the covered history is already compressed and no new increment is large enough to fold; answer without another compression"},
			}
			return marshalToolResult(payload)
		}
	}
	ranges, diag := core.ParseCompressArgs(input)
	if len(ranges) == 0 {
		e.observe(Event{Kind: EventTool, Protocol: string(p.Protocol), Model: p.Model, RequestID: p.RequestID,
			Result: "compress_parse", Error: fmt.Sprintf("%s keys=%v reasons=%v", diag.Kind, diag.Keys, diag.InvalidReasons)})
		payload := map[string]any{
			"ok":     false,
			"error":  map[string]any{"code": "parse_error", "message": "no usable compression range was recovered"},
			"detail": diag,
		}
		return marshalToolResult(payload)
	}

	// Rebuild the visible view first: WorkingMessages may still contain the
	// previous round's hidden tool exchange, which the model could not have
	// cited in a range.
	e.refreshWorking(ctx, p)
	before := e.countMessages(ctx, p.WorkingMessages, p.Model)
	previousBlocks := len(p.State.Blocks)
	state, apply, err := e.kernel.ApplyCompression(ranges, p.WorkingMessages, p.State, e.coreCfg)
	if err != nil {
		code := "apply_error"
		var applyErr *core.ApplyError
		if errors.As(err, &applyErr) {
			code = applyErr.Code
		}
		payload := map[string]any{
			"ok":    false,
			"error": map[string]any{"code": code, "message": err.Error()},
		}
		return marshalToolResult(payload)
	}
	p.State = state
	// The upstream meter that armed this fold is the growth reference the
	// next request's re-fold guard measures against. Fall back to the local
	// pre-fold view count when the session had no measurement.
	if p.DecisionTokens > 0 {
		p.State.Nudge.LastCompressionBaselineTokens = p.DecisionTokens
	} else if before > 0 {
		p.State.Nudge.LastCompressionBaselineTokens = before
	}
	p.State.Nudge.LastCompressionTurn = p.State.Nudge.TurnIndex
	// The post-fold refresh runs the kernel over the compressed view. Its
	// tokenCount is a LOCAL estimate of the follow-up payload, not the next
	// client turn's upstream meter; refreshWorking preserves this fold's
	// NudgeState (baseline cleared, compression stamps set) and the next
	// Prepare re-baselines from its upstream meter.
	e.refreshWorking(ctx, p)
	after := e.countMessages(ctx, p.WorkingMessages, p.Model)

	created := make([]string, 0, apply.BlocksCreated)
	if len(p.State.Blocks) > previousBlocks {
		for _, block := range p.State.Blocks[previousBlocks:] {
			created = append(created, block.BlockID)
		}
	}
	debugState("compress.applied", p.SessionKey, p.State)
	p.Applied = true
	p.BeforeTokens = before
	p.AfterTokens = after
	p.compressionSeq++
	p.Compressions = append(p.Compressions, session.CompressionRecord{
		RequestID:      compressionRecordID(p, p.compressionSeq),
		Ranges:         append([]core.Range(nil), ranges...),
		BeforeTokens:   before,
		AfterTokens:    after,
		BillableTokens: p.BillableInputTokens,
	})

	payload := map[string]any{
		"ok":                true,
		"blocks_created":    apply.BlocksCreated,
		"blocks":            created,
		"tokens_compressed": apply.TokensCompressed,
		"before_tokens":     before,
		"after_tokens":      after,
	}
	return marshalToolResult(payload)
}

func (e *Engine) executeDecompress(ctx context.Context, p *Prepared, input map[string]any) []byte {
	blockID := stringFor(input, "blockId", "block_id", "block")
	if strings.TrimSpace(blockID) == "" {
		return toolError("invalid_arguments", "blockId is required", nil)
	}
	block, refs, err := e.kernel.Decompress(blockID, p.State)
	if err != nil {
		return toolError("unknown_block", err.Error(), nil)
	}
	// The core intentionally leaves "restore to the wire" to the host. The
	// engine injects the originals as one internal user message for this
	// follow-up round instead of clearing the block: the summary remains the
	// durable view and the model gets the exact detail it asked for.
	e.refreshWorking(ctx, p)
	restored := e.restoredContextText(p, block, refs)
	if restored != "" {
		p.WorkingMessages = append(p.WorkingMessages, core.Message{
			Role:        "user",
			ContentType: "text",
			Text:        restored,
		})
	}
	payload := map[string]any{
		"ok":       true,
		"block_id": block.BlockID,
		"topic":    block.Topic,
		"restored": refs,
		"injected": restored != "",
	}
	return marshalToolResult(payload)
}

func (e *Engine) executeSearch(p *Prepared, input map[string]any) []byte {
	query := stringFor(input, "query", "q", "text")
	if strings.TrimSpace(query) == "" {
		return toolError("invalid_arguments", "query is required", nil)
	}
	hits := e.kernel.Search(query, p.State, p.WorkingMessages)
	limit := int(int64For(input, 10, "limit", "max_results"))
	if limit <= 0 || limit > len(hits) {
		limit = len(hits)
	}
	payload := map[string]any{
		"ok":   true,
		"hits": hits[:limit],
	}
	return marshalToolResult(payload)
}

func (e *Engine) executeStatus(p *Prepared) []byte {
	report := e.kernel.Status(p.State, p.ContextTokens, e.coreCfg)
	blocks := make([]map[string]any, 0, len(report.ActiveBlocks))
	for _, block := range report.ActiveBlocks {
		blocks = append(blocks, map[string]any{
			"block_id": block.BlockID,
			"tier":     block.Tier,
			"topic":    block.Topic,
			"tokens":   core.EstimateTokens(block.Summary),
		})
	}
	payload := map[string]any{
		"ok":            true,
		"token_count":   report.TokenCount,
		"composition":   report.Composition,
		"active_blocks": blocks,
		"compressible":  report.CompressibleRanges,
	}
	return marshalToolResult(payload)
}

// restoredContextText formats the original messages covered by a block. The
// engine looks them up in the client transcript (which is the authoritative
// copy for the current request); missing messages are omitted rather than
// invented.
func (e *Engine) restoredContextText(p *Prepared, block *core.Block, refs []string) string {
	if block == nil || len(block.EffectiveMessageIDs) == 0 {
		return ""
	}
	wanted := make(map[string]bool, len(block.EffectiveMessageIDs))
	for _, key := range block.EffectiveMessageIDs {
		wanted[key] = true
	}
	refFor := make(map[string]string, len(refs))
	// The refs returned by Decompress are ordered by coverage; pair them with
	// effective-message keys in the same order.
	for i, key := range block.EffectiveMessageIDs {
		if i < len(refs) {
			refFor[key] = refs[i]
		}
	}
	var builder strings.Builder
	builder.WriteString("[Restored context from compressed block ")
	builder.WriteString(block.BlockID)
	if block.Topic != "" {
		builder.WriteString(" — ")
		builder.WriteString(block.Topic)
	}
	builder.WriteString("]\n")
	count := 0
	for _, message := range p.SourceMessages {
		key := core.MessageKey(message)
		if !wanted[key] {
			continue
		}
		ref := refFor[key]
		if ref == "" {
			ref = key
		}
		builder.WriteString(ref)
		builder.WriteString(" (")
		builder.WriteString(message.Role)
		builder.WriteString("): ")
		builder.WriteString(message.Text)
		builder.WriteString("\n")
		count++
	}
	if count == 0 {
		return ""
	}
	return builder.String()
}

// refreshWorking re-runs the pure pipeline over the current outbound view with
// the current state. This makes compression and decompression visible in the
// follow-up request without mutating the client's transcript.
//
// The view is rebuilt from the persisted transcript (snapshot render) whenever
// possible, NOT taken from Prepare's pre-fold view. The transcript is the
// outbound prefix authority (billion-context #3756): the next steady turn
// renders its prefix from those rows, so a fold round that rendered from the
// client view instead would emit a body whose summary-anchor position / row
// grouping / ref spelling the next turn then rewrites — a guaranteed cache
// miss at the fold seam. Rebuilding here keeps the fold round's stable prefix
// byte-identical to the reuse turn's.
func (e *Engine) refreshWorking(ctx context.Context, p *Prepared) {
	tokenCount := p.ContextTokens
	if tokenCount <= 0 {
		tokenCount = p.BillableInputTokens
	}
	view := p.ViewMessages
	if snapshot := core.BuildSnapshotView(p.SourceMessages, p.State); snapshot.Rendered && snapshot.LostTail == 0 {
		view = snapshot.Messages
		p.ViewMessages = cloneCoreMessages(view)
	}
	if len(view) == 0 {
		view = p.SourceMessages
	}
	// A tool round is not a new client turn: ProcessTurn's trigger bookkeeping
	// (turn epoch, idle/cooldown counters, growth baseline stamps) belongs to
	// Prepare. Keep the NudgeState owned by Prepare so a follow-up render can
	// never re-baseline the growth reference with a local estimate.
	triggerState := p.State.Nudge
	result := e.kernel.ProcessTurn(view, p.State, e.coreCfg, tokenCount)
	result.State.Nudge = triggerState
	p.State = result.State
	p.WorkingMessages = cloneCoreMessages(result.Messages)
	p.Nudge = result.Nudge
	counted, raw := e.countMessagesRaw(ctx, result.Messages, p.Model)
	if counted > 0 {
		p.ContextTokens = counted
		p.RawContextTokens = raw
	} else {
		p.ContextTokens = tokenCount
		p.RawContextTokens = tokenCount
	}
}

// countMessages is the advisory token count used for compression thresholds.
// A tokenizer failure yields 0 (the caller falls back to the last known count)
// rather than failing the compression round.
func (e *Engine) countMessages(ctx context.Context, messages []core.Message, model string) int64 {
	tokens, _ := e.countMessagesRaw(ctx, messages, model)
	return tokens
}

// countMessagesRaw returns both the calibrated (billing) count and the raw
// uncalibrated count for one message list. Preflight sizes its window bands on
// the RAW count: the calibration factor exists to price a request, and applying
// a default prior before any real measurement would under-size the payload
// against a window expressed in true provider tokens.
func (e *Engine) countMessagesRaw(ctx context.Context, messages []core.Message, model string) (tokens, raw int64) {
	result, err := e.tokenizer.CountMessages(ctx, model, messages)
	if err != nil || result.Tokens < 0 {
		return 0, 0
	}
	raw = result.RawTokens
	if raw <= 0 {
		raw = result.Tokens
	}
	return result.Tokens, raw
}

func toolCallMessage(protocol core.Protocol, call wire.ToolCall) core.Message {
	message := core.Message{
		Role:        "assistant",
		ContentType: "tool-call",
		ToolName:    call.Name,
		ToolCallID:  call.ID,
		Text:        call.Arguments,
	}
	var raw map[string]any
	switch protocol {
	case wire.ProtocolAnthropic:
		input, _ := call.Input()
		raw = map[string]any{
			"type":  "tool_use",
			"id":    call.ID,
			"name":  call.Name,
			"input": input,
		}
	case wire.ProtocolOpenAIResponses:
		raw = map[string]any{
			"type":      "function_call",
			"call_id":   call.ID,
			"id":        call.ID,
			"name":      call.Name,
			"arguments": call.Arguments,
		}
		message.Meta = map[string]string{wire.MetaItemID: call.ID}
	default:
		raw = map[string]any{
			"type": "function",
			"id":   call.ID,
			"function": map[string]any{
				"name":      call.Name,
				"arguments": call.Arguments,
			},
		}
	}
	if raw != nil {
		if encoded, err := json.Marshal(raw); err == nil {
			if message.Meta == nil {
				message.Meta = map[string]string{}
			}
			message.Meta[wire.MetaRawBlock] = string(encoded)
		}
	}
	return message
}

func compressionRecordID(p *Prepared, seq int) string {
	if p == nil {
		return fmt.Sprintf("unknown:c%d", seq)
	}
	if p.RequestID != "" {
		return fmt.Sprintf("%s:c%d", p.RequestID, seq)
	}
	return fmt.Sprintf("%s:c%d", sessionRef(p.SessionKey), seq)
}

func marshalToolResult(payload map[string]any) []byte {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return []byte(`{"ok":false,"error":{"code":"encode_error","message":"result could not be encoded"}}`)
	}
	return encoded
}

func toolError(code, message string, detail any) []byte {
	payload := map[string]any{
		"ok":    false,
		"error": map[string]any{"code": code, "message": message},
	}
	if detail != nil {
		payload["detail"] = detail
	}
	return marshalToolResult(payload)
}

func stringFor(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := m[key]; ok {
			if text, ok := value.(string); ok {
				return text
			}
		}
	}
	return ""
}

func int64For(m map[string]any, fallback int64, keys ...string) int64 {
	for _, key := range keys {
		if value, ok := m[key]; ok {
			switch n := value.(type) {
			case float64:
				return int64(n)
			case int64:
				return n
			case int:
				return int64(n)
			case json.Number:
				if parsed, err := n.Int64(); err == nil {
					return parsed
				}
			}
		}
	}
	return fallback
}

// OnResponse is the contract-style alias for Settle. It accepts the wire usage
// shape so callers in CONTRACT.md remain source-compatible.
func (e *Engine) OnResponse(ctx context.Context, p *Prepared, usage wire.Usage) (*SettleInfo, error) {
	return e.Settle(ctx, p, usageFromWire(usage))
}

// OnToolCalls is the contract-style alias for executing a complete set of tool
// calls from an upstream response. It returns the follow-up body plus whether
// the response was final.
func (e *Engine) OnToolCalls(ctx context.Context, p *Prepared, calls []wire.ToolCall) ([]byte, bool, error) {
	if e == nil || p == nil || p.Shadow {
		return nil, true, nil
	}
	adapter, err := wire.NewAdapter(p.Protocol)
	if err != nil {
		return nil, false, err
	}
	turn, err := e.handleCalls(ctx, p, adapter, calls)
	if err != nil {
		return nil, false, err
	}
	return turn.FollowupBody, turn.Done, nil
}

// activeBlocks counts rendered compression blocks in the current state.
func activeBlocks(state core.State) int {
	n := 0
	for _, block := range state.Blocks {
		if block.Active {
			n++
		}
	}
	return n
}

// foldCacheMarks recomputes the Anthropic cache_control plan for the round that
// MATERIALIZES a fold, and persists it as the ledger the next turn starts from.
//
// Why recompute instead of reusing Prepare's plan: Prepare computed the marks
// over the PRE-fold view (billion-context prepare-anthropic.ts). That plan was
// correct for the rounds that still carried the unfolded history, but the fold
// round rewrites the prefix at the anchor, so every pre-fold cache entry is
// invalid and the mark ledger can name messages the new view no longer has.
// The fold round is the one request that must re-seed the cache for the next
// stateless reuse turn, and the two bodies can only match byte-for-byte if they
// stamp the same breakpoints on the same messages.
//
// The plan is computed over the STABLE post-fold view (p.WorkingMessages) — the
// loop's tool_use/tool_result records are ephemeral this turn and never render
// next turn — then filled to the reference's hard cap so at least one
// breakpoint survives even when the client replaces its trailing message.
// Client-managed caching wins: a nil plan (client breakpoints) is left alone.
func (e *Engine) foldCacheMarks(p *Prepared) map[string]bool {
	if p == nil {
		return nil
	}
	if p.Protocol != core.ProtocolAnthropic || !p.StampSystemCacheControl || len(p.WorkingMessages) == 0 {
		return p.CacheMarks
	}
	plan := wire.ExtendAnthropicMessageMarks(p.WorkingMessages, 0, p.State.CacheMarks, wire.AnthropicMessageMarkCap)
	p.State.CacheMarks = append([]string(nil), plan.MessageIDs...)
	p.CacheMarks = plan.Marks
	return plan.Marks
}

// finalizeCompressedLoop renders one last upstream round with the client's
// tools only (compression tools removed) so the model can answer over the
// already-applied fold instead of the relay rolling the fold back.
func (e *Engine) finalizeCompressedLoop(ctx context.Context, p *Prepared, adapter wire.Adapter) (*ToolTurn, error) {
	messages := cloneCoreMessages(p.WorkingMessages)
	renderOpts := wire.RenderOptions{Tools: p.Request.Tools}
	if p.Protocol == core.ProtocolAnthropic {
		renderOpts.StableSystem = p.AnchoredSystem
		renderOpts.SystemNotes = append([]string(nil), p.TailNotes...)
		renderOpts.CacheMarks = e.foldCacheMarks(p)
		renderOpts.CacheSystem = p.StampSystemCacheControl
		renderOpts.NudgePlacement = wire.TailBeforeTrailingSystemRun
	}
	body, err := adapter.RenderRequest(p.Request, messages, renderOpts)
	if err != nil {
		return nil, err
	}
	p.WorkingMessages = messages
	p.ToolLoopStopped = true
	e.observePrefix(p, prefixStageCompressedEnd, body)
	e.recordFoldSeam(p, body)
	if saveErr := e.saveState(ctx, p); saveErr != nil {
		return nil, fmt.Errorf("engine: save state after final fold round: %w", saveErr)
	}
	e.observe(Event{
		Kind:       EventTool,
		Protocol:   string(p.Protocol),
		Model:      p.Model,
		Result:     "loop_limit_finalize",
		Rounds:     p.Rounds,
		SessionRef: sessionRef(p.SessionKey),
	})
	return &ToolTurn{FollowupBody: body, Rounds: p.Rounds}, nil
}

// finalizeFoldRound renders the request that follows a successful fold. It
// carries the tool_use/tool_result pair produced by this round (a tool call
// without its result is not a valid wire request) but advertises only the
// client's own tools: the compression surface is gone, so the model cannot fold
// the same history again this turn. The rank-and-file reuse turn renders the
// same tool table (the client's), which keeps the prefix cache stable.
func (e *Engine) finalizeFoldRound(ctx context.Context, p *Prepared, adapter wire.Adapter, messages []core.Message) (*ToolTurn, error) {
	renderOpts := wire.RenderOptions{Tools: append([]wire.ToolDef(nil), p.Request.Tools...)}
	if p.Protocol == core.ProtocolAnthropic {
		renderOpts.StableSystem = p.AnchoredSystem
		renderOpts.SystemNotes = append([]string(nil), p.TailNotes...)
		renderOpts.CacheMarks = e.foldCacheMarks(p)
		renderOpts.CacheSystem = p.StampSystemCacheControl
		renderOpts.NudgePlacement = wire.TailBeforeTrailingSystemRun
	}
	body, err := adapter.RenderRequest(p.Request, messages, renderOpts)
	if err != nil {
		return nil, err
	}
	p.WorkingMessages = messages
	p.InjectedTools = map[string]bool{}
	p.ToolLoopStopped = true
	e.observePrefix(p, prefixStageFoldFinal, body)
	e.recordFoldSeam(p, body)
	if saveErr := e.saveState(ctx, p); saveErr != nil {
		return nil, fmt.Errorf("engine: save state after fold round: %w", saveErr)
	}
	e.observe(Event{
		Kind:       EventTool,
		Protocol:   string(p.Protocol),
		Model:      p.Model,
		Result:     "executed",
		Tool:       strings.Join(toolCallNames(messages), ","),
		Rounds:     p.Rounds,
		SessionRef: sessionRef(p.SessionKey),
	})
	e.observe(Event{
		Kind:       EventTool,
		Protocol:   string(p.Protocol),
		Model:      p.Model,
		Result:     "fold_finalized",
		Rounds:     p.Rounds,
		SessionRef: sessionRef(p.SessionKey),
	})
	return &ToolTurn{FollowupBody: body, Calls: toolCallNames(messages), Rounds: p.Rounds}, nil
}

// toolCallNames returns the compression tool names in messages (content-free
// audit). It only inspects relay-owned tool markers.
func toolCallNames(messages []core.Message) []string {
	var names []string
	for _, msg := range messages {
		if msg.ToolName != "" && strings.EqualFold(msg.ContentType, "tool-call") {
			names = append(names, msg.ToolName)
		}
	}
	return names
}
