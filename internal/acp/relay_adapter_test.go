package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/acpstore"
)

// Sample bodies deliberately include fields outside the codec's fold space
// (system prompts, tool definitions, unknown top-level keys). The adapter must
// preserve them; only the conversation container is rebuilt.
const anthropicBodyJSON = `{
  "model": "claude-sonnet-4",
  "max_tokens": 1024,
  "system": [{"type": "text", "text": "be terse", "cache_control": {"type": "ephemeral"}}],
  "messages": [
    {"role": "user", "content": "read the config"},
    {"role": "assistant", "content": [{"type": "tool_use", "id": "tu_1", "name": "read_file", "input": {"path": "config.yaml"}}]},
    {"role": "user", "content": [{"type": "tool_result", "tool_use_id": "tu_1", "content": "x: 1"}]},
    {"role": "assistant", "content": "done"}
  ],
  "metadata": {"trace": "keep-me"}
}`

const openAIBodyJSON = `{
  "model": "gpt-5",
  "temperature": 0,
  "messages": [
    {"role": "developer", "content": [{"type": "text", "text": "be terse"}]},
    {"role": "user", "content": "read the config"},
    {"role": "assistant", "content": null, "tool_calls": [{"id": "call_1", "type": "function", "function": {"name": "read_file", "arguments": "{\"path\":\"config.yaml\"}"}}]},
    {"role": "tool", "tool_call_id": "call_1", "content": "x: 1"},
    {"role": "assistant", "content": "done"}
  ],
  "metadata": {"trace": "keep-me"}
}`

const responsesBodyJSON = `{
  "model": "gpt-5",
  "instructions": "be terse",
  "stream": true,
  "input": [
    {"type": "message", "role": "user", "content": [{"type": "input_text", "text": "read the config"}]},
    {"type": "function_call", "call_id": "fc_1", "name": "read_file", "arguments": "{\"path\":\"config.yaml\"}"},
    {"type": "function_call_output", "call_id": "fc_1", "output": "x: 1"},
    {"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "done"}]}
  ],
  "metadata": {"trace": "keep-me"}
}`

const googleBodyJSON = `{
  "model": "gemini-2.5",
  "systemInstruction": {"parts": [{"text": "be terse"}]},
  "contents": [
    {"role": "user", "parts": [{"text": "read the config"}]},
    {"role": "model", "parts": [{"functionCall": {"name": "read_file", "args": {"path": "config.yaml"}, "id": "call_g"}}]},
    {"role": "user", "parts": [{"functionResponse": {"name": "read_file", "response": {"output": "x: 1"}, "id": "call_g"}}]},
    {"role": "model", "parts": [{"text": "done"}]}
  ],
  "generationConfig": {"temperature": 0}
}`

func mustParseBody(t *testing.T, text string) any {
	t.Helper()
	body, ok := acp.ParseWireJSON(text)
	if !ok {
		t.Fatalf("parse body: invalid JSON")
	}
	return body
}

func relaySamples(t *testing.T) []struct {
	name     string
	protocol acp.RelayProtocol
	bodyJSON string
	field    string
} {
	t.Helper()
	return []struct {
		name     string
		protocol acp.RelayProtocol
		bodyJSON string
		field    string
	}{
		{"anthropic", acp.RelayProtocolAnthropic, anthropicBodyJSON, "messages"},
		{"openai", acp.RelayProtocolOpenAI, openAIBodyJSON, "messages"},
		{"responses", acp.RelayProtocolResponses, responsesBodyJSON, "input"},
		{"google", acp.RelayProtocolGoogle, googleBodyJSON, "contents"},
	}
}

func fixedOptions() acp.RelayAdapterOptions {
	return acp.RelayAdapterOptions{
		Enabled: true,
		Config:  acp.DefaultConfig(200_000, acp.ConfigOverrides{}),
		Now:     func() int64 { return 1_700_000_000_000 },
	}
}

