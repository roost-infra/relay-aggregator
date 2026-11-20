package wire

import (
	"encoding/json"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// TestAnthropicRenderPreservesStringShapeForSnapshotRows pins the byte-prefix
// half of the snapshot render: a transcript row cannot address the live
// request's message array (its msg_index is a transcript-unique composite), but
// MetaContentString remembers that the client sent a bare string. Rendering it
// as [{type:text}] would change the outbound bytes on every turn and collapse
// the provider's prompt-cache prefix.
func TestAnthropicRenderPreservesStringShapeForSnapshotRows(t *testing.T) {
	original := []byte(`{"model":"claude-test","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}`)
	req := &Request{
		Protocol: core.ProtocolAnthropic,
		Model:    "claude-test",
		Original: original,
		Messages: []core.Message{{
			Role:        "user",
			ContentType: "text",
			Text:        "[ref=m00001] hello",
			Meta: map[string]string{
				MetaMsgIndex:      "1000000", // composite transcript index, not 0
				MetaContentString: "true",
			},
		}},
	}
	body, err := anthropicAdapter{}.RenderRequest(req, req.Messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest: %v", err)
	}
	var doc struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(doc.Messages) != 1 {
		t.Fatalf("messages = %d", len(doc.Messages))
	}
	content, ok := doc.Messages[0]["content"].(string)
	if !ok || content != "[ref=m00001] hello" {
		t.Fatalf("content = %#v, want the preserved string shape", doc.Messages[0]["content"])
	}

	// A row without the shape marker keeps the array form (tool results,
	// synthetic summaries and content-block clients must not be stringified).
	req.Messages[0].Meta = map[string]string{MetaMsgIndex: "1000001"}
	body, err = anthropicAdapter{}.RenderRequest(req, req.Messages, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderRequest without marker: %v", err)
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := doc.Messages[0]["content"].([]any); !ok {
		t.Fatalf("content = %#v, want the array shape", doc.Messages[0]["content"])
	}
}
