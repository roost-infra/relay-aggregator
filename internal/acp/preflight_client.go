package acp

// Ports the summary-client half of src/preflight.ts: summarizeRange,
// requestSummaryBody (attempts/verdicts/backoff/learning), requestSummary
// (payload + response-shape detection + empty diagnosis), header shaping and
// the model-family learn flags. Egress goes through PreflightDeps.HTTP.

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// summaryStripHeaders mirrors SUMMARY_STRIP_HEADERS.
var summaryStripHeaders = map[string]struct{}{"x-openai-internal-codex-responses-lite": {}}

var streamRequiredRe = regexp.MustCompile(`(?i)\bstream\b[^\n]{0,60}\btrue\b`)
var maxOutputTokensRejectedRe = regexp.MustCompile(`(?i)\bmax_output_tokens\b`)
var sseDataLineRe = regexp.MustCompile(`(?:^|\n)data:`)

// summaryTransientCodes mirrors TRANSIENT_SUMMARY_CODES.
var summaryTransientCodes = map[string]struct{}{
	"ECONNRESET": {}, "ECONNREFUSED": {}, "EPIPE": {}, "EAI_AGAIN": {},
	"ENETUNREACH": {}, "EHOSTUNREACH": {}, "UND_ERR_SOCKET": {}, "ENOTFOUND": {},
	"UND_ERR_CONNECT_TIMEOUT": {}, "ECONNABORTED": {},
}

// summaryDiagnosticCodes mirrors SUMMARY_DIAGNOSTIC_CODES (transient set +
// timeouts/gzip + the TLS trust set).
var summaryDiagnosticCodes = func() map[string]struct{} {
	codes := map[string]struct{}{
		"ETIMEDOUT": {}, "UND_ERR_ABORTED": {}, "UND_ERR_HEADERS_TIMEOUT": {},
		"UND_ERR_BODY_TIMEOUT": {}, "Z_DATA_ERROR": {}, "Z_BUF_ERROR": {}, "Z_MEM_ERROR": {},
	}
	for code := range summaryTransientCodes {
		codes[code] = struct{}{}
	}
	for code := range TLSTrustCodes {
		codes[code] = struct{}{}
	}
	return codes
}()

// SummaryTransportError mirrors SummaryTransportError.
type SummaryTransportError struct {
	Message   string
	Retryable bool
	Aborted   bool
	Code      string
}

// Error mirrors the upstream message.
func (e *SummaryTransportError) Error() string { return e.Message }

func newSummaryTransportError(stage string, err error, attempts int) *SummaryTransportError {
	code := ""
	aborted := false
	cause := err
	for depth := 0; depth < 6 && cause != nil; depth++ {
		var transport *TransportError
		if errors.As(cause, &transport) {
			if transport.Name == "AbortError" || transport.Name == "TimeoutError" {
				aborted = true
			}
			if code == "" && transport.Code != "" {
				if _, ok := summaryDiagnosticCodes[transport.Code]; ok {
					code = transport.Code
				}
			}
			cause = transport.Cause
			continue
		}
		if errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) {
			aborted = true
		}
		break
	}
	name := "Error"
	var transport *TransportError
	if errors.As(err, &transport) {
		switch transport.Name {
		case "Error", "TypeError", "AbortError", "TimeoutError":
			name = transport.Name
		}
	}
	suffix := "s"
	if attempts == 1 {
		suffix = ""
	}
	codeNote := ""
	if code != "" {
		codeNote = ", code=" + code
	}
	retryable := false
	if !aborted && code != "" {
		if _, ok := summaryTransientCodes[code]; ok {
			retryable = true
		}
	}
	return &SummaryTransportError{
		Message:   fmt.Sprintf("summary %s failed (%s%s; %d attempt%s)", stage, name, codeNote, attempts, suffix),
		Retryable: retryable, Aborted: aborted, Code: code,
	}
}

// errPreflightAborted is the internal abort sentinel (upstream's
// AbortSignal.throwIfAborted).
var errPreflightAborted = errors.New("preflight aborted")

func summaryHeaders(deps *PreflightDeps) map[string]string {
	headers := map[string]string{}
	for key, value := range deps.Headers {
		if _, strip := summaryStripHeaders[strings.ToLower(key)]; strip {
			continue
		}
		headers[key] = value
	}
	return headers
}

func noMaxOutputTokensKey(deps *PreflightDeps) string {
	return deps.URL + "\x00" + deps.Model
}

