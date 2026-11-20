package acp

// Ports the summary-response extraction + empty-summary diagnosis half of
// src/preflight.ts: extractSummaryFromSse, extractSummaryText,
// extractStreamError, responsesTerminalDiagnosis, emptySummaryIsSizeDriven,
// isDeterministicEmptyCompletion, diagnoseEmptySummary and
// emptyCompletionDetail. The validity contract (#780/#2308/#2309) is preserved
// exactly: a truncated or failed stream is never mistaken for a complete
// summary, and the diagnosis strings are byte-identical to upstream (tests pin
// them).

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// decodeJSONAny mirrors JSON.parse for the extraction paths: ok=false on parse
// failure (JSON.parse throws).
func decodeJSONAny(text string) (any, bool) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	return normalizeJSONNumbers(value), true
}

func decodeJSONMap(text string, out *map[string]any) error {
	value, ok := decodeJSONAny(text)
	if !ok {
		return fmt.Errorf("invalid JSON")
	}
	object, ok := value.(map[string]any)
	if !ok {
		return fmt.Errorf("not an object")
	}
	*out = object
	return nil
}

// normalizeJSONNumbers converts json.Number to float64 (JSON.parse numbers are
// doubles), keeping the map/array shape.
func normalizeJSONNumbers(value any) any {
	switch typed := value.(type) {
	case json.Number:
		float, err := typed.Float64()
		if err != nil {
			return float64(0)
		}
		return float
	case []any:
		for index, item := range typed {
			typed[index] = normalizeJSONNumbers(item)
		}
		return typed
	case map[string]any:
		for key, item := range typed {
			typed[key] = normalizeJSONNumbers(item)
		}
		return typed
	}
	return value
}

// asObject mirrors `value && typeof value === "object"` for a record
// (arrays excluded, as upstream's record() helper does when it checks
// Array.isArray).
func asObject(value any) (map[string]any, bool) {
	switch typed := value.(type) {
	case map[string]any:
		return typed, true
	case *jsObject:
		return typed.asMap(), true
	}
	return nil, false
}

// asAnyObject is the plain TS `typeof value === "object"` check (arrays ARE
// objects in JavaScript and several extractors rely on that).
func asAnyObject(value any) (any, bool) {
	switch typed := value.(type) {
	case map[string]any, *jsObject:
		return typed, true
	case []any:
		return typed, true
	case *jsArray:
		return typed, true
	}
	return nil, false
}

func asArray(value any) ([]any, bool) {
	switch typed := value.(type) {
	case []any:
		return typed, true
	case *jsArray:
		return typed.items, true
	}
	return nil, false
}

func stringValue(value any) (string, bool) {
	text, ok := value.(string)
	return text, ok
}

func boolValue(value any) bool {
	flag, ok := value.(bool)
	return ok && flag
}

// googleChunkText mirrors googleChunkText: candidates[0].content.parts[].text,
// skipping thought parts.
func googleChunkText(chunk map[string]any) string {
	candidates, ok := asArray(chunk["candidates"])
	if !ok || len(candidates) == 0 {
		return ""
	}
	first, ok := asObject(candidates[0])
	if !ok {
		return ""
	}
	content, ok := asObject(first["content"])
	if !ok {
		return ""
	}
	parts, ok := asArray(content["parts"])
	if !ok {
		return ""
	}
	var out strings.Builder
	for _, raw := range parts {
		part, ok := asObject(raw)
		if !ok {
			continue
		}
		if part["thought"] == true {
			continue
		}
		if text, ok := stringValue(part["text"]); ok {
			out.WriteString(text)
		}
	}
	return out.String()
}

