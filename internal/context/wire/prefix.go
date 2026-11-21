package wire

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// PrefixDiag is a CONTENT-FREE fingerprint of one rendered main body. It never
// carries prompt text: only hashes, counts, roles, sizes and positions, so it
// can be logged on live traffic.
//
// The purpose is the cache-prefix stability check (billion-context
// prepare-anthropic.ts / loop/cache-control.ts): the provider caches an exact
// byte prefix, so the body a fold round sends and the body the next stateless
// reuse turn sends must agree byte-for-byte up to the point where the cache
// breakpoints sit. Comparing two PrefixDiag values answers, without reading
// prompt content, whether that invariant holds and — when it does not — which
// message first diverges and how large it is.
type PrefixDiag struct {
	Protocol string
	// Bytes is the rendered body length.
	Bytes int
	// SystemHash/ToolsHash are hashes of the body's system and tools values.
	// EmptyHash marks an absent field.
	SystemHash string
	ToolsHash  string
	// SystemCached and ToolsCached report a cache_control breakpoint on the
	// top-level system / tools values.
	SystemCached bool
	ToolsCached  bool
	// TotalMessages is the number of rendered conversation messages.
	TotalMessages int
	// FirstEphemeral is the index of the first wire-ephemeral / fold-anchor
	// message (summary render, doctrine note, nudge, directive, system-drift
	// note) or TotalMessages when every message is stable content.
	FirstEphemeral int
	// StableMessages is the number of messages before FirstEphemeral.
	StableMessages int
	// StablePrefixHash hashes system + tools + the stable messages.
	StablePrefixHash string
	// FullHash hashes system + tools + every message. It is the value to
	// compare when two bodies are expected to render the same conversation.
	FullHash string
	// CacheMarkPositions lists the rendered message indexes carrying a
	// cache_control breakpoint (including a client-supplied one).
	CacheMarkPositions []int
	// MessageHashes are short hashes of each rendered message's raw wire bytes;
	// MessageRoles and MessageBytes accompany them for the first-diff report.
	MessageHashes []string
	MessageRoles  []string
	MessageBytes  []int

	systemRaw json.RawMessage
	toolsRaw  json.RawMessage
	messages  []json.RawMessage
}

// EmptyHash is the hash reported for an absent body field.
const EmptyHash = "-"

// PrefixDiagOf renders the content-free fingerprint of one main body.
func PrefixDiagOf(protocol core.Protocol, body []byte) (PrefixDiag, error) {
	diag := PrefixDiag{Protocol: string(protocol), Bytes: len(body), FirstEphemeral: -1}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return diag, fmt.Errorf("wire: prefix diag: %w", err)
	}
	if fields == nil {
		return diag, fmt.Errorf("wire: prefix diag: body is not a JSON object")
	}

	switch protocol {
	case ProtocolAnthropic:
		diag.systemRaw = fields["system"]
		diag.toolsRaw = fields["tools"]
		diag.messages = rawList(fields["messages"])
	case ProtocolOpenAIResponses:
		diag.systemRaw = fields["instructions"]
		diag.toolsRaw = fields["tools"]
		diag.messages = rawList(fields["input"])
	default:
		diag.systemRaw = nil
		diag.toolsRaw = fields["tools"]
		diag.messages = rawList(fields["messages"])
	}

	diag.SystemHash = hashRaw(diag.systemRaw)
	diag.ToolsHash = hashRaw(diag.toolsRaw)
	diag.SystemCached = rawCarriesCacheControl(diag.systemRaw)
	diag.ToolsCached = rawListCarriesCacheControl(diag.toolsRaw)

	diag.TotalMessages = len(diag.messages)
	diag.MessageHashes = make([]string, len(diag.messages))
	diag.MessageRoles = make([]string, len(diag.messages))
	diag.MessageBytes = make([]int, len(diag.messages))
	diag.FirstEphemeral = len(diag.messages)
	stable := sha256.New()
	stable.Write([]byte("system\x00"))
	stable.Write([]byte(diag.SystemHash))
	stable.Write([]byte("\x00tools\x00"))
	stable.Write([]byte(diag.ToolsHash))
	stable.Write([]byte("\x00messages\x00"))
	full := sha256.New()
	full.Write([]byte("system\x00"))
	full.Write([]byte(diag.SystemHash))
	full.Write([]byte("\x00tools\x00"))
	full.Write([]byte(diag.ToolsHash))
	full.Write([]byte("\x00messages\x00"))

	for i, raw := range diag.messages {
		diag.MessageHashes[i] = hashRaw(raw)
		diag.MessageRoles[i] = rawMessageRole(raw)
		diag.MessageBytes[i] = len(raw)
		if rawMessageCarriesCacheControl(raw) {
			diag.CacheMarkPositions = append(diag.CacheMarkPositions, i)
		}
		full.Write([]byte(diag.MessageHashes[i]))
		full.Write([]byte{0})
		if diag.FirstEphemeral == len(diag.messages) && rawIsEphemeralMessage(raw) {
			diag.FirstEphemeral = i
		}
		if i < diag.FirstEphemeral {
			stable.Write([]byte(diag.MessageHashes[i]))
			stable.Write([]byte{0})
		}
	}
	if diag.FirstEphemeral < 0 {
		diag.FirstEphemeral = len(diag.messages)
	}
	diag.StableMessages = diag.FirstEphemeral
	diag.StablePrefixHash = hex.EncodeToString(stable.Sum(nil))[:16]
	diag.FullHash = hex.EncodeToString(full.Sum(nil))[:16]
	return diag, nil
}

