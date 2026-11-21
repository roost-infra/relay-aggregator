package gateway

import (
	"encoding/json"
	"testing"
)

func decodeBody(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body %q: %v", raw, err)
	}
	return body
}

func TestPrepareUpstreamBodyInjectsIncludeUsage(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"model":"m","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	req := &chatCompletionRequest{Model: "m", Stream: true}
	out, apiErr := prepareUpstreamBody(raw, req, true)
	if apiErr != nil {
		t.Fatalf("prepareUpstreamBody: %v", apiErr)
	}
	body := decodeBody(t, out)
	if body["model"] != "m" || body["stream"] != true {
		t.Fatalf("existing fields lost: %#v", body)
	}
	if _, ok := body["messages"]; !ok {
		t.Fatalf("messages lost: %#v", body)
	}
	options, ok := body["stream_options"].(map[string]any)
	if !ok {
		t.Fatalf("stream_options = %#v, want object", body["stream_options"])
	}
	if options["include_usage"] != true {
		t.Fatalf("include_usage = %v, want true", options["include_usage"])
	}
}

func TestPrepareUpstreamBodyPreservesClientOptions(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "explicit false",
			raw:  `{"model":"m","stream":true,"stream_options":{"include_usage":false}}`,
		},
		{
			name: "other option without include_usage",
			raw:  `{"model":"m","stream":true,"stream_options":{"vendor_flag":true}}`,
		},
		{
			name: "non-object stream_options",
			raw:  `{"model":"m","stream":true,"stream_options":"unexpected"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &chatCompletionRequest{Model: "m", Stream: true}
			out, apiErr := prepareUpstreamBody([]byte(tc.raw), req, true)
			if apiErr != nil {
				t.Fatalf("prepareUpstreamBody: %v", apiErr)
			}
			body := decodeBody(t, out)
			options, ok := body["stream_options"].(map[string]any)
			if !ok {
				if string(out) != tc.raw {
					t.Fatalf("non-object stream_options rewritten: %q", out)
				}
				return
			}
			if tc.name == "other option without include_usage" {
				if options["include_usage"] != true {
					t.Fatalf("include_usage = %v, want injected true", options["include_usage"])
				}
				if options["vendor_flag"] != true {
					t.Fatalf("vendor_flag lost: %#v", options)
				}
				return
			}
			if tc.name == "explicit false" {
				if options["include_usage"] != false {
					t.Fatalf("include_usage = %v, want explicit false preserved", options["include_usage"])
				}
			}
		})
	}
}

func TestPrepareUpstreamBodyLeavesNonStreamingAndDisabledUntouched(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)

	out, apiErr := prepareUpstreamBody(raw, &chatCompletionRequest{Model: "m"}, true)
	if apiErr != nil {
		t.Fatalf("prepareUpstreamBody: %v", apiErr)
	}
	if string(out) != string(raw) {
		t.Fatalf("non-stream body changed: %q", out)
	}

	streaming := []byte(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	out, apiErr = prepareUpstreamBody(streaming, &chatCompletionRequest{Model: "m", Stream: true}, false)
	if apiErr != nil {
		t.Fatalf("prepareUpstreamBody: %v", apiErr)
	}
	if string(out) != string(streaming) {
		t.Fatalf("body changed with enforcement disabled: %q", out)
	}
}

func TestPrepareUpstreamBodyReplacesNullOptions(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"model":"m","stream":true,"stream_options":null}`)
	out, apiErr := prepareUpstreamBody(raw, &chatCompletionRequest{Model: "m", Stream: true}, true)
	if apiErr != nil {
		t.Fatalf("prepareUpstreamBody: %v", apiErr)
	}
	body := decodeBody(t, out)
	options, ok := body["stream_options"].(map[string]any)
	if !ok || options["include_usage"] != true {
		t.Fatalf("stream_options = %#v, want include_usage true", body["stream_options"])
	}
}

func TestApproximatedStreamUsage(t *testing.T) {
	t.Parallel()
	if got := approximatedStreamUsage(9, 11); got.Input != 9 || got.Output != 2 {
		t.Fatalf("approximatedStreamUsage(9, 11) = %+v, want 9/2", got)
	}
	if got := approximatedStreamUsage(-1, -1); got.Input != 0 || got.Output != 0 {
		t.Fatalf("negative inputs = %+v, want zero", got)
	}
	if got := approximatedStreamUsage(0, 3); got.Output != 0 {
		t.Fatalf("3 content bytes = %d completion tokens, want 0 (integer division)", got.Output)
	}
}