// ExtractSummaryFromSse mirrors extractSummaryFromSse.
func ExtractSummaryFromSse(protocol PreflightProtocol, text string) string {
	framed := regexp.MustCompile(`\r?\n\r?\n$`).MatchString(text)
	out := ""
	terminalText := ""
	completed := false
	invalid := false
	badFrame := false
	for _, event := range BufferedSseEvents(text) {
		payload := strings.TrimSpace(event.Data)
		if payload == "" || payload == "[DONE]" {
			continue
		}
		raw, ok := decodeJSONAny(payload)
		if !ok {
			badFrame = true
			continue
		}
		object, ok := asObject(raw)
		if !ok {
			badFrame = true
			continue
		}
		eventType := event.Event
		if typed, ok := object["type"].(string); ok {
			eventType = typed
		}
		if eventType == "error" || eventType == "response.incomplete" || eventType == "response.failed" ||
			eventType == "response.error" || (eventType == "" && isObjectLike(object["error"])) {
			invalid = true
			continue
		}
		switch protocol {
		case ProtocolAnthropic:
			if eventType == "content_block_delta" {
				delta, ok := asObject(object["delta"])
				if ok && delta["type"] == "text_delta" {
					if text, ok := stringValue(delta["text"]); ok {
						out += text
					}
				}
			}
		case ProtocolOpenAI:
			choices, ok := asArray(object["choices"])
			if ok && len(choices) > 0 {
				first, _ := asObject(choices[0])
				if first != nil {
					if delta, ok := asObject(first["delta"]); ok {
						if text, ok := stringValue(delta["content"]); ok {
							out += text
						}
					}
				}
			}
		case ProtocolGoogle:
			out += googleChunkText(object)
		default:
			if eventType == "response.output_text.delta" {
				if text, ok := stringValue(object["delta"]); ok {
					out += text
				}
			} else if eventType == "response.output_text.done" {
				if text, ok := stringValue(object["text"]); ok {
					terminalText += text
				}
			} else if eventType == "response.output_item.done" {
				if item, ok := asObject(object["item"]); ok {
					terminalText += ExtractSummaryText(ProtocolResponses, map[string]any{"output": []any{item}})
				}
			} else if eventType == "response.completed" {
				if response, ok := asObject(object["response"]); ok {
					completed = true
					full := ExtractSummaryText(ProtocolResponses, response)
					if full != "" {
						terminalText = full
					}
				}
			}
		}
	}
	if invalid {
		return ""
	}
	if protocol == ProtocolResponses {
		if completed {
			if terminalText != "" {
				return terminalText
			}
			return out
		}
		return ""
	}
	if badFrame || !framed {
		return ""
	}
	if out != "" {
		return out
	}
	return terminalText
}

func isObjectLike(value any) bool {
	_, ok := asObject(value)
	return ok
}

// ExtractSummaryText mirrors extractSummaryText. json may be an object or (for
// the google non-SSE streaming form) an array.
func ExtractSummaryText(protocol PreflightProtocol, json any) string {
	object, _ := asObject(json)
	switch protocol {
	case ProtocolAnthropic:
		content, ok := asArray(valueOf(object, "content"))
		if !ok {
			return ""
		}
		var out strings.Builder
		for _, raw := range content {
			block, ok := asObject(raw)
			if ok && block["type"] == "text" {
				if text, ok := stringValue(block["text"]); ok {
					out.WriteString(text)
				}
			}
		}
		return out.String()
	case ProtocolOpenAI:
		choices, ok := asArray(valueOf(object, "choices"))
		if !ok || len(choices) == 0 {
			return ""
		}
		first, _ := asObject(choices[0])
		message, _ := asObject(valueOf(first, "message"))
		if message == nil {
			return ""
		}
		content := message["content"]
		if text, ok := content.(string); ok {
			return text
		}
		if parts, ok := asArray(content); ok {
			var out strings.Builder
			for _, raw := range parts {
				part, ok := asObject(raw)
				if ok {
					if text, ok := stringValue(part["text"]); ok {
						out.WriteString(text)
					}
				}
			}
			return out.String()
		}
		return ""
	case ProtocolGoogle:
		chunks, ok := asArray(json)
		if !ok {
			chunks = []any{json}
		}
		var out strings.Builder
		for _, raw := range chunks {
			if chunk, ok := asObject(raw); ok {
				out.WriteString(googleChunkText(chunk))
			}
		}
		return out.String()
	}
	// responses
	if status, ok := valueOf(object, "status").(string); ok && (status == "incomplete" || status == "failed") {
		return ""
	}
	if text, ok := valueOf(object, "output_text").(string); ok {
		return text
	}
	output, ok := asArray(valueOf(object, "output"))
	if !ok {
		return ""
	}
	var out strings.Builder
	for _, raw := range output {
		item, ok := asObject(raw)
		if !ok {
			continue
		}
		itemType, _ := item["type"].(string)
		if itemType != "" && itemType != "message" {
			continue
		}
		content, ok := asArray(item["content"])
		if !ok {
			continue
		}
		for _, rawPart := range content {
			part, ok := asObject(rawPart)
			if !ok {
				continue
			}
			partType, _ := part["type"].(string)
			if partType != "" && partType != "output_text" {
				continue
			}
			if text, ok := stringValue(part["text"]); ok {
				out.WriteString(text)
			}
		}
	}
	return out.String()
}

