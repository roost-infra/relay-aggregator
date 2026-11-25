package cacheid

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

const (
	// DefaultPrefixMessages is the number of leading conversation messages
	// that participate in the cache prefix key. The prompt cache is anchored
	// at the stable head of the conversation; a bounded window keeps the key
	// cheap on very long replays while still distinguishing different
	// conversations.
	DefaultPrefixMessages = 16

	// MaxPrefixMessages bounds the configurable window. A larger window buys
	// little: cache affinity only needs to identify the stable head.
	MaxPrefixMessages = 512

	// prefixDomain versions the hash. Bump it whenever the canonical
	// projection changes so old keys can never be confused with new ones.
	prefixDomain = "roost-cache-prefix-v1"
)

// PrefixKey hashes the exact prompt prefix the relay forwards upstream:
// the downstream model, the out-of-band system/instructions slot, the tool
// definitions and the first maxMessages conversation messages.
//
// The model is passed explicitly instead of read from the body because an
// upstream model alias rewrite is transport-only: the same logical request
// must keep one cache identity across upstreams that expose different provider
// model ids.
//
// Two transport-level differences are deliberately normalized away:
//   - object key order (canonical JSON),
//   - cache_control markers (they are cache hints, not content, and the
//     auto-breakpoint injector may move them between requests).
//
// maxMessages <= 0 falls back to DefaultPrefixMessages; values above
// MaxPrefixMessages are clamped.
func PrefixKey(protocol core.Protocol, body []byte, model string, maxMessages int) (string, error) {
	if len(body) == 0 {
		return "", errors.New("cacheid: empty request body")
	}
	root, err := decodeObject(body)
	if err != nil {
		return "", fmt.Errorf("cacheid: decode request body: %w", err)
	}
	model = strings.TrimSpace(model)
	if model == "" {
		model, _ = root["model"].(string)
		model = strings.TrimSpace(model)
	}
	if model == "" {
		return "", errors.New("cacheid: request body carries no model")
	}
	if maxMessages <= 0 {
		maxMessages = DefaultPrefixMessages
	}
	if maxMessages > MaxPrefixMessages {
		maxMessages = MaxPrefixMessages
	}

	projection := map[string]any{"model": model}
	switch protocol {
	case core.ProtocolOpenAIChat, core.ProtocolAnthropic:
		projection["system"] = root["system"]
		projection["tools"] = toolsProjection(root["tools"])
		messages, _ := root["messages"].([]any)
		projection["messages"] = firstMessages(messages, maxMessages)
	case core.ProtocolOpenAIResponses:
		projection["system"] = root["instructions"]
		projection["tools"] = toolsProjection(root["tools"])
		switch input := root["input"].(type) {
		case string:
			projection["messages"] = []any{map[string]any{"role": "user", "content": input}}
		case []any:
			projection["messages"] = firstMessages(input, maxMessages)
		default:
			projection["messages"] = []any{}
		}
	default:
		return "", fmt.Errorf("cacheid: unsupported protocol %q", protocol)
	}

	canonical := canonicalJSON(projection)
	sum := sha256.Sum256([]byte(prefixDomain + "\n" + canonical))
	return hex.EncodeToString(sum[:]), nil
}

// toolsProjection normalizes an absent tool list and an explicitly empty one to
// the same value: both mean "the request has no tools".
func toolsProjection(value any) []any {
	if tools, ok := value.([]any); ok {
		return tools
	}
	return []any{}
}

func firstMessages(messages []any, max int) []any {
	if len(messages) <= max {
		return messages
	}
	return messages[:max]
}

// canonicalJSON serializes a projection deterministically. It drops every
// cache_control key recursively and preserves JSON numbers verbatim.
func canonicalJSON(value any) string {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(canonicalValue(value)); err != nil {
		// The projection only contains decoded JSON values, so encoding can
		// only fail on an unsupported type; degrade to a deterministic empty
		// object rather than panicking on the request path.
		return "{}"
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func canonicalValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			if key == "cache_control" {
				continue
			}
			out[key] = canonicalValue(item)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = canonicalValue(item)
		}
		return out
	default:
		return value
	}
}

func decodeObject(body []byte) (map[string]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	root, ok := decoded.(map[string]any)
	if !ok {
		return nil, errors.New("request body is not a JSON object")
	}
	return root, nil
}