// PrefixDiff is the content-free first-divergence report between two bodies.
type PrefixDiff struct {
	SystemDiff bool
	ToolsDiff  bool
	// FirstDiffIndex is the first rendered message index whose bytes differ, or
	// -1 when every shared message is byte-identical.
	FirstDiffIndex int
	FirstDiffRole  string
	// FirstDiffBytes is len(a.message) at FirstDiffIndex, SecondDiffBytes
	// len(b.message).
	FirstDiffBytes  int
	SecondDiffBytes int
	// SharedMessages is the number of leading messages byte-identical in both
	// bodies; SharedHash hashes system + tools + those messages.
	SharedMessages int
	SharedHash     string
	// StablePrefixEqual reports that both stable prefixes (system, tools and
	// everything before the first ephemeral/fold message) are byte-identical.
	StablePrefixEqual bool
}

// ComparePrefixes reports the first content-free divergence between two bodies
// rendered for the same session. Missing messages on one side count as a
// divergence at that index.
func ComparePrefixes(a, b PrefixDiag) PrefixDiff {
	diff := PrefixDiff{
		SystemDiff:        a.SystemHash != b.SystemHash,
		ToolsDiff:         a.ToolsHash != b.ToolsHash,
		FirstDiffIndex:    -1,
		StablePrefixEqual: a.StablePrefixHash == b.StablePrefixHash,
	}
	limit := len(a.MessageHashes)
	if len(b.MessageHashes) < limit {
		limit = len(b.MessageHashes)
	}
	for i := 0; i < limit; i++ {
		if a.MessageHashes[i] != b.MessageHashes[i] {
			diff.FirstDiffIndex = i
			diff.FirstDiffRole = a.MessageRoles[i]
			diff.FirstDiffBytes = a.MessageBytes[i]
			diff.SecondDiffBytes = b.MessageBytes[i]
			break
		}
		diff.SharedMessages++
	}
	if diff.FirstDiffIndex < 0 && len(a.MessageHashes) != len(b.MessageHashes) {
		diff.FirstDiffIndex = limit
		if limit < len(a.MessageRoles) {
			diff.FirstDiffRole = a.MessageRoles[limit]
			diff.FirstDiffBytes = a.MessageBytes[limit]
		} else if limit < len(b.MessageRoles) {
			diff.FirstDiffRole = b.MessageRoles[limit]
			diff.SecondDiffBytes = b.MessageBytes[limit]
		}
	}
	shared := sha256.New()
	shared.Write([]byte(a.SystemHash))
	shared.Write([]byte{0})
	shared.Write([]byte(a.ToolsHash))
	shared.Write([]byte{0})
	for i := 0; i < diff.SharedMessages; i++ {
		shared.Write([]byte(a.MessageHashes[i]))
		shared.Write([]byte{0})
	}
	diff.SharedHash = hex.EncodeToString(shared.Sum(nil))[:16]
	return diff
}