// valueOf reads a property from a possibly-nil object.
func valueOf(object map[string]any, key string) any {
	if object == nil {
		return nil
	}
	return object[key]
}

func jsStringifySlice200(value any) string {
	text := StringifyWireJSON(value)
	return utf16Slice(text, 0, 200)
}

// extractStreamError mirrors extractStreamError.
func extractStreamError(object map[string]any) *string {
	eventType, hasType := object["type"].(string)
	if hasType && eventType == "error" {
		if errorValue, ok := asObject(object["error"]); ok {
			message := jsStringifySlice200(errorValue)
			if text, ok := stringValue(errorValue["message"]); ok {
				message = text
			}
			return stringPtr("the upstream reported an in-stream error: " + message)
		}
		if text, ok := stringValue(object["message"]); ok {
			return stringPtr("the upstream reported an in-stream error: " + text)
		}
		return stringPtr("the upstream reported an in-stream error")
	}
	if hasType && (eventType == "response.failed" || eventType == "response.error") {
		if response, ok := asObject(object["response"]); ok {
			if errorValue, ok := asObject(response["error"]); ok {
				code := ""
				if text, ok := stringValue(errorValue["code"]); ok {
					code = " (" + text + ")"
				}
				message := jsStringifySlice200(errorValue)
				if text, ok := stringValue(errorValue["message"]); ok {
					message = text
				}
				return stringPtr("the upstream stream ended with a failed response" + code + ": " + message)
			}
		}
		return stringPtr("the upstream stream ended with a failed response")
	}
	if hasType && eventType == "response.incomplete" {
		response, _ := asObject(object["response"])
		status := "unknown"
		if text, ok := valueOf(response, "status").(string); ok {
			status = text
		}
		message := ""
		if errorValue, ok := asObject(valueOf(response, "error")); ok {
			if text, ok := stringValue(errorValue["message"]); ok {
				message = " (" + text + ")"
			}
		}
		return stringPtr(fmt.Sprintf("the upstream stream ended incomplete (status=%s%s)", status, message))
	}
	if !hasType {
		if errorValue, ok := asObject(object["error"]); ok {
			message := jsStringifySlice200(errorValue)
			if text, ok := stringValue(errorValue["message"]); ok {
				message = text
			}
			return stringPtr("the upstream reported an error: " + message)
		}
	}
	return nil
}

// responsesTerminalDiagnosis mirrors responsesTerminalDiagnosis.
func responsesTerminalDiagnosis(json map[string]any) *string {
	status, _ := json["status"].(string)
	if status != "incomplete" && status != "failed" {
		return nil
	}
	if _, isArray := asArray(json["output"]); !isArray {
		if _, isString := json["output_text"].(string); !isString {
			return nil
		}
	}
	parts := []string{"status=" + status}
	if status == "incomplete" {
		if details, ok := asObject(json["incomplete_details"]); ok {
			if reason, ok := stringValue(details["reason"]); ok {
				parts = append(parts, "reason="+reason)
			}
		}
	} else if errorValue, ok := asObject(json["error"]); ok {
		if code, ok := stringValue(errorValue["code"]); ok {
			parts = append(parts, code)
		}
		if message, ok := stringValue(errorValue["message"]); ok {
			parts = append(parts, utf16Slice(message, 0, 200))
		}
	}
	article := "a"
	if status == "incomplete" {
		article = "an"
	}
	return stringPtr(fmt.Sprintf("the upstream returned %s %s Responses summary (%s)", article, status, strings.Join(parts, ", ")))
}