func TestTransformRelayBodyFourProtocolsNoMutation(t *testing.T) {
	ctx := context.Background()
	for _, sample := range relaySamples(t) {
		sample := sample
		t.Run(sample.name, func(t *testing.T) {
			body := mustParseBody(t, sample.bodyJSON)
			beforeBody := acp.StringifyWireJSON(body)
			state := acp.CreateInitialState()
			beforeState, err := json.Marshal(state)
			if err != nil {
				t.Fatalf("marshal state: %v", err)
			}

			result, err := acp.TransformRelayBody(ctx, sample.protocol, body, state, fixedOptions())
			if err != nil {
				t.Fatalf("TransformRelayBody: %v", err)
			}
			if got := acp.StringifyWireJSON(body); got != beforeBody {
				t.Fatalf("input body mutated\n got: %s\nwant: %s", got, beforeBody)
			}
			afterState, err := json.Marshal(state)
			if err != nil {
				t.Fatalf("marshal state after: %v", err)
			}
			if string(afterState) != string(beforeState) {
				t.Fatalf("input state mutated\n got: %s\nwant: %s", afterState, beforeState)
			}
			if result.State == nil {
				t.Fatal("nil result state")
			}
			if result.Metadata.Protocol != sample.protocol {
				t.Fatalf("metadata protocol = %q", result.Metadata.Protocol)
			}
			if result.Metadata.MessagesBefore == 0 {
				t.Fatal("metadata messagesBefore = 0")
			}
			if result.Metadata.TokensBefore == 0 {
				t.Fatal("metadata tokensBefore = 0")
			}

			var decoded map[string]any
			if err := json.Unmarshal([]byte(result.BodyJSON()), &decoded); err != nil {
				t.Fatalf("result body is not valid JSON: %v\n%s", err, result.BodyJSON())
			}
			container, ok := decoded[sample.field]
			if !ok {
				t.Fatalf("result body lost %q: %s", sample.field, result.BodyJSON())
			}
			if _, ok := container.([]any); !ok {
				t.Fatalf("result %q is %T, want array", sample.field, container)
			}
			if decoded["model"] == nil {
				t.Fatalf("result body lost the top-level model field: %s", result.BodyJSON())
			}
		})
	}
}

func TestDetectRelayProtocolSamples(t *testing.T) {
	want := []acp.RelayProtocol{
		acp.RelayProtocolAnthropic,
		acp.RelayProtocolOpenAI,
		acp.RelayProtocolResponses,
		acp.RelayProtocolGoogle,
	}
	samples := relaySamples(t)
	for index, sample := range samples {
		got, ok := acp.DetectRelayProtocol(mustParseBody(t, sample.bodyJSON))
		if !ok || got != want[index] {
			t.Errorf("%s detected = %q/%v, want %q", sample.name, got, ok, want[index])
		}
	}
}

func TestTransformRelayBodyDisabledIsPassThrough(t *testing.T) {
	body := mustParseBody(t, anthropicBodyJSON)
	before := acp.StringifyWireJSON(body)
	state := acp.CreateInitialState()
	options := fixedOptions()
	options.Enabled = false

	result, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolAnthropic, body, state, options)
	if err != nil {
		t.Fatalf("TransformRelayBody: %v", err)
	}
	if got := result.BodyJSON(); got != before {
		t.Fatalf("disabled adapter changed body\n got: %s\nwant: %s", got, before)
	}
	if result.Metadata.Enabled || result.Metadata.Applied {
		t.Fatalf("disabled metadata = %+v", result.Metadata)
	}
	if result.Metadata.SkippedReason != "disabled" {
		t.Fatalf("skipped reason = %q", result.Metadata.SkippedReason)
	}
}

func TestTransformRelayBodyAppliesCompression(t *testing.T) {
	body := mustParseBody(t, anthropicBodyJSON)
	state := acp.CreateInitialState()
	options := fixedOptions()
	options.Config = acp.DefaultConfig(50, acp.ConfigOverrides{})
	options.Config.PreserveRecentMessages = 1
	options.Config.PreserveRecentTokens = 0

	result, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolAnthropic, body, state, options)
	if err != nil {
		t.Fatalf("TransformRelayBody: %v", err)
	}
	if !result.Metadata.Applied {
		t.Fatalf("expected an applied transform, metadata = %+v", result.Metadata)
	}
}