// RawMessageList exposes the rendered message array for a body, decoded as raw
// JSON values. It exists for cache-simulation tests that need exact bytes.
func RawMessageList(protocol core.Protocol, body []byte) ([]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	switch protocol {
	case ProtocolOpenAIResponses:
		return rawList(fields["input"]), nil
	default:
		return rawList(fields["messages"]), nil
	}
}

// RawSystemAndTools exposes the rendered system/tools values for cache
// simulation tests.
func RawSystemAndTools(protocol core.Protocol, body []byte) (system, tools json.RawMessage, err error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, nil, err
	}
	switch protocol {
	case ProtocolAnthropic:
		return fields["system"], fields["tools"], nil
	case ProtocolOpenAIResponses:
		return fields["instructions"], fields["tools"], nil
	default:
		return nil, fields["tools"], nil
	}
}

func rawList(raw json.RawMessage) []json.RawMessage {
	if len(strings.TrimSpace(string(raw))) == 0 || string(strings.TrimSpace(string(raw))) == "null" {
		return nil
	}
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil
	}
	return list
}

func hashRaw(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return EmptyHash
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:])[:16]
}

func rawMessageRole(raw json.RawMessage) string {
	var env struct {
		Role string `json:"role"`
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &env)
	if env.Role != "" {
		return env.Role
	}
	return env.Type
}

func rawCarriesCacheControl(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return false
	}
	return valueCarriesCacheControl(value)
}

func rawListCarriesCacheControl(raw json.RawMessage) bool {
	for _, entry := range rawList(raw) {
		if rawCarriesCacheControl(entry) {
			return true
		}
	}
	return false
}

func valueCarriesCacheControl(value any) bool {
	switch v := value.(type) {
	case map[string]any:
		if v["cache_control"] != nil {
			return true
		}
		for _, nested := range v {
			if valueCarriesCacheControl(nested) {
				return true
			}
		}
	case []any:
		for _, nested := range v {
			if valueCarriesCacheControl(nested) {
				return true
			}
		}
	}
	return false
}

func rawMessageCarriesCacheControl(raw json.RawMessage) bool {
	return rawCarriesCacheControl(raw)
}

// rawIsEphemeralMessage reports whether one rendered message is a wire-ephemeral
// note or the fold anchor rather than stable conversation content. The markers
// are relay-owned bytes (doctrine/nudge/directive/summary header/anchor note),
// never client content, so the classification is content-free.
func rawIsEphemeralMessage(raw json.RawMessage) bool {
	text := rawMessageText(raw)
	if text == "" {
		return false
	}
	for _, marker := range ephemeralMessageMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// ephemeralMessageMarkers are relay-owned opening bytes. A rendered message
// carrying one is never part of the stable provider prefix.
var ephemeralMessageMarkers = []string{
	core.SummaryHeader,
	"Context compression\nYou have a compress tool",
	"Context upkeep suggestion",
	"[System context update]",
	directiveMarkerText,
}

// directiveMarkerText mirrors core.DirectiveMarker without importing the
// engine; it is the wire-visible opening of a decided compression directive.
const directiveMarkerText = "[bili-compress-directive]"

func rawMessageText(raw json.RawMessage) string {
	var env struct {
		Content any `json:"content"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return ""
	}
	switch v := env.Content.(type) {
	case string:
		return v
	case []any:
		var builder strings.Builder
		for _, entry := range v {
			block, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := block["text"].(string); ok {
				builder.WriteString(text)
				builder.WriteString("\n")
			}
		}
		return builder.String()
	}
	return ""
}