func hasLearnedNoMaxOutputTokens(deps *PreflightDeps) bool {
	if deps.Session.Metadata == nil {
		return false
	}
	learned, ok := deps.Session.Metadata["preflightNoMaxOutputTokens"].(map[string]any)
	if !ok {
		return false
	}
	return learned[noMaxOutputTokensKey(deps)] == true
}

func rememberNoMaxOutputTokens(deps *PreflightDeps) {
	if deps.Session.Metadata == nil {
		deps.Session.Metadata = map[string]any{}
	}
	learned, ok := deps.Session.Metadata["preflightNoMaxOutputTokens"].(map[string]any)
	if !ok {
		learned = map[string]any{}
	}
	learned[noMaxOutputTokensKey(deps)] = true
	deps.Session.Metadata["preflightNoMaxOutputTokens"] = learned
	deps.Session.Dirty = true
}

func summaryLengthBudgetClauseValue(budget *int) string {
	return SummaryLengthBudgetClause(budget, minSummaryChars)
}

// summarizeRange mirrors summarizeRange.
func summarizeRange(deps *PreflightDeps, content string, startRef string, endRef string, lengthBudget *int, systemOverride *string) (SummaryOutcome, error) {
	system := ""
	if systemOverride != nil {
		system = *systemOverride
	} else {
		sections := CompressPromptSections(nil)
		if deps.Surface != nil {
			sections = deps.Surface.PromptSections
		}
		system = BuildCompressSystemPrompt(&deps.Prompts, MessageTimestampSections(sections, "function")) +
			"\n\nTASK: The conversation segment below (messages " + startRef + "–" + endRef + ") must be compressed because the session context exceeds the current model's window. Write a tier-1 compression summary of the segment following every rule above. Output ONLY the summary text — no preamble, no closing remarks, no tool calls." +
			summaryLengthBudgetClauseValue(lengthBudget)
	}
	if deps.ExternalSummary != nil {
		minChars := minSummaryChars
		maxChars := configMaxSummaryLength(deps.Config)
		batch := deps.ExternalSummary.Summarize(deps.Signal, []SummaryWork{{
			Instructions: system, Content: content,
			MinSummaryChars: &minChars, MaxSummaryChars: &maxChars,
		}})
		deps.log("info", fmt.Sprintf("[external-summary] completed (preflight) 1/1 range(s); %s", DescribeExternalSummaryFailure(batch)))
		if len(batch.Results) > 0 {
			result := batch.Results[0]
			if result.Status == "success" {
				return SummaryOutcome{Summary: result.Summary, External: true}, nil
			}
		}
		return SummaryOutcome{Unusable: DescribeExternalSummaryFailure(batch), Transient: false}, nil
	}
	stream := !deps.StreamSummaryOff && (sessionMetadataTrue(deps.Session, "preflightStreamSummary") || deps.ForceStreamSummary)
	includeMaxOutputTokens := !(deps.Protocol == ProtocolResponses && hasLearnedNoMaxOutputTokens(deps))
	for {
		outcome, err := requestSummary(deps, system, content, stream, includeMaxOutputTokens)
		if err == nil {
			return outcome, nil
		}
		var httpError *UpstreamHTTPError
		if !errors.As(err, &httpError) {
			return SummaryOutcome{}, err
		}
		if (httpError.Status == 524 || httpError.Status == 504) && !stream && !deps.StreamSummaryOff {
			if deps.Session.Metadata == nil {
				deps.Session.Metadata = map[string]any{}
			}
			deps.Session.Metadata["preflightStreamSummary"] = true
			stream = true
			deps.log("info", fmt.Sprintf("[preflight] non-streaming summary timed out at the gateway (HTTP %d); retrying with SSE (learned for this session, #2155)", httpError.Status))
			continue
		}
		if httpError.Status == 400 {
			adapted := false
			paramRejected := deps.Protocol == ProtocolResponses && includeMaxOutputTokens && maxOutputTokensRejectedRe.MatchString(httpError.Body)
			if !stream && !deps.StreamSummaryOff && deps.Protocol != ProtocolGoogle && !paramRejected {
				if deps.Session.Metadata == nil {
					deps.Session.Metadata = map[string]any{}
				}
				deps.Session.Metadata["preflightStreamSummary"] = true
				stream = true
				adapted = true
				if streamRequiredRe.MatchString(httpError.Body) {
					deps.log("info", "[preflight] upstream requires stream for summaries; retrying with SSE (learned for this session)")
				} else {
					deps.log("info", "[preflight] non-streaming summary rejected with HTTP 400; probing once with SSE — upstream likely requires streaming (learned for this session, #2494)")
				}
			}
			if paramRejected {
				rememberNoMaxOutputTokens(deps)
				includeMaxOutputTokens = false
				adapted = true
				deps.log("info", fmt.Sprintf("[preflight] upstream rejects max_output_tokens for summaries (model=%s); retrying without it (learned for this session+upstream+model)", deps.Model))
			}
			if adapted {
				continue
			}
		}
		return SummaryOutcome{}, err
	}
}