func TestTransformRelayBodyStateRoundTripWithMemoryStore(t *testing.T) {
	ctx := context.Background()
	store := acpstore.NewMemoryStore()
	key, err := acpstore.KeyFromHeader("org-state", "user-state", "session-state")
	if err != nil {
		t.Fatalf("key: %v", err)
	}
	body := mustParseBody(t, anthropicBodyJSON)
	options := fixedOptions()
	options.Config = acp.DefaultConfig(50, acp.ConfigOverrides{})
	options.Config.PreserveRecentMessages = 1
	options.Config.PreserveRecentTokens = 0
	options.SessionID = key.SessionID

	first, err := acp.TransformRelayBody(ctx, acp.RelayProtocolAnthropic, body, nil, options)
	if err != nil {
		t.Fatalf("first transform: %v", err)
	}
	firstStateJSON, err := json.Marshal(first.State)
	if err != nil {
		t.Fatalf("marshal first state: %v", err)
	}
	if err := store.Save(ctx, key, *first.State, time.Hour); err != nil {
		t.Fatalf("save: %v", err)
	}
	loaded, found, err := store.Load(ctx, key)
	if err != nil || !found {
		t.Fatalf("load = found %v err %v", found, err)
	}
	loadedJSON, err := json.Marshal(loaded)
	if err != nil {
		t.Fatalf("marshal loaded state: %v", err)
	}
	if string(loadedJSON) != string(firstStateJSON) {
		t.Fatalf("store changed state JSON\n got: %s\nwant: %s", loadedJSON, firstStateJSON)
	}

	second, err := acp.TransformRelayBody(ctx, acp.RelayProtocolAnthropic, body, &loaded, options)
	if err != nil {
		t.Fatalf("second transform: %v", err)
	}
	if err := store.Save(ctx, key, *second.State, time.Hour); err != nil {
		t.Fatalf("save second: %v", err)
	}
	reloaded, found, err := store.Load(ctx, key)
	if err != nil || !found {
		t.Fatalf("reload = found %v err %v", found, err)
	}
	if _, err := json.Marshal(reloaded); err != nil {
		t.Fatalf("marshal reloaded state: %v", err)
	}
}

func TestRelayPreflightHook(t *testing.T) {
	body := mustParseBody(t, anthropicBodyJSON)
	called := 0
	options := fixedOptions()
	options.Config = acp.DefaultConfig(100, acp.ConfigOverrides{})
	options.Preflight = acp.RelayPreflightOptions{
		Enabled:         true,
		ThresholdTokens: 1,
		Deps: acp.PreflightDeps{
			ApplyRanges: func([]acp.ParsedRange, *acp.RewriteCtx, acp.ApplyRangesOptions) acp.ProxyToolResult {
				return acp.ProxyToolResult{Outcome: "refused", Text: "test refusal"}
			},
		},
		Run: func(deps acp.PreflightDeps, messages []acp.CoreMessage) acp.PreflightResult {
			called++
			if deps.Core == nil {
				t.Error("preflight deps.Core is nil")
			}
			if deps.Session == nil || deps.Session.State == nil {
				t.Error("preflight deps.Session/State is nil")
			}
			if deps.Protocol != acp.ProtocolAnthropic {
				t.Errorf("preflight protocol = %q", deps.Protocol)
			}
			if deps.Signal == nil {
				t.Error("preflight signal is nil")
			}
			if len(messages) == 0 {
				t.Error("preflight messages are empty")
			}
			return acp.PreflightResult{CompressedRanges: 1, SavedTokens: 12.5, FitsWindow: true}
		},
	}

	result, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolAnthropic, body, nil, options)
	if err != nil {
		t.Fatalf("TransformRelayBody: %v", err)
	}
	if called != 1 {
		t.Fatalf("preflight Run called %d times, want 1", called)
	}
	if result.Metadata.Preflight == nil || !result.Metadata.Preflight.Ran {
		t.Fatalf("preflight metadata = %+v", result.Metadata.Preflight)
	}
	if result.Metadata.Preflight.ThresholdTokens != 1 ||
		result.Metadata.Preflight.CompressedRanges != 1 ||
		result.Metadata.Preflight.SavedTokens != 12.5 ||
		!result.Metadata.Preflight.FitsWindow {
		t.Fatalf("preflight metadata = %+v", result.Metadata.Preflight)
	}
}