var sizeDrivenDiagnosis = regexp.MustCompile(`(?i)context_length_exceeded|too long|finish_reason=length\b|stop_reason=max_tokens\b|reason=max_output_tokens\b`)

// EmptySummaryIsSizeDriven mirrors emptySummaryIsSizeDriven.
func EmptySummaryIsSizeDriven(diagnosis string) bool {
	return sizeDrivenDiagnosis.MatchString(diagnosis)
}

// IsDeterministicEmptyCompletion mirrors isDeterministicEmptyCompletion.
func IsDeterministicEmptyCompletion(protocol PreflightProtocol, json any) bool {
	object, ok := asObject(json)
	if !ok {
		return false
	}
	if strings.TrimSpace(ExtractSummaryText(protocol, json)) != "" {
		return false
	}
	switch protocol {
	case ProtocolAnthropic:
		return object["stop_reason"] == "end_turn" && isArrayLike(object["content"])
	case ProtocolOpenAI:
		choices, ok := asArray(object["choices"])
		if !ok || len(choices) == 0 {
			return false
		}
		first, ok := asObject(choices[0])
		return ok && first["finish_reason"] == "stop"
	case ProtocolResponses:
		if !isArrayLike(object["output"]) {
			return false
		}
		if status, ok := object["status"].(string); ok && status != "completed" {
			return false
		}
		return true
	}
	return false
}

var incompleteDataLineRe = regexp.MustCompile(`\r?\n\r?\n$`)

// DiagnoseEmptySummary mirrors diagnoseEmptySummary. json==nil means the body
// did not parse (or was absent).
func DiagnoseEmptySummary(text string, json any) string {
	if object, ok := asObject(json); ok {
		if terminal := responsesTerminalDiagnosis(object); terminal != nil {
			return *terminal
		}
		if err := extractStreamError(object); err != nil {
			return *err
		}
	}
	sseEvents := 0
	halfLines := 0
	firstPayload := ""
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(line[5:])
		if payload == "" || payload == "[DONE]" {
			continue
		}
		if firstPayload == "" {
			firstPayload = utf16Slice(payload, 0, 200)
		}
		raw, ok := decodeJSONAny(payload)
		if !ok {
			halfLines++
			continue
		}
		object, ok := asObject(raw)
		if !ok {
			halfLines++
			continue
		}
		sseEvents++
		if err := extractStreamError(object); err != nil {
			return *err
		}
	}
	if halfLines > 0 && sseEvents == 0 {
		return fmt.Sprintf("the upstream stream had %d incomplete data line(s) and no parseable events (stream appears truncated)", halfLines)
	}
	if sseEvents > 0 {
		truncated := ""
		if halfLines > 0 || !incompleteDataLineRe.MatchString(text) {
			detail := "no final frame terminator"
			if halfLines > 0 {
				detail = fmt.Sprintf("%d incomplete data line(s)", halfLines)
			}
			truncated = " (stream appears truncated: " + detail + ")"
		}
		return fmt.Sprintf("the upstream stream carried %d SSE event(s) but no summary text%s (first event: %s)", sseEvents, truncated, firstPayload)
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return "the upstream returned an empty body"
	}
	if object, ok := asObject(json); ok {
		if detail := emptyCompletionDetail(object); detail != nil {
			return "the upstream returned a plain-JSON completion with empty content" + *detail
		}
	}
	return fmt.Sprintf("the upstream returned a non-SSE body with no summary text (first 200 bytes: %s)", utf16Slice(trimmed, 0, 200))
}

