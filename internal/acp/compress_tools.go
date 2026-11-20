package acp

import "encoding/json"

// This file ports the functional surface of kernel/src/compress-tools.ts. See
// compress_tools_sections.go for the prompt section texts and doc.go for the
// documented omission of the static wire-schema tables.

// Tool names.
const (
	DecompressToolName    = "decompress"
	SearchContextToolName = "search_context"
	ACPStatusToolName     = "acp_status"
	ACPCacheToolName      = "acp_cache"
	ACPRetireToolName     = "acp_retire"
	ACPRestoreToolName    = "acp_restore"
	ACPRewriteToolName    = "acp_rewrite"
	AbsorbToolName        = "absorb"
)

// Text-protocol trigger tags.
const (
	ACPTextOpen        = "<acp_compress>"
	ACPTextClose       = "</acp_compress>"
	ACPStatusOpen      = "<acp_status>"
	ACPStatusClose     = "</acp_status>"
	ACPSearchOpen      = "<acp_search>"
	ACPSearchClose     = "</acp_search>"
	ACPDecompressOpen  = "<acp_decompress>"
	ACPDecompressClose = "</acp_decompress>"
)

// CompressParameters mirrors COMPRESS_PARAMETERS: the open object schema shared
// by every compress wire shape.
var CompressParameters = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"content": map[string]any{
			"type":        "string",
			"description": "ONE plain string holding ALL ranges to compress — each block starts with its 'm00150–m00220 optional topic' header line followed by that block's summary markdown (a valid JSON string: internal quotes \\\" and newlines \\n; a JSON-encoded array as that string is also accepted). Batch multiple ranges into ONE call — do not split into one call per range.",
		},
	},
}

// CompressTool mirrors COMPRESS_TOOL (anthropic shape).
var CompressTool = map[string]any{
	"name":         CompressToolName,
	"description":  "Replace consumed conversation ranges with self-contained summaries you write, identified by their refs. content = ONE plain string holding ALL ranges — each block starts with its 'm00150–m00220 optional topic' header line followed by that block's summary (a valid JSON string — internal quotes \\\", newlines \\n; a JSON-encoded array as that string is also accepted for gateways that stringify arrays). Batch multiple ranges into ONE call — do not split into one call per range. Use when content is genuinely consumed.",
	"input_schema": CompressParameters,
}

// ACPToolNames mirrors ACP_TOOL_NAMES.
var ACPToolNames = map[string]struct{}{
	CompressToolName:      {},
	DecompressToolName:    {},
	SearchContextToolName: {},
	ACPStatusToolName:     {},
	ACPCacheToolName:      {},
}

// BlockOpToolNames mirrors BLOCK_OP_TOOL_NAMES.
var BlockOpToolNames = map[string]struct{}{
	ACPRetireToolName:  {},
	ACPRestoreToolName: {},
	ACPRewriteToolName: {},
}

// ParsedRange mirrors ParsedRange.
type ParsedRange struct {
	StartRef       string  `json:"startRef"`
	EndRef         string  `json:"endRef"`
	Summary        string  `json:"summary"`
	Topic          *string `json:"topic,omitempty"`
	CompressCallID *string `json:"compressCallId,omitempty"`
}

// ParseCompressInput mirrors the legacy compress-tools parseCompressInput
// helper (distinct from ParseCompressArgs in parse_compress_input.go).
func ParseCompressInput(input any, callID *string, onWarn func(string)) []ParsedRange {
	if input == nil || (!isPlainObject(input) && !isArrayLike(input)) {
		onWarn("[acp-compress-input] rejected: not object (" + jsTypeof(input) + ")")
		return []ParsedRange{}
	}
	content := objectValue(input, "content")
	if text, ok := content.(string); ok {
		parsed, ok := parseJSJSON(text)
		if !ok {
			onWarn("[acp-compress-input] content is a string but not valid JSON; parsed 0 valid ranges")
			return []ParsedRange{}
		}
		content = parsed
	}
	single := compressToRange(input)
	ranges := make([]ParsedRange, 0)
	if items, ok := arrayItems(content); ok {
		for _, item := range items {
			if rangeValue := compressToRange(item); rangeValue != nil {
				ranges = append(ranges, *rangeValue)
			}
		}
	} else if single != nil {
		ranges = append(ranges, *single)
	}
	if len(ranges) == 0 {
		onWarn("[acp-compress-input] parsed 0 valid ranges. top keys: " + joinStrings(objectKeys(input), ","))
	}
	if callID != nil && *callID != "" {
		for i := range ranges {
			value := *callID
			ranges[i].CompressCallID = &value
		}
	}
	return ranges
}

func compressToRange(value any) *ParsedRange {
	if value == nil || !isPlainObject(value) {
		return nil
	}
	start, hasStart := compressPick(value, "startId", "startRef")
	end, hasEnd := compressPick(value, "endId", "endRef")
	summary, hasSummary := objectGet(value, "summary")
	if !hasStart || !hasEnd || !hasSummary {
		return nil
	}
	startRef, startOK := start.(string)
	endRef, endOK := end.(string)
	summaryText, summaryOK := summary.(string)
	if !startOK || !endOK || !summaryOK {
		return nil
	}
	result := &ParsedRange{StartRef: startRef, EndRef: endRef, Summary: summaryText}
	if topic, ok := objectValue(value, "topic").(string); ok && topic != "" {
		result.Topic = &topic
	}
	return result
}