func TestRelayPreflightSkipsSafely(t *testing.T) {
	body := mustParseBody(t, anthropicBodyJSON)
	base := fixedOptions()
	base.Config = acp.DefaultConfig(100, acp.ConfigOverrides{})

	cases := []struct {
		name   string
		mutate func(*acp.RelayAdapterOptions)
		reason string
	}{
		{
			name: "below threshold",
			mutate: func(options *acp.RelayAdapterOptions) {
				options.Preflight = acp.RelayPreflightOptions{Enabled: true, ThresholdTokens: 1_000_000}
			},
			reason: "below-threshold",
		},
		{
			name: "no apply seam",
			mutate: func(options *acp.RelayAdapterOptions) {
				options.Preflight = acp.RelayPreflightOptions{
					Enabled: true, ThresholdTokens: 1,
					Run: func(acp.PreflightDeps, []acp.CoreMessage) acp.PreflightResult { return acp.PreflightResult{} },
				}
			},
			reason: "apply-seam-missing",
		},
		{
			name: "no summary lane",
			mutate: func(options *acp.RelayAdapterOptions) {
				options.Preflight = acp.RelayPreflightOptions{
					Enabled: true, ThresholdTokens: 1,
					Deps: acp.PreflightDeps{
						ApplyRanges: func([]acp.ParsedRange, *acp.RewriteCtx, acp.ApplyRangesOptions) acp.ProxyToolResult {
							return acp.ProxyToolResult{Outcome: "refused"}
						},
					},
				}
			},
			reason: "summary-lane-missing",
		},
	}
	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			options := base
			testCase.mutate(&options)
			result, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolAnthropic, body, nil, options)
			if err != nil {
				t.Fatalf("TransformRelayBody: %v", err)
			}
			if result.Metadata.Preflight == nil {
				t.Fatal("preflight metadata is nil")
			}
			if result.Metadata.Preflight.Ran {
				t.Fatal("preflight ran when it should have been skipped")
			}
			if result.Metadata.Preflight.SkippedReason != testCase.reason {
				t.Fatalf("skip reason = %q, want %q", result.Metadata.Preflight.SkippedReason, testCase.reason)
			}
		})
	}
}

func TestTransformRelayBodyPreservesNonConversationFields(t *testing.T) {
	for _, sample := range relaySamples(t) {
		sample := sample
		t.Run(sample.name, func(t *testing.T) {
			body := mustParseBody(t, sample.bodyJSON)
			result, err := acp.TransformRelayBody(context.Background(), sample.protocol, body, nil, fixedOptions())
			if err != nil {
				t.Fatalf("TransformRelayBody: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal([]byte(result.BodyJSON()), &decoded); err != nil {
				t.Fatalf("decode result: %v", err)
			}
			switch sample.protocol {
			case acp.RelayProtocolAnthropic:
				system, ok := decoded["system"].([]any)
				if !ok || len(system) != 1 {
					t.Fatalf("anthropic system = %#v", decoded["system"])
				}
				block, _ := system[0].(map[string]any)
				if block["text"] != "be terse" || block["cache_control"] == nil {
					t.Fatalf("anthropic system block = %#v", block)
				}
				metadata, _ := decoded["metadata"].(map[string]any)
				if metadata["trace"] != "keep-me" {
					t.Fatalf("anthropic metadata = %#v", decoded["metadata"])
				}
			case acp.RelayProtocolOpenAI:
				messages, _ := decoded["messages"].([]any)
				head, _ := messages[0].(map[string]any)
				if head["role"] != "developer" {
					t.Fatalf("openai leading role = %#v, want developer", head["role"])
				}
				metadata, _ := decoded["metadata"].(map[string]any)
				if metadata["trace"] != "keep-me" {
					t.Fatalf("openai metadata = %#v", decoded["metadata"])
				}
			case acp.RelayProtocolResponses:
				if decoded["instructions"] != "be terse" || decoded["stream"] != true {
					t.Fatalf("responses top-level fields = %#v", decoded)
				}
				metadata, _ := decoded["metadata"].(map[string]any)
				if metadata["trace"] != "keep-me" {
					t.Fatalf("responses metadata = %#v", decoded["metadata"])
				}
			case acp.RelayProtocolGoogle:
				system, ok := decoded["systemInstruction"].(map[string]any)
				if !ok || system["parts"] == nil {
					t.Fatalf("google systemInstruction = %#v", decoded["systemInstruction"])
				}
				generation, _ := decoded["generationConfig"].(map[string]any)
				if generation["temperature"] != float64(0) {
					t.Fatalf("google generationConfig = %#v", decoded["generationConfig"])
				}
			}
		})
	}
}

func TestTransformRelayBodyResponsesStringInput(t *testing.T) {
	body := mustParseBody(t, `{"model":"gpt-5","instructions":"be terse","input":"say hello"}`)
	result, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolResponses, body, nil, fixedOptions())
	if err != nil {
		t.Fatalf("TransformRelayBody: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(result.BodyJSON()), &decoded); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if decoded["instructions"] != "be terse" {
		t.Fatalf("instructions = %#v", decoded["instructions"])
	}
	switch input := decoded["input"].(type) {
	case string:
		if !strings.Contains(input, "say hello") {
			t.Fatalf("string input = %q", input)
		}
	case []any:
		if len(input) == 0 {
			t.Fatal("array input is empty")
		}
	default:
		t.Fatalf("input = %T %#v", decoded["input"], decoded["input"])
	}
}

func TestTransformRelayBodyRejectsInvalidInput(t *testing.T) {
	if _, err := acp.TransformRelayBody(context.Background(), "bogus", mustParseBody(t, anthropicBodyJSON), nil, fixedOptions()); !errors.Is(err, acp.ErrRelayInvalidProtocol) {
		t.Fatalf("invalid protocol error = %v", err)
	}
	if _, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolAnthropic, []any{}, nil, fixedOptions()); !errors.Is(err, acp.ErrRelayInvalidBody) {
		t.Fatalf("non-object body error = %v", err)
	}
	if _, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolAnthropic, mustParseBody(t, `{"model":"x"}`), nil, fixedOptions()); !errors.Is(err, acp.ErrRelayInvalidBody) {
		t.Fatalf("missing messages error = %v", err)
	}
	if _, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolResponses, mustParseBody(t, `{"model":"x"}`), nil, fixedOptions()); !errors.Is(err, acp.ErrRelayInvalidBody) {
		t.Fatalf("missing input error = %v", err)
	}
	if _, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolGoogle, mustParseBody(t, `{"model":"x"}`), nil, fixedOptions()); !errors.Is(err, acp.ErrRelayInvalidBody) {
		t.Fatalf("missing contents error = %v", err)
	}
}

