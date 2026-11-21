package wire

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

func prefixTestBody(t *testing.T, system any, messages []any) []byte {
	t.Helper()
	payload := map[string]any{
		"model":      "claude-test",
		"max_tokens": 4096,
		"messages":   messages,
	}
	if system != nil {
		payload["system"] = system
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return raw
}

func TestPrefixDiagAnthropicStablePrefix(t *testing.T) {
	stable := []any{
		map[string]any{"role": "user", "content": "first"},
		map[string]any{"role": "assistant", "content": "reply"},
	}
	// A fold round: the stable head, the fold anchor, the tool exchange and the
	// doctrine tail.
	fold := append(append([]any{}, stable...),
		map[string]any{"role": "user", "content": core.SummaryHeader + " — setup\nsummary"},
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "toolu_1", "name": "compress", "input": map[string]any{}}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "ok"}}},
		map[string]any{"role": "user", "content": core.SystemDoctrine},
	)
	// The next stateless reuse turn: the stable head, the SAME fold anchor, and
	// a fresh tail.
	reuse := append(append([]any{}, stable...),
		map[string]any{"role": "user", "content": core.SummaryHeader + " — setup\nsummary"},
		map[string]any{"role": "assistant", "content": "reply"},
		map[string]any{"role": "user", "content": "continue"},
	)
	foldBody := prefixTestBody(t, "system head", fold)
	reuseBody := prefixTestBody(t, "system head", reuse)

	foldDiag, err := PrefixDiagOf(core.ProtocolAnthropic, foldBody)
	if err != nil {
		t.Fatalf("fold diag: %v", err)
	}
	reuseDiag, err := PrefixDiagOf(core.ProtocolAnthropic, reuseBody)
	if err != nil {
		t.Fatalf("reuse diag: %v", err)
	}
	if foldDiag.StableMessages != 2 || reuseDiag.StableMessages != 2 {
		t.Fatalf("stable messages = %d/%d, want 2/2", foldDiag.StableMessages, reuseDiag.StableMessages)
	}
	if foldDiag.FirstEphemeral != 2 {
		t.Fatalf("first ephemeral = %d, want the fold anchor at 2", foldDiag.FirstEphemeral)
	}
	if foldDiag.SystemHash != reuseDiag.SystemHash || foldDiag.ToolsHash != reuseDiag.ToolsHash {
		t.Fatalf("head hashes differ: system %s/%s tools %s/%s",
			foldDiag.SystemHash, reuseDiag.SystemHash, foldDiag.ToolsHash, reuseDiag.ToolsHash)
	}
	diff := ComparePrefixes(foldDiag, reuseDiag)
	if !diff.StablePrefixEqual {
		t.Fatalf("stable prefix not equal: %+v", diff)
	}
	if diff.SystemDiff || diff.ToolsDiff {
		t.Fatalf("head diff: %+v", diff)
	}
	// The stable head AND the fold anchor match; the divergence starts at the
	// ephemeral tail (the fold round's tool_use vs the reuse turn's reply).
	if diff.FirstDiffIndex != 3 || diff.FirstDiffRole == "" {
		t.Fatalf("first diff = %d (%q), want 3", diff.FirstDiffIndex, diff.FirstDiffRole)
	}
	if diff.SharedMessages != 3 {
		t.Fatalf("shared messages = %d, want 3", diff.SharedMessages)
	}
}

func TestPrefixDiagCacheMarkPositions(t *testing.T) {
	body := prefixTestBody(t, nil, []any{
		map[string]any{"role": "user", "content": []any{map[string]any{
			"type": "text", "text": "marked", "cache_control": map[string]any{"type": "ephemeral"},
		}}},
		map[string]any{"role": "assistant", "content": "plain"},
	})
	diag, err := PrefixDiagOf(core.ProtocolAnthropic, body)
	if err != nil {
		t.Fatalf("diag: %v", err)
	}
	if !reflect.DeepEqual(diag.CacheMarkPositions, []int{0}) {
		t.Fatalf("mark positions = %v, want [0]", diag.CacheMarkPositions)
	}
	if diag.SystemCached || diag.ToolsCached {
		t.Fatalf("system/tools reported cached: %+v", diag)
	}
}

func TestExtendAnthropicMessageMarks(t *testing.T) {
	messages := []core.Message{
		{Role: "user", RawID: "k1", Text: "one"},
		{Role: "assistant", RawID: "k2", Text: "two"},
		{Role: "user", RawID: "k3", Text: "three"},
		{Role: "assistant", RawID: "k4", Text: "four"},
	}
	// A live previous mark is kept; the budget is filled newest-first.
	plan := ExtendAnthropicMessageMarks(messages, 0, []string{"k1"}, 3)
	if !reflect.DeepEqual(plan.MessageIDs, []string{"k1", "k4", "k3"}) {
		t.Fatalf("filled plan = %v, want [k1 k4 k3]", plan.MessageIDs)
	}
	for _, key := range plan.MessageIDs {
		if !plan.Marks[key] {
			t.Fatalf("mark set missing %q: %v", key, plan.Marks)
		}
	}
	// A retired (absent) previous mark is dropped before filling.
	plan = ExtendAnthropicMessageMarks(messages, 0, []string{"gone", "k2"}, 3)
	if !reflect.DeepEqual(plan.MessageIDs, []string{"k2", "k4", "k3"}) {
		t.Fatalf("retired plan = %v, want [k2 k4 k3]", plan.MessageIDs)
	}
	// The hard cap is never exceeded.
	plan = ExtendAnthropicMessageMarks(messages, 0, nil, 99)
	if len(plan.MessageIDs) != AnthropicMessageMarkCap {
		t.Fatalf("cap plan = %v, want %d marks", plan.MessageIDs, AnthropicMessageMarkCap)
	}
	// No messages => no marks.
	if got := ExtendAnthropicMessageMarks(nil, 0, []string{"k1"}, 3); len(got.MessageIDs) != 0 {
		t.Fatalf("empty plan = %v", got.MessageIDs)
	}
}