func sessionMetadataTrue(session *PreflightSession, key string) bool {
	if session == nil || session.Metadata == nil {
		return false
	}
	flag, ok := session.Metadata[key].(bool)
	return ok && flag
}

// requestSummaryBody mirrors requestSummaryBody: bounded attempts with the
// body-shape learn retries (524/504 non-stream and HTTP 400 adaptations happen
// in summarizeRange; this loop owns the transient replay budget).
func requestSummaryBody(deps *PreflightDeps, body string, stream bool) (string, error) {
	safeUpstreamLabel := func(raw string) string {
		parsed, ok := parseURL(raw)
		if !ok {
			return "upstream"
		}
		host := parsed.Hostname()
		if parsed.Port() != "" {
			host += ":" + parsed.Port()
		}
		return parsed.Scheme + "://" + host + parsed.Path
	}
	maxAttempts := deps.maxAttempts()
	for attempt := 1; ; attempt++ {
		if deps.aborted() {
			return "", errPreflightAborted
		}
		stage := "request"
		var retryDetail string
		sentAt := deps.nowMS()
		deps.log("info", fmt.Sprintf("[preflight] summary attempt %d/%d sent (%db, stream=%t) → %s",
			attempt, maxAttempts, utf16Units(body), stream, safeUpstreamLabel(deps.URL)))
		outHeaders := map[string]string{"content-type": "application/json"}
		for key, value := range summaryHeaders(deps) {
			outHeaders[key] = value
		}
		if deps.Resign != nil {
			deps.Resign(outHeaders, body)
		}
		proxyURL := ""
		if deps.ProxyURL != nil {
			proxyURL = *deps.ProxyURL
		}
		response, dispatchErr := deps.httpDoer().Do(deps.ctx(), &HTTPRequest{
			Method: "POST", URL: deps.URL, Headers: outHeaders, Body: body, ProxyURL: proxyURL,
		})
		var failure error
		if dispatchErr != nil {
			if deps.aborted() {
				return "", errPreflightAborted
			}
			failure = newSummaryTransportError(stage, dispatchErr, attempt)
		} else {
			stage = "response body"
			deps.log("info", fmt.Sprintf("[preflight] summary attempt %d headers received (%d) after %dms", attempt, response.Status, deps.nowMS()-sentAt))
			text := response.Body
			if deps.aborted() {
				return "", errPreflightAborted
			}
			if response.Status >= 200 && response.Status < 300 {
				return text, nil
			}
			failure = &UpstreamHTTPError{Status: response.Status, Body: text, Attempts: attempt}
		}
		var httpError *UpstreamHTTPError
		isHTTP := errors.As(failure, &httpError)
		// #2155 D3: a gateway timeout on a NON-STREAMING summary must not burn
		// the replay budget; surface it so summarizeRange learns SSE.
		if isHTTP && !stream && !deps.StreamSummaryOff && (httpError.Status == 524 || httpError.Status == 504) {
			return "", failure
		}
		shapeRejection := isHTTP && IsCredentialShapeRejection(httpError.Status, httpError.Body)
		if shapeRejection {
			deps.log("warn", `[preflight] summary rejected with HTTP 429 rate_limit_error "Error" — suspected credential-shape rejection rather than a rate limit (upstream requires a request attribute missing from this summary call, e.g. the client's billing-attribution system block; #2189); not retrying`)
		}
		retryable := false
		if shapeRejection {
			retryable = false
		} else if isHTTP {
			retryable = IsTransientUpstreamError(httpError.Status, httpError.Body)
		} else {
			var transport *SummaryTransportError
			if errors.As(failure, &transport) {
				retryable = transport.Retryable
			}
		}
		failureMessage := failure.Error()
		retryDetail = failureMessage
		if isHTTP {
			failureMessage = "upstream error " + fmt.Sprint(httpError.Status)
			retryDetail = fmt.Sprintf("HTTP %d", httpError.Status)
		}
		if !retryable || attempt >= maxAttempts {
			if isHTTP && httpError.Status >= 400 && httpError.Status < 500 && deps.DumpSummaryRejection != nil {
				deps.DumpSummaryRejection(httpError.Status, deps.Session.ID, body, httpError.Body)
			}
			deps.log("error", fmt.Sprintf("[preflight] summary failed permanently after %d attempt%s (%dms): %s",
				attempt, pluralS(attempt), deps.nowMS()-sentAt, failureMessage))
			return "", failure
		}
		delay := deps.backoffMS(attempt)
		deps.log("warn", fmt.Sprintf("[preflight] summary attempt %d got %s; retrying in %dms%s", attempt, retryDetail, delay, LastCompressSuffix(deps.Session.LastCompress)))
		deps.sleep(delay)
	}
}

