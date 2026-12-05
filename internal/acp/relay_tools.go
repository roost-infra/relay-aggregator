package acp

import (
	"encoding/json"
	"fmt"
	"strings"
)

// GatewayToolNames are the model-driven tools the relay executes locally.
// They are not forwarded to the downstream client.
//
// ACPStatusToolName is included because the kernel's prompts tell the model to
// call acp_status to discover live refs and current ranges; advertising it in
// the injected tool surface without owning it leaked the call to the downstream
// client, which never declared that tool.
func GatewayToolNames() []string {
	return []string{CompressToolName, DecompressToolName, SearchContextToolName, ACPStatusToolName}
}

// IsGatewayTool reports whether name is executed by the relay ACP orchestrator.
func IsGatewayTool(name string) bool {
	switch name {
	case CompressToolName, DecompressToolName, SearchContextToolName, ACPStatusToolName:
		return true
	default:
		return false
	}
}

// RelayToolOutcome is the content-free result of one local ACP tool call.
// SummaryText is returned to the model for decompress/search previews and is
// never logged by the gateway.
type RelayToolOutcome struct {
	OK           bool
	ErrorCode    string
	State        *CompressionState
	Body         any
	Blocks       int
	HitCount     int
	SummaryChars int
	Detail       string
	ModelText    string
}

// ExecuteRelayTool runs compress, decompress or search_context against one
// turn. A rejected compress leaves state and body unchanged. body is the
// parsed wire object the model is currently looking at.
func ExecuteRelayTool(protocol RelayProtocol, body any, state *CompressionState, config Config, name, callID string, arguments []byte) (RelayToolOutcome, error) {
	if state == nil {
		state = CreateInitialState()
	}
	if config.ModelContextLimit <= 0 {
		config = DefaultConfig(DefaultRelayModelContextLimit, ConfigOverrides{})
	}
	switch name {
	case CompressToolName:
		return executeRelayCompress(protocol, body, state, config, callID, arguments)
	case DecompressToolName:
		return executeRelayDecompress(state, arguments)
	case SearchContextToolName:
		return executeRelaySearch(state, arguments)
	case ACPStatusToolName:
		return executeRelayStatus(protocol, body, state, config, arguments)
	default:
		return RelayToolOutcome{ErrorCode: "unknown_tool"}, nil
	}
}

// executeRelayStatus renders the kernel status report the acp_status tool
// returns: current ranges, live refs and context usage. The report is text the
// model reads, so it never touches the settled accounting.
func executeRelayStatus(protocol RelayProtocol, body any, state *CompressionState, config Config, arguments []byte) (RelayToolOutcome, error) {
	options := StatusReportOptions{Config: &config}
	if parsed, ok := parseToolArguments(arguments); ok {
		if value, ok := parsed["scope"].(string); ok {
			options.Scope = value
		}
		if value, ok := parsed["view"].(string); ok {
			options.View = value
		}
		if value, ok := parsed["sort"].(string); ok {
			options.Sort = value
		}
		if value, ok := parsed["tool"].(string); ok && value != "" {
			tool := value
			options.Tool = &tool
		}
		if value, ok := parsed["limit"].(float64); ok && value >= 0 {
			limit := int(value)
			options.Limit = &limit
		}
	}
	strippedJSON := StripEmbeddedACPTags(StringifyWireJSON(body))
	stripped, ok := ParseWireJSON(strippedJSON)
	if !ok {
		return RelayToolOutcome{ErrorCode: "status_failed"}, nil
	}
	decoded, err := decodeRelayBody(protocol, stripped)
	if err != nil {
		// A body the codec cannot project still has a usable block ledger, so
		// report against an empty message view rather than failing the call.
		report := BuildStatusReport(state, nil, DefaultCountTokens, options)
		return RelayToolOutcome{OK: true, ModelText: report, Detail: "acp_status"}, nil
	}
	report := BuildStatusReport(state, decoded.messages, DefaultCountTokens, options)
	return RelayToolOutcome{OK: true, ModelText: report, Detail: "acp_status"}, nil
}