func compressPick(value any, keys ...string) (any, bool) {
	for _, key := range keys {
		if item, ok := objectGet(value, key); ok && item != nil {
			return item, true
		}
	}
	return nil, false
}

func jsTypeof(value any) string {
	if value == nil {
		return "object"
	}
	switch value.(type) {
	case string:
		return "string"
	case bool:
		return "boolean"
	case float64, int, int64:
		return "number"
	case *jsObject, map[string]any, *jsArray, []any:
		return "object"
	}
	return "object"
}

func joinStrings(values []string, separator string) string {
	out := ""
	for i, value := range values {
		if i > 0 {
			out += separator
		}
		out += value
	}
	return out
}

// --- surface section overrides --------------------------------------------

// SectionOverride mirrors SectionOverride (string | null); Present=false means
// omitted.
type SectionOverride struct {
	Present bool
	Null    bool
	Text    string
}

// CompressPromptSections mirrors CompressPromptSections.
type CompressPromptSections map[string]SectionOverride

// MarshalJSON writes the JS-facing tri-state shape: a string replaces a
// section, null removes it. An absent entry is never stored in the map.
func (override SectionOverride) MarshalJSON() ([]byte, error) {
	if !override.Present || override.Null {
		return []byte("null"), nil
	}
	return json.Marshal(override.Text)
}

// UnmarshalJSON reads the tri-state shape (string or null).
func (override *SectionOverride) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		*override = SectionOverride{Present: true, Null: true}
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	*override = SectionOverride{Present: true, Text: text}
	return nil
}

// ApplySectionOverrides mirrors applySectionOverrides.
func ApplySectionOverrides(sections [][2]string, overrides CompressPromptSections) []string {
	out := make([]string, 0, len(sections))
	for _, section := range sections {
		override, exists := overrides[section[0]]
		if exists && override.Present && override.Null {
			continue
		}
		if exists && override.Present {
			out = append(out, override.Text)
			continue
		}
		out = append(out, section[1])
	}
	return out
}

// BuildCompressSystemPrompt mirrors buildCompressSystemPrompt.
func BuildCompressSystemPrompt(prompts *Prompts, sections CompressPromptSections) string {
	active := DefaultPrompts
	if prompts != nil {
		active = *prompts
	}
	parts := ApplySectionOverrides([][2]string{
		{"philosophy", active.CompressPhilosophy},
		{"howToCompress", active.HowToCompressRules},
		{"acpTags", FunctionACPTagsDefault},
		{"tools", FunctionToolsSection},
		{"summariesInContext", SummariesInContextSection},
	}, sections)
	return joinStrings(parts, "\n\n")
}

// BuildCompressTextSystemPrompt mirrors buildCompressTextSystemPrompt.
func BuildCompressTextSystemPrompt(prompts *Prompts, sections CompressPromptSections) string {
	active := DefaultPrompts
	if prompts != nil {
		active = *prompts
	}
	parts := ApplySectionOverrides([][2]string{
		{"philosophy", active.CompressPhilosophy},
		{"howToCompress", active.HowToCompressRules},
		{"acpTags", TextACPTagsDefault},
		{"textProtocol", TextProtocolSection},
		{"textTools", TextToolsSection},
	}, sections)
	return joinStrings(parts, "\n\n")
}

// BuildCompressHybridSystemPrompt mirrors buildCompressHybridSystemPrompt.
func BuildCompressHybridSystemPrompt(prompts *Prompts, sections CompressPromptSections) string {
	active := DefaultPrompts
	if prompts != nil {
		active = *prompts
	}
	parts := ApplySectionOverrides([][2]string{
		{"philosophy", active.CompressPhilosophy},
		{"howToCompress", active.HowToCompressRules},
		{"acpTags", HybridACPTagsSection},
		{"textProtocol", HybridTextProtocolSection},
		{"functionTools", HybridFunctionToolsSection},
	}, sections)
	return joinStrings(parts, "\n\n")
}

// BuildBlockOpsSystemPrompt mirrors buildBlockOpsSystemPrompt.
func BuildBlockOpsSystemPrompt(lane string) string {
	if lane == "hybrid" {
		return `You also have these block-management function tools:
- acp_retire / acp_restore — move blocks out of (back into) the resident view without losing them. Arguments: {"blockId":"b5"} or {"ids":["b3","b7"]}.
- acp_rewrite — replace a block's stored summary with shorter supplied text (no re-compression; originals untouched). Arguments: {"blockId":"b5","summary":"..."} or {"items":[{"blockId":"b5","summary":"..."}]}.`
	}
	return `BLOCK-LIFECYCLE MANAGEMENT (acp_retire / acp_restore / acp_rewrite)

- acp_retire / acp_restore — Move compressed blocks out of (back into) the resident view without losing them: acp_retire({ blockId }) or acp_retire({ ids: ["b3","b7"] }) stops injecting those blocks' summaries every turn (decompress/search_context still work; acp_status lists them under RETIRED BLOCKS); acp_restore({ blockId }) puts them back. Use for old material that no longer needs to be resident.
- acp_rewrite — Replace a block's stored summary with shorter text you write: acp_rewrite({ blockId: "b5", summary: "..." }) or batch via items:[{blockId,summary}]. No re-compression; the previous summary stays available one step deep for rollback and the originals are untouched.`
}

func isArrayLike(value any) bool {
	_, ok := arrayItems(value)
	return ok
}