func TestActiveTransformPreservesToolPayloadsAndSignatures(t *testing.T) {
	const summary = "look up the file"
	cases := []struct {
		name     string
		protocol acp.RelayProtocol
		body     string
		checks   func(t *testing.T, raw string)
	}{
		{
			name:     "anthropic",
			protocol: acp.RelayProtocolAnthropic,
			body: `{
  "model":"claude-sonnet-4","max_tokens":128,
  "messages":[
    {"role":"user","content":"read the config"},
    {"role":"assistant","content":[
      {"type":"thinking","thinking":"look up the file","signature":"sig-keep"},
      {"type":"tool_use","id":"tu_1","name":"read_file","input":{"path":"config.yaml"}}
    ]},
    {"role":"user","content":[{"type":"tool_result","tool_use_id":"tu_1","content":"x: 1"}]},
    {"role":"assistant","content":"done"}
  ]
}`,
			checks: func(t *testing.T, raw string) {
				var body map[string]any
				if err := json.Unmarshal([]byte(raw), &body); err != nil {
					t.Fatal(err)
				}
				messages := body["messages"].([]any)
				assistant := messages[1].(map[string]any)
				blocks := assistant["content"].([]any)
				thinking := blocks[0].(map[string]any)
				if thinking["thinking"] != summary || thinking["signature"] != "sig-keep" {
					t.Fatalf("thinking block = %#v", thinking)
				}
				if strings.Contains(fmtSprint(thinking["thinking"]), "<acp ") {
					t.Fatalf("signed thinking was tagged: %#v", thinking)
				}
				tool := blocks[1].(map[string]any)
				input, _ := tool["input"].(map[string]any)
				if tool["id"] != "tu_1" || input["path"] != "config.yaml" {
					t.Fatalf("tool_use = %#v", tool)
				}
				result := messages[2].(map[string]any)
				resultBlocks := result["content"].([]any)
				got := resultBlocks[0].(map[string]any)["content"]
				if got != "x: 1" {
					t.Fatalf("tool_result content = %#v", got)
				}
			},
		},
		{
			name:     "openai",
			protocol: acp.RelayProtocolOpenAI,
			body: `{
  "model":"gpt-5",
  "messages":[
    {"role":"user","content":"read the config"},
    {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"config.yaml\"}"}}]},
    {"role":"tool","tool_call_id":"call_1","content":"x: 1"},
    {"role":"assistant","content":"done"}
  ]
}`,
			checks: func(t *testing.T, raw string) {
				var body map[string]any
				if err := json.Unmarshal([]byte(raw), &body); err != nil {
					t.Fatal(err)
				}
				messages := body["messages"].([]any)
				assistant := messages[1].(map[string]any)
				calls := assistant["tool_calls"].([]any)
				call := calls[0].(map[string]any)
				fn := call["function"].(map[string]any)
				if call["id"] != "call_1" || fn["arguments"] != `{"path":"config.yaml"}` {
					t.Fatalf("tool call = %#v", call)
				}
				tool := messages[2].(map[string]any)
				if tool["content"] != "x: 1" || tool["tool_call_id"] != "call_1" {
					t.Fatalf("tool message = %#v", tool)
				}
			},
		},
		{
			name:     "responses",
			protocol: acp.RelayProtocolResponses,
			body: `{
  "model":"gpt-5",
  "input":[
    {"type":"message","role":"user","content":[{"type":"input_text","text":"read the config"}]},
    {"type":"function_call","call_id":"fc_1","name":"read_file","arguments":"{\"path\":\"config.yaml\"}"},
    {"type":"function_call_output","call_id":"fc_1","output":"x: 1"}
  ]
}`,
			checks: func(t *testing.T, raw string) {
				var body map[string]any
				if err := json.Unmarshal([]byte(raw), &body); err != nil {
					t.Fatal(err)
				}
				items := body["input"].([]any)
				call := items[1].(map[string]any)
				if call["call_id"] != "fc_1" || call["arguments"] != `{"path":"config.yaml"}` {
					t.Fatalf("function_call = %#v", call)
				}
				out := items[2].(map[string]any)
				if out["output"] != "x: 1" || out["call_id"] != "fc_1" {
					t.Fatalf("function_call_output = %#v", out)
				}
			},
		},
		{
			name:     "google",
			protocol: acp.RelayProtocolGoogle,
			body: `{
  "contents":[
    {"role":"user","parts":[{"text":"read the config"}]},
    {"role":"model","parts":[
      {"text":"look up the file","thought":true,"thoughtSignature":"sig-keep"},
      {"functionCall":{"name":"read_file","args":{"path":"config.yaml"},"id":"fc_g"},"thoughtSignature":"sig-call"}
    ]},
    {"role":"user","parts":[{"functionResponse":{"name":"read_file","id":"fc_g","response":{"output":"x: 1"}}}]}
  ]
}`,
			checks: func(t *testing.T, raw string) {
				if strings.Contains(raw, "<acp ") && strings.Contains(raw, "config.yaml") {
					// User text may carry a ref tag. Tool args and the signed
					// thought must not.
				}
				var body map[string]any
				if err := json.Unmarshal([]byte(raw), &body); err != nil {
					t.Fatal(err)
				}
				contents := body["contents"].([]any)
				model := contents[1].(map[string]any)
				parts := model["parts"].([]any)
				thought := parts[0].(map[string]any)
				if thought["text"] != summary || thought["thoughtSignature"] != "sig-keep" {
					t.Fatalf("thought = %#v", thought)
				}
				callPart := parts[1].(map[string]any)
				call := callPart["functionCall"].(map[string]any)
				args := call["args"].(map[string]any)
				if args["path"] != "config.yaml" || call["id"] != "fc_g" {
					t.Fatalf("functionCall = %#v", callPart)
				}
				if callPart["thoughtSignature"] != "sig-call" {
					t.Fatalf("functionCall lost thoughtSignature: %#v", callPart)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := acp.TransformRelayBody(context.Background(), tc.protocol, mustParseBody(t, tc.body), acp.CreateInitialState(), fixedOptions())
			if err != nil {
				t.Fatalf("TransformRelayBody: %v", err)
			}
			if !result.Metadata.Applied {
				t.Fatalf("expected ref rendering to mark the turn applied: %+v", result.Metadata)
			}
			tc.checks(t, result.BodyJSON())
		})
	}
}

func fmtSprint(value any) string {
	return strings.TrimSpace(strings.ReplaceAll(stringify(value), "\n", " "))
}

func stringify(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(data)
}

func TestTransformRelayBodyEmptyConversation(t *testing.T) {
	body := mustParseBody(t, `{"model":"claude-x","messages":[]}`)
	result, err := acp.TransformRelayBody(context.Background(), acp.RelayProtocolAnthropic, body, nil, fixedOptions())
	if err != nil {
		t.Fatalf("TransformRelayBody: %v", err)
	}
	if result.State == nil {
		t.Fatal("nil state")
	}
	if result.Metadata.MessagesBefore != 0 || result.Metadata.MessagesAfter != 0 {
		t.Fatalf("metadata = %+v", result.Metadata)
	}
}

// relayNudgeOptions lowers the nudge growth thresholds and the minimum
// compressible range so a ~600-token conversation sits in the 45%-75% band
// that triggers the gentle first-sight nudge without emergency truncation.
func relayNudgeOptions() acp.RelayAdapterOptions {
	growth := 100.0
	minGrowthFloor := 20.0
	minGrowthRatio := 0.1
	minRange := 100
	preserveMessages := 1
	preserveTokens := 0
	limit := 1000
	options := fixedOptions()
	options.Config = acp.DefaultConfig(limit, acp.ConfigOverrides{
		Nudge: &acp.NudgeConfigOverrides{
			GrowthFloor:    &growth,
			GrowthCap:      &growth,
			MinGrowthFloor: &minGrowthFloor,
			MinGrowthRatio: &minGrowthRatio,
		},
		Compress:               &acp.CompressValidationConfigOverrides{MinCompressRange: &minRange},
		PreserveRecentMessages: &preserveMessages,
		PreserveRecentTokens:   &preserveTokens,
	})
	return options
}

func relayNudgeBody(protocol acp.RelayProtocol, big string) string {
	messages := []map[string]any{
		{"role": "user", "content": big},
		{"role": "assistant", "content": "ack"},
		{"role": "user", "content": "latest question"},
	}
	payload := map[string]any{"model": "nudge-model"}
	switch protocol {
	case acp.RelayProtocolAnthropic, acp.RelayProtocolOpenAI:
		payload["messages"] = messages
	case acp.RelayProtocolResponses:
		payload["input"] = []any{
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": big}}},
			map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "ack"}}},
			map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "latest question"}}},
		}
	case acp.RelayProtocolGoogle:
		payload["contents"] = []any{
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": big}}},
			map[string]any{"role": "model", "parts": []any{map[string]any{"text": "ack"}}},
			map[string]any{"role": "user", "parts": []any{map[string]any{"text": "latest question"}}},
		}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