// emptyCompletionDetail mirrors emptyCompletionDetail: nil when the parsed body
// is not a recognizable completion shape.
func emptyCompletionDetail(json map[string]any) *string {
	parts := []string{}
	if choices, ok := asArray(json["choices"]); ok && len(choices) > 0 {
		first, ok := asObject(choices[0])
		if !ok {
			return nil
		}
		if reason, ok := stringValue(first["finish_reason"]); ok {
			parts = append(parts, "finish_reason="+reason)
		}
		if message, ok := asObject(first["message"]); ok {
			content := message["content"]
			if text, ok := content.(string); ok {
				parts = append(parts, fmt.Sprintf("text_chars=%d", utf16Units(text)))
			} else if blocks, ok := asArray(content); ok {
				textBlocks := 0
				for _, raw := range blocks {
					if block, ok := asObject(raw); ok {
						if _, isText := block["text"].(string); isText {
							textBlocks++
						}
					}
				}
				parts = append(parts, fmt.Sprintf("text_blocks=%d", textBlocks))
			}
			if reasoning, ok := message["reasoning_content"].(string); ok && reasoning != "" {
				parts = append(parts, fmt.Sprintf("reasoning_chars=%d", utf16Units(reasoning)))
			}
		}
	} else if stopReason, ok := stringValue(json["stop_reason"]); ok {
		parts = append(parts, "stop_reason="+stopReason)
		if blocks, ok := asArray(json["content"]); ok {
			textBlocks := 0
			thinkingBlocks := 0
			reasoningChars := 0
			for _, raw := range blocks {
				block, ok := asObject(raw)
				if !ok {
					continue
				}
				if block["type"] == "text" {
					textBlocks++
				} else if block["type"] == "thinking" || block["type"] == "redacted_thinking" {
					thinkingBlocks++
					if thinking, ok := block["thinking"].(string); ok {
						reasoningChars += utf16Units(thinking)
					}
				}
			}
			parts = append(parts, fmt.Sprintf("text_blocks=%d", textBlocks))
			if thinkingBlocks > 0 {
				parts = append(parts, fmt.Sprintf("thinking_blocks=%d", thinkingBlocks))
			}
			if reasoningChars > 0 {
				parts = append(parts, fmt.Sprintf("reasoning_chars=%d", reasoningChars))
			}
		}
	} else if output, ok := asArray(json["output"]); ok {
		if status, ok := stringValue(json["status"]); ok {
			parts = append(parts, "status="+status)
		}
		textParts := 0
		reasoningChars := 0
		for _, raw := range output {
			item, ok := asObject(raw)
			if !ok {
				continue
			}
			itemType, _ := item["type"].(string)
			if itemType == "reasoning" {
				for _, key := range []string{"content", "summary"} {
					arr, ok := asArray(item[key])
					if !ok {
						continue
					}
					for _, rawPart := range arr {
						if part, ok := asObject(rawPart); ok {
							if text, ok := part["text"].(string); ok {
								reasoningChars += utf16Units(text)
							}
						}
					}
				}
			} else if itemType == "" || itemType == "message" {
				content, ok := asArray(item["content"])
				if !ok {
					continue
				}
				for _, rawPart := range content {
					part, ok := asObject(rawPart)
					if !ok {
						continue
					}
					partType, _ := part["type"].(string)
					if (partType == "" || partType == "output_text") && part["text"] != nil {
						if _, ok := part["text"].(string); ok {
							textParts++
						}
					}
				}
			}
		}
		parts = append(parts, fmt.Sprintf("text_parts=%d", textParts))
		if reasoningChars > 0 {
			parts = append(parts, fmt.Sprintf("reasoning_chars=%d", reasoningChars))
		}
	} else {
		return nil
	}
	if model, ok := stringValue(json["model"]); ok {
		parts = append(parts, "answered as model="+model)
	}
	if len(parts) == 0 {
		return stringPtr("")
	}
	return stringPtr(" (" + strings.Join(parts, ", ") + ")")
}
