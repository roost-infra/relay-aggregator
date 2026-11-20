package tools

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// InjectTools appends the advertised definitions to a native request body
// without touching any other field. Existing client tools keep their exact
// bytes and position; a Roost definition whose name already exists on the
// client side is skipped, because the client tool wins the collision.
//
// It returns the rewritten body and the names that were actually injected.
// When every definition collides, the original body is returned unchanged and
// the injected list is empty.
func InjectTools(body []byte, protocol wire.Protocol, definitions []wire.ToolDef) ([]byte, []string, error) {
	if len(definitions) == 0 {
		return body, nil, nil
	}
	fields, existing, err := decodeToolsField(body)
	if err != nil {
		return nil, nil, err
	}
	names := toolNames(protocol, existing)
	injected := make([]string, 0, len(definitions))
	for _, def := range definitions {
		name := strings.TrimSpace(def.Name)
		if name == "" || names[name] {
			continue
		}
		encoded, err := encodeToolDefinition(protocol, def)
		if err != nil {
			return nil, nil, err
		}
		existing = append(existing, encoded)
		names[name] = true
		injected = append(injected, name)
	}
	if len(injected) == 0 {
		return body, nil, nil
	}
	encodedTools, err := marshalNoEscape(existing)
	if err != nil {
		return nil, nil, fmt.Errorf("tools: encode tools array: %w", err)
	}
	fields["tools"] = encodedTools
	out, err := marshalNoEscape(fields)
	if err != nil {
		return nil, nil, fmt.Errorf("tools: encode request body: %w", err)
	}
	return out, injected, nil
}

// removeToolDefinitions strips the named entries from the request's tools
// array. When the array becomes empty the key is removed, matching a client
// that never advertised tools.
func removeToolDefinitions(body []byte, protocol wire.Protocol, names map[string]bool) ([]byte, error) {
	if len(names) == 0 {
		return body, nil
	}
	fields, existing, err := decodeToolsField(body)
	if err != nil {
		return nil, err
	}
	remaining := make([]json.RawMessage, 0, len(existing))
	for _, raw := range existing {
		name := toolName(protocol, raw)
		if names[name] {
			continue
		}
		remaining = append(remaining, raw)
	}
	if len(remaining) == len(existing) {
		return body, nil
	}
	if len(remaining) == 0 {
		delete(fields, "tools")
	} else {
		encoded, err := marshalNoEscape(remaining)
		if err != nil {
			return nil, fmt.Errorf("tools: encode tools array: %w", err)
		}
		fields["tools"] = encoded
	}
	out, err := marshalNoEscape(fields)
	if err != nil {
		return nil, fmt.Errorf("tools: encode request body: %w", err)
	}
	return out, nil
}

// decodeToolsField decodes the top-level body map and its raw tools entries.
func decodeToolsField(body []byte) (map[string]json.RawMessage, []json.RawMessage, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, nil, fmt.Errorf("tools: request body must be a JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, nil, fmt.Errorf("tools: decode request body: %w", err)
	}
	existing := make([]json.RawMessage, 0)
	raw, ok := fields["tools"]
	if !ok || len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return fields, existing, nil
	}
	if err := json.Unmarshal(raw, &existing); err != nil {
		return nil, nil, fmt.Errorf("tools: request tools must be an array: %w", err)
	}
	return fields, existing, nil
}

// toolNames extracts the names of every existing tools entry.
func toolNames(protocol wire.Protocol, entries []json.RawMessage) map[string]bool {
	names := make(map[string]bool, len(entries))
	for _, raw := range entries {
		if name := toolName(protocol, raw); name != "" {
			names[name] = true
		}
	}
	return names
}

// toolName reads the protocol-native tool name from one raw tools entry.
func toolName(protocol wire.Protocol, raw json.RawMessage) string {
	var entry struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return ""
	}
	if protocol == wire.ProtocolOpenAIChat {
		return entry.Function.Name
	}
	return entry.Name
}

// encodeToolDefinition renders one definition in the protocol-native shape.
func encodeToolDefinition(protocol wire.Protocol, def wire.ToolDef) (json.RawMessage, error) {
	schema := def.Schema
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	var value any
	switch protocol {
	case wire.ProtocolAnthropic:
		value = map[string]any{
			"name":         def.Name,
			"description":  def.Description,
			"input_schema": schema,
		}
	case wire.ProtocolOpenAIResponses:
		value = map[string]any{
			"type":        "function",
			"name":        def.Name,
			"description": def.Description,
			"parameters":  schema,
		}
	default:
		value = map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        def.Name,
				"description": def.Description,
				"parameters":  schema,
			},
		}
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("tools: encode tool %q: %w", def.Name, err)
	}
	return encoded, nil
}

// marshalNoEscape encodes v without HTML escaping, matching the wire package's
// preservation of client prompt bytes ("<", ">", "&" stay literal).
func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