// TestTransformRelayBodyExposesRenderedNudgeText pins the active-mode seam: the
// adapter renders the kernel's nudge decision for every supported protocol but
// never injects it itself (the host owns the latest-user injection). The
// anthropic lane note proves the protocol mapping reaches RenderNudgeText.
func TestTransformRelayBodyExposesRenderedNudgeText(t *testing.T) {
	big := strings.Repeat("context detail ", 160) // ~600 tokens
	options := relayNudgeOptions()
	protocols := []acp.RelayProtocol{
		acp.RelayProtocolAnthropic,
		acp.RelayProtocolOpenAI,
		acp.RelayProtocolResponses,
		acp.RelayProtocolGoogle,
	}
	for _, protocol := range protocols {
		protocol := protocol
		t.Run(string(protocol), func(t *testing.T) {
			body := mustParseBody(t, relayNudgeBody(protocol, big))
			before := acp.StringifyWireJSON(body)
			result, err := acp.TransformRelayBody(context.Background(), protocol, body, nil, options)
			if err != nil {
				t.Fatalf("TransformRelayBody: %v", err)
			}
			if !result.Metadata.Nudge {
				t.Fatalf("nudge decision did not ShouldInject: reason %q", result.Metadata.NudgeReason)
			}
			if result.Metadata.NudgeText == "" {
				t.Fatal("ShouldInject returned an empty NudgeText")
			}
			if result.Metadata.NudgeVoice == "" {
				t.Fatal("ShouldInject returned an empty NudgeVoice")
			}
			if got := acp.StringifyWireJSON(body); got != before {
				t.Fatal("the adapter mutated the caller's body")
			}
			// The adapter must expose the text, not fold it into the body.
			if strings.Contains(result.BodyJSON(), "efficiency nudge") {
				t.Fatal("adapter injected the nudge into the body; injection belongs to the host")
			}
			anthropicLane := "Never emit `<analysis>` or `<summary>` tags"
			if protocol == acp.RelayProtocolAnthropic {
				if !strings.Contains(result.Metadata.NudgeText, anthropicLane) {
					t.Fatalf("anthropic nudge is missing the lane note: %.200s", result.Metadata.NudgeText)
				}
			} else if strings.Contains(result.Metadata.NudgeText, anthropicLane) {
				t.Fatalf("%s nudge leaked the anthropic lane note", protocol)
			}
		})
	}
}
