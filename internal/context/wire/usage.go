package wire

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// anthropicUsagePayload mirrors the Anthropic usage object. Pointers keep
// "absent" distinct from "reported zero", which matters for message_delta.
type anthropicUsagePayload struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
}

// delta converts the payload into a usage patch. Nil fields stay absent.
func (p *anthropicUsagePayload) delta() UsageDelta {
	var d UsageDelta
	if p == nil {
		return d
	}
	if p.InputTokens != nil {
		d.Input = nonNegative(*p.InputTokens)
		d.HasInput = true
	}
	if p.OutputTokens != nil {
		d.Output = nonNegative(*p.OutputTokens)
		d.HasOutput = true
	}
	if p.CacheReadInputTokens != nil {
		d.CacheRead = nonNegative(*p.CacheReadInputTokens)
		d.HasCacheRead = true
	}
	if p.CacheCreationInputTokens != nil {
		d.CacheWrite = nonNegative(*p.CacheCreationInputTokens)
		d.HasCacheWrite = true
	}
	return d
}

// usage converts the payload into a full Usage. Omitted numeric fields are
// zero.
func (p *anthropicUsagePayload) usage() Usage {
	d := p.delta()
	return Usage{
		Input:      d.Input,
		Output:     d.Output,
		CacheRead:  d.CacheRead,
		CacheWrite: d.CacheWrite,
	}
}

// chatUsagePayload mirrors the OpenAI Chat usage object. It also tolerates
// Anthropic-shaped cache fields and input_tokens/output_tokens aliases used by
// OpenAI-compatible gateways.
type chatUsagePayload struct {
	PromptTokens        *int64 `json:"prompt_tokens"`
	CompletionTokens    *int64 `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
}

// delta converts the Chat payload into a usage patch. prompt_tokens is the
// canonical input count; input_tokens is only a fallback for gateways that omit
// it.
func (p *chatUsagePayload) delta() UsageDelta {
	var d UsageDelta
	if p == nil {
		return d
	}
	switch {
	case p.PromptTokens != nil:
		d.Input = nonNegative(*p.PromptTokens)
		d.HasInput = true
	case p.InputTokens != nil:
		d.Input = nonNegative(*p.InputTokens)
		d.HasInput = true
	}
	if p.CompletionTokens != nil {
		d.Output = nonNegative(*p.CompletionTokens)
		d.HasOutput = true
	} else if p.OutputTokens != nil {
		d.Output = nonNegative(*p.OutputTokens)
		d.HasOutput = true
	}
	if p.PromptTokensDetails != nil && p.PromptTokensDetails.CachedTokens != nil {
		d.CacheRead = nonNegative(*p.PromptTokensDetails.CachedTokens)
		d.HasCacheRead = true
	} else if p.CacheReadInputTokens != nil {
		d.CacheRead = nonNegative(*p.CacheReadInputTokens)
		d.HasCacheRead = true
	}
	if p.CacheCreationInputTokens != nil {
		d.CacheWrite = nonNegative(*p.CacheCreationInputTokens)
		d.HasCacheWrite = true
	}
	return d
}

func (p *chatUsagePayload) usage() Usage {
	d := p.delta()
	return Usage{
		Input:      d.Input,
		Output:     d.Output,
		CacheRead:  d.CacheRead,
		CacheWrite: d.CacheWrite,
	}
}

// responsesUsagePayload mirrors the OpenAI Responses usage object.
type responsesUsagePayload struct {
	InputTokens        *int64 `json:"input_tokens"`
	OutputTokens       *int64 `json:"output_tokens"`
	TotalTokens        *int64 `json:"total_tokens"`
	InputTokensDetails *struct {
		CachedTokens *int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens *int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (p *responsesUsagePayload) delta() UsageDelta {
	var d UsageDelta
	if p == nil {
		return d
	}
	if p.InputTokens != nil {
		d.Input = nonNegative(*p.InputTokens)
		d.HasInput = true
	}
	if p.OutputTokens != nil {
		d.Output = nonNegative(*p.OutputTokens)
		d.HasOutput = true
	}
	if p.InputTokensDetails != nil && p.InputTokensDetails.CachedTokens != nil {
		d.CacheRead = nonNegative(*p.InputTokensDetails.CachedTokens)
		d.HasCacheRead = true
	}
	return d
}

func (p *responsesUsagePayload) usage() Usage {
	d := p.delta()
	return Usage{
		Input:     d.Input,
		Output:    d.Output,
		CacheRead: d.CacheRead,
	}
}

// upstreamErrorMessage extracts a human-readable error from an error envelope.
// It accepts both the OpenAI {"error":{"message":...}} shape and a plain
// string.
func upstreamErrorMessage(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var envelope struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		var text string
		if err := json.Unmarshal(raw, &text); err == nil {
			return text
		}
		return ""
	}
	if envelope.Message != "" {
		return envelope.Message
	}
	return ""
}

// upstreamError builds an ErrUpstreamError for a provider error object.
func upstreamError(protocol string, raw json.RawMessage) error {
	msg := upstreamErrorMessage(raw)
	if msg == "" {
		msg = "unspecified upstream error"
	}
	return fmt.Errorf("%w: %s: %s", ErrUpstreamError, protocol, msg)
}

// parseToolArguments normalizes an argument value into a string. Providers send
// either a JSON string (Anthropic input_json_delta fragments, Chat
// function.arguments) or an object (some gateways pre-parse tool input). The
// parameter is any because decoded JSON objects expose values as any while
// streaming envelopes expose json.RawMessage.
func parseToolArguments(raw any) string {
	switch value := raw.(type) {
	case nil:
		return ""
	case string:
		return value
	case json.RawMessage:
		return parseRawToolArguments(value)
	case []byte:
		return parseRawToolArguments(value)
	default:
		encoded, err := marshalNoEscape(value)
		if err != nil {
			return ""
		}
		return parseRawToolArguments(encoded)
	}
}

// parseRawToolArguments trims and unwraps a JSON argument value.
func parseRawToolArguments(raw []byte) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err == nil {
		return text
	}
	return string(trimmed)
}