func pluralS(count int) string {
	if count == 1 {
		return ""
	}
	return "s"
}

// requestSummaryBySse parses the body shape and extracts the summary; it is the
// shared tail of requestSummary.
func requestSummaryBySse(deps *PreflightDeps, text string, stream bool) SummaryOutcome {
	jsonValue, parsed := decodeJSONAny(text)
	sseBody := sseDataLineRe.MatchString(text)
	var summary string
	if _, isObject := asAnyObject(jsonValue); parsed && isObject {
		summary = ExtractSummaryText(deps.Protocol, jsonValue)
	} else if stream || sseBody {
		summary = ExtractSummaryFromSse(deps.Protocol, text)
	}
	summary = strings.TrimSpace(summary)
	if !parsed && !stream && !sseBody {
		deps.log("warn", "[preflight] summary response was not JSON: "+utf16Slice(text, 0, 200))
	}
	if utf16Units(summary) < minSummaryChars {
		diagnosis := DiagnoseEmptySummary(text, jsonValue)
		var jsonForCheck any
		if parsed {
			jsonForCheck = jsonValue
		}
		deterministic := IsDeterministicEmptyCompletion(deps.Protocol, jsonForCheck)
		suffix := ""
		if deterministic {
			suffix = " [deterministic empty completion: normal stop with zero text — retrying the identical payload cannot succeed]"
		}
		deps.log("warn", fmt.Sprintf("[preflight] summary too short (%d chars): %s%s", utf16Units(summary), diagnosis, suffix))
		if deterministic {
			return SummaryOutcome{Unusable: diagnosis, Transient: false, Deterministic: true}
		}
		return SummaryOutcome{Unusable: diagnosis, Transient: !EmptySummaryIsSizeDriven(diagnosis)}
	}
	return SummaryOutcome{Summary: summary}
}

// requestSummary mirrors requestSummary (model path).
func requestSummary(deps *PreflightDeps, system string, content string, stream bool, includeMaxOutputTokens bool) (SummaryOutcome, error) {
	host := safeHost(deps.URL)
	limit := deps.Config.ModelContextLimit
	payload := SummaryPayload(deps.Protocol, deps.Model, system, content, stream, includeMaxOutputTokens, host, &limit, deps.BillingBlock, IsCodexClient(deps.Headers))
	text, err := requestSummaryBody(deps, StringifyWireJSON(payload), stream)
	if err != nil {
		return SummaryOutcome{}, err
	}
	return requestSummaryBySse(deps, text, stream), nil
}

// --- deterministic probe state (#2832) ------------------------------------

// DeterministicProbeState mirrors DeterministicProbeState.
type DeterministicProbeState struct {
	Key     string `json:"key"`
	Strikes int    `json:"strikes"`
	Dead    bool   `json:"dead"`
}

const deterministicProbeMetadataKey = "deterministicEmptyProbe"

// ReadDeterministicProbeState mirrors readDeterministicProbeState.
func ReadDeterministicProbeState(metadata map[string]any) *DeterministicProbeState {
	if metadata == nil {
		return nil
	}
	raw, ok := metadata[deterministicProbeMetadataKey]
	if !ok {
		return nil
	}
	switch typed := raw.(type) {
	case *DeterministicProbeState:
		return typed
	case DeterministicProbeState:
		copy := typed
		return &copy
	case map[string]any:
		key, keyOK := typed["key"].(string)
		strikes, strikesOK := jsonInteger(typed["strikes"])
		dead, deadOK := typed["dead"].(bool)
		if !keyOK || !strikesOK || !deadOK {
			return nil
		}
		return &DeterministicProbeState{Key: key, Strikes: strikes, Dead: dead}
	}
	return nil
}
