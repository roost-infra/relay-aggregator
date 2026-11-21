package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"

	"github.com/JingxuanC/relay-aggregator/internal/pricing"
)

// prepareUpstreamBody injects stream_options.include_usage=true when the
// downstream client is streaming and did not set it. Every other field of the
// request body is preserved. An explicit client value (including false) is
// never overwritten: the relay only supplies the default the client omitted.
func prepareUpstreamBody(raw []byte, req *chatCompletionRequest, enforceIncludeUsage bool) ([]byte, *apiError) {
	if req == nil || !req.Stream || !enforceIncludeUsage {
		return raw, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, &apiError{status: http.StatusBadRequest, code: CodeInvalidRequest, message: "request body is not valid JSON"}
	}

	const key = "stream_options"
	options, ok := fields[key]
	if !ok || len(bytes.TrimSpace(options)) == 0 || bytes.Equal(bytes.TrimSpace(options), []byte("null")) {
		fields[key] = json.RawMessage(`{"include_usage":true}`)
	} else {
		var optionFields map[string]json.RawMessage
		if err := json.Unmarshal(options, &optionFields); err != nil {
			// A non-object stream_options is the upstream's contract error;
			// do not silently rewrite what the client sent.
			return raw, nil
		}
		if _, exists := optionFields["include_usage"]; exists {
			return raw, nil
		}
		optionFields["include_usage"] = json.RawMessage("true")
		encodedOptions, err := json.Marshal(optionFields)
		if err != nil {
			return nil, &apiError{status: http.StatusInternalServerError, code: CodeInternalError, message: "cannot encode stream_options"}
		}
		fields[key] = encodedOptions
	}

	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, &apiError{status: http.StatusInternalServerError, code: CodeInternalError, message: "cannot encode request body"}
	}
	return encoded, nil
}

// sseWriter forwards SSE frames downstream. Headers are written lazily on the
// first forwarded line so an upstream failure before any byte still uses the
// normal JSON error envelope.
type sseWriter struct {
	w         http.ResponseWriter
	flusher   http.Flusher
	wroteHead bool
	wroteBody bool
	// capture, when non-nil, accumulates bounded assistant text for the
	// asynchronous memory write. It never changes the forwarded bytes.
	capture *streamTextCapture
	// tagFilter strips echoed <acp> render tags from model prose when the ACP
	// lane rendered tags into this session's history.
	tagFilter *acpTagEchoFilter
}

func newSSEWriter(w http.ResponseWriter) *sseWriter {
	flusher, _ := w.(http.Flusher)
	return &sseWriter{w: w, flusher: flusher}
}

// started reports whether the SSE response headers have been sent. After this
// point the gateway can no longer replace the body with a JSON error envelope.
func (s *sseWriter) started() bool { return s.wroteHead }

// wroteBytes reports whether at least one body byte was written.
func (s *sseWriter) wroteBytes() bool { return s.wroteBody }

// write forwards one SSE data line followed by a blank line and flushes it.
// It is the OpenAI chat framing: the upstream data line carries no line
// separators, so the relay adds the event terminator.
func (s *sseWriter) write(line []byte) error {
	return s.writeFrame(line, true)
}

// writeRaw forwards one upstream line with only its newline and flushes it.
// Native Anthropic/Responses passthrough uses it for every line, including
// event:, comments and blank separators, so the client sees the exact upstream
// event bytes.
func (s *sseWriter) writeRaw(line []byte) error {
	return s.writeFrame(line, false)
}

func (s *sseWriter) writeFrame(line []byte, blankLine bool) error {
	if s.tagFilter != nil {
		line = s.tagFilter.line(line)
		if len(line) == 0 {
			return nil
		}
	}
	if s.capture != nil {
		s.capture.add(line)
	}
	if !s.wroteHead {
		header := s.w.Header()
		header.Set("Content-Type", "text/event-stream")
		header.Set("Cache-Control", "no-cache")
		header.Set("X-Accel-Buffering", "no")
		s.w.WriteHeader(http.StatusOK)
		s.wroteHead = true
	}
	extra := 1
	if blankLine {
		extra = 2
	}
	frame := make([]byte, 0, len(line)+extra)
	frame = append(frame, line...)
	for i := 0; i < extra; i++ {
		frame = append(frame, '\n')
	}
	n, err := s.w.Write(frame)
	if n > 0 {
		s.wroteBody = true
	}
	if err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

// approximatedStreamUsage is the settlement fallback when the upstream stream
// never carried a usage chunk. The prompt side reuses the reservation
// estimator; the completion side uses the documented len(content)/4 heuristic.
// It is an approximation, not a measurement: the platform contract has no
// usage_status field on SettlePlan, so the settlement is still submitted as a
// normal settle with usage_status "known" by the outbox worker.
func approximatedStreamUsage(promptEstimate, completionChars int64) pricing.Usage {
	if promptEstimate < 0 {
		promptEstimate = 0
	}
	if completionChars < 0 {
		completionChars = 0
	}
	return pricing.Usage{Input: promptEstimate, Output: completionChars / 4}
}