func executeRelayCompress(protocol RelayProtocol, body any, state *CompressionState, config Config, callID string, arguments []byte) (RelayToolOutcome, error) {
	parsed, ok := parseToolArguments(arguments)
	if !ok {
		return RelayToolOutcome{ErrorCode: "invalid_arguments", Detail: "compress arguments are not an object"}, nil
	}
	parsedInput := ParseCompressArgs(parsed, &callID)
	if !parsedInput.Diagnostics.OK || len(parsedInput.Ranges) == 0 {
		return RelayToolOutcome{ErrorCode: "invalid_arguments", Detail: string(parsedInput.Diagnostics.Kind)}, nil
	}
	strippedJSON := StripEmbeddedACPTags(StringifyWireJSON(body))
	stripped, ok := ParseWireJSON(strippedJSON)
	if !ok {
		return RelayToolOutcome{ErrorCode: "compress_failed"}, nil
	}
	decoded, err := decodeRelayBody(protocol, stripped)
	if err != nil {
		return RelayToolOutcome{}, err
	}
	ranges := make([]ApplyCompressionRange, len(parsedInput.Ranges))
	for i, spec := range parsedInput.Ranges {
		ranges[i] = ApplyCompressionRange{
			StartRef:        spec.StartRef,
			EndRef:          spec.EndRef,
			Summary:         spec.Summary,
			Topic:           spec.Topic,
			CompressCallID:  spec.CompressCallID,
			SummaryMaxChars: spec.SummaryMaxChars,
		}
	}
	core := CreateCore(Ports{})
	applied := core.ApplyCompression(ApplyCompressionInput{
		Ranges:   ranges,
		Messages: decoded.messages,
		State:    state,
		Config:   config,
	})
	if applied.Result.BlocksCreated == 0 || len(applied.Result.Errors) > 0 {
		detail := fmt.Sprintf("blocks=%d errors=%s warnings=%s notes=%s",
			applied.Result.BlocksCreated,
			strings.Join(applied.Result.Errors, " | "),
			strings.Join(applied.Result.Warnings, " | "),
			strings.Join(applied.Result.Notes, " | "))
		return RelayToolOutcome{ErrorCode: "invalid_summary", Detail: clipDetail(detail), State: state}, nil
	}
	// ProcessTurn's sync node can drop a block that was just created in this
	// call. Prune and render directly so the folded range leaves the body the
	// model sees on the follow-up, while the block stays in state for the next
	// client turn.
	pruned := Prune(decoded.messages, applied.State, PruneOptions{})
	rendered := RenderWithSnapshot(pruned, applied.State, DefaultCountTokens, RenderStrategyAll, false)
	if applied.State != nil {
		applied.State.TokenSnapshot = rendered.TokenSnapshot
	}
	rebuilt, err := decoded.rebuild(rendered.Messages)
	if err != nil {
		return RelayToolOutcome{}, err
	}
	if err := relayObjectSet(stripped, decoded.field, rebuilt); err != nil {
		return RelayToolOutcome{}, err
	}
	cloned := stripped
	chars := 0
	for _, spec := range parsedInput.Ranges {
		chars += len(spec.Summary)
	}
	return RelayToolOutcome{
		OK:           true,
		State:        applied.State,
		Body:         cloned,
		Blocks:       applied.Result.BlocksCreated,
		SummaryChars: chars,
		ModelText:    compressModelText(applied.Result.BlocksCreated),
	}, nil
}

func executeRelayDecompress(state *CompressionState, arguments []byte) (RelayToolOutcome, error) {
	parsed, ok := parseToolArguments(arguments)
	if !ok {
		return RelayToolOutcome{ErrorCode: "invalid_arguments"}, nil
	}
	blockID, _ := parsed["blockId"].(string)
	if blockID == "" {
		blockID, _ = parsed["block_id"].(string)
	}
	blockID = strings.TrimSpace(blockID)
	if blockID == "" {
		return RelayToolOutcome{ErrorCode: "invalid_arguments", Detail: "blockId is required"}, nil
	}
	block := BlockByID(state, blockID)
	if block == nil || !block.Active {
		return RelayToolOutcome{ErrorCode: "not_found", Detail: "block is not active", State: state}, nil
	}
	summary := strings.TrimSpace(block.Summary)
	return RelayToolOutcome{
		OK:           true,
		State:        state,
		Blocks:       1,
		SummaryChars: len(summary),
		ModelText:    summary,
	}, nil
}

func executeRelaySearch(state *CompressionState, arguments []byte) (RelayToolOutcome, error) {
	parsed, ok := parseToolArguments(arguments)
	if !ok {
		return RelayToolOutcome{ErrorCode: "invalid_arguments"}, nil
	}
	query, _ := parsed["query"].(string)
	query = strings.TrimSpace(query)
	if query == "" {
		return RelayToolOutcome{ErrorCode: "invalid_arguments", Detail: "query is required"}, nil
	}
	core := CreateCore(Ports{})
	hits := core.Search(query, state)
	if len(hits) > 8 {
		hits = hits[:8]
	}
	type hit struct {
		BlockID string `json:"blockId"`
		Tier    int    `json:"tier"`
		Chars   int    `json:"chars"`
		Preview string `json:"preview,omitempty"`
	}
	out := make([]hit, 0, len(hits))
	for _, block := range hits {
		preview := strings.TrimSpace(block.Summary)
		if len(preview) > 160 {
			preview = preview[:160]
		}
		out = append(out, hit{BlockID: block.BlockID, Tier: block.Tier, Chars: len(block.Summary), Preview: preview})
	}
	encoded, err := json.Marshal(map[string]any{"ok": true, "count": len(out), "hits": out})
	if err != nil {
		return RelayToolOutcome{}, err
	}
	return RelayToolOutcome{
		OK:        true,
		State:     state,
		HitCount:  len(out),
		ModelText: string(encoded),
	}, nil
}

func parseToolArguments(arguments []byte) (map[string]any, bool) {
	if len(strings.TrimSpace(string(arguments))) == 0 {
		return nil, false
	}
	var parsed any
	if err := json.Unmarshal(arguments, &parsed); err != nil {
		return nil, false
	}
	if text, ok := parsed.(string); ok {
		if err := json.Unmarshal([]byte(text), &parsed); err != nil {
			return nil, false
		}
	}
	object, ok := parsed.(map[string]any)
	return object, ok
}

func compressModelText(blocks int) string {
	encoded, _ := json.Marshal(map[string]any{
		"ok":            true,
		"blocksCreated": blocks,
	})
	return string(encoded)
}

func clipDetail(detail string) string {
	detail = strings.TrimSpace(detail)
	if len(detail) > 500 {
		return detail[:500]
	}
	return detail
}
