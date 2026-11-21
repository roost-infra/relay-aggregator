package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
)

// Model-decided nudge timing (billion-context #2228): when the statistical
// gate arms a tier-1 nudge, the relay asks the model one short side-channel
// question over the session's already-cached conversation instead of injecting
// advisory text blindly. This file is the pure logic ported from
// src/nudge-decide.ts: question/directive wording, strict answer parsing,
// live-range validation and per-protocol answer extraction. The wire call
// itself lives in internal/gateway because it reuses the main request's
// selected upstream.

// Decision-side defaults. The reference uses a 200-token output budget; the
// relay defaults to a smaller one because the answer is a single JSON line.
const (
	// DefaultDecisionMaxTokens is the default output budget of the decision
	// call (nudge_decision.max_tokens).
	DefaultDecisionMaxTokens = 64
	// DefaultDecisionMaxAttempts is the default number of decision attempts
	// before the configured fallback policy applies (nudge_decision.max_attempts).
	DefaultDecisionMaxAttempts = 1
	// SpansShown caps the compressible-span list included in the question
	// (SPANS_SHOWN in nudge-decide.ts).
	SpansShown = 8
	// TopicMaxChars caps the model-supplied topic label (TOPIC_MAX_CHARS).
	TopicMaxChars = 80
)

// Decision fallback policies. "none" is the safe default: a failed or
// unparseable decision simply skips compression for this turn. "advisory"
// injects the legacy advisory nudge instead, which mirrors the reference's
// failure ladder without its consecutive-failure counter (intentionally
// simplified).
const (
	DecisionFallbackNone     = "none"
	DecisionFallbackAdvisory = "advisory"
)

var (
	// decisionRangeRE is RANGE_RE in nudge-decide.ts: a clean span proposal.
	decisionRangeRE = regexp.MustCompile(`^m(\d{4,})-m(\d{4,})$`)
	// decisionFenceRE tolerates one optional ```json fence around the answer.
	decisionFenceRE = regexp.MustCompile("(?is)^```(?:json)?\\s*(.*?)\\s*```\\s*$")
)

// Decision is the parsed model answer. The zero value means "no compression";
// callers must distinguish a parsed "no" from a parse failure by the error
// returned from ParseDecision, never by this value alone.
type Decision struct {
	Compress bool
	// Range is the optional span proposal, in mNNNNN-mNNNNN form.
	Range string
	// Topic is the optional short topic label, trimmed and capped at
	// TopicMaxChars runes.
	Topic string
}

// formatK renders a token count the way nudge-decide.ts does: thousands with
// one decimal, everything else verbatim.
func formatK(n int64) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fK", float64(n)/1000)
	}
	return fmt.Sprintf("%d", n)
}

// rangePercents derives the tool/text percentage split shown in the decision
// prompt. core.RangeStat carries the tool message ratio; the reference's
// toolPct is the rounded percentage of tool messages and textPct is its
// complement.
func rangePercents(r RangeStat) (toolPct, textPct int) {
	toolPct = int(math.Round(r.ToolRatio * 100))
	if toolPct < 0 {
		toolPct = 0
	}
	if toolPct > 100 {
		toolPct = 100
	}
	return toolPct, 100 - toolPct
}

// ViableRangeMinTokens is the kernel's minimum recommended range size
// (kernel/src/viable.ts VIABLE_RANGE_MIN_TOKENS). Smaller fragments cannot be
// summarized meaningfully and make a batched compress call fail atomically.
const ViableRangeMinTokens = 200

// ViableRanges filters fragmented leftovers out of the advertised/decision
// range list, matching the reference call sites (prepare-*.ts viableRanges).
func ViableRanges(ranges []RangeStat) []RangeStat {
	if len(ranges) == 0 {
		return nil
	}
	out := make([]RangeStat, 0, len(ranges))
	for _, r := range ranges {
		if r.Tokens >= ViableRangeMinTokens {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		// Synthetic/degenerate inputs (all below the floor) keep their list;
		// production ranges are large enough that this is not the common path.
		return ranges
	}
	return out
}

// DecisionPrompt builds the neutral side-channel question. The wording is
// host-owned (the kernel owns the advisory nudge text) and deliberately
// non-imperative: the model gets a real veto instead of an instruction with a
// checklist. It asks only for the JSON answer and never asks the model to
// continue its task.
func DecisionPrompt(ranges []RangeStat) string {
	shown := ranges
	if len(shown) > SpansShown {
		shown = shown[:SpansShown]
	}
	spans := make([]string, 0, len(shown))
	for _, r := range shown {
		toolPct, textPct := rangePercents(r)
		spans = append(spans, fmt.Sprintf("  %s\u2013%s  %d msgs  %s [tool %d%% | text %d%%]",
			r.StartRef, r.EndRef, r.Messages, formatK(r.Tokens), toolPct, textPct))
	}
	lines := []string{
		"[bili-compress-decision] Side-channel question \u2014 answer ONLY this. Do not continue your task, do not call any tools.",
		"Given the conversation above exactly as it stands now, is compressing older consumed context NOW net-beneficial for the current task?",
		"Reply with ONLY one line of JSON, nothing else:",
		`{"compress": false}`,
		`or {"compress": true, "range": "mNNNNN-mNNNNN", "topic": "<short topic>"}`,
		"Rules: compress=true only if the task has clearly moved past the targeted content AND reclaiming it is worth more than keeping it verbatim. Prefer a span from the list below when one fits; otherwise cite any older span you can see in the ACP tags above. Do NOT perform the compression now \u2014 only answer.",
	}
	if len(spans) > 0 {
		lines = append(lines, "Compressible spans (oldest first):")
		lines = append(lines, spans...)
	} else {
		lines = append(lines, "No pre-detected compressible spans \u2014 judge from the ACP tags above.")
	}
	return strings.Join(lines, "\n")
}

// DirectiveMarker is the stable opening marker of the directive turn
// (buildDirectiveText in nudge-decide.ts). The main-body assertion in
// engine.ApplyDirective keys on this exact string, so the emitter and the
// verifier share one source instead of drifting apart.
const DirectiveMarker = "[bili-compress-directive]"

// DirectiveText is the instruction injected into the MAIN request when the
// model says yes. It replaces the advisory text at the same injection point.
// The program has already finalized the span, so the model is told exactly
// which span to compress and never hand-picks endpoints at execution time.
func DirectiveText(startRef, endRef, topic string) string {
	target := fmt.Sprintf("Target span: %s\u2013%s", startRef, endRef)
	if topic != "" {
		target += fmt.Sprintf(" (topic: %q)", topic)
	}
	target += ". Call your compress tool on exactly this span in this turn and write the summary per the compression rules. Do not widen or narrow the span unless it contains protected content \u2014 then trim to the unprotected part."
	return strings.Join([]string{
		DirectiveMarker + " Compress NOW \u2014 this is a directive issued from your own decision above, not a suggestion.",
		target,
	}, "\n")
}

// ParseDecision strictly parses the model's answer. The entire trimmed
// response must be a single JSON object; an optional ```json fence is
// tolerated, but prose around the JSON fails. Structural failures are parse
// errors (the caller may retry or fall back): an absent range degrades to a
// yes without a range (the program then picks the largest live span), while a
// malformed range fails outright.
func ParseDecision(raw string) (Decision, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return Decision{}, errors.New("empty response")
	}
	if fence := decisionFenceRE.FindStringSubmatch(s); fence != nil {
		s = strings.TrimSpace(fence[1])
	}
	if !strings.HasPrefix(s, "{") || !strings.HasSuffix(s, "}") {
		return Decision{}, errors.New("not a bare JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &obj); err != nil {
		return Decision{}, fmt.Errorf("invalid JSON (%v)", err)
	}
	if obj == nil {
		return Decision{}, errors.New("not an object")
	}
	rawCompress, ok := obj["compress"]
	if !ok {
		return Decision{}, errors.New("compress must be boolean")
	}
	// A pointer distinguishes JSON null (nil) from false, matching the
	// reference's `typeof o.compress !== "boolean"` check.
	var compress *bool
	if err := json.Unmarshal(rawCompress, &compress); err != nil || compress == nil {
		return Decision{}, errors.New("compress must be boolean")
	}
	if !*compress {
		return Decision{Compress: false}, nil
	}
	decision := Decision{Compress: true}
	if rawRange, ok := obj["range"]; ok {
		var span *string
		if err := json.Unmarshal(rawRange, &span); err != nil || span == nil || !decisionRangeRE.MatchString(*span) {
			return Decision{}, errors.New("malformed range")
		}
		decision.Range = *span
	}
	if rawTopic, ok := obj["topic"]; ok {
		var topic *string
		if err := json.Unmarshal(rawTopic, &topic); err != nil || topic == nil {
			return Decision{}, errors.New("topic must be a string")
		}
		decision.Topic = truncateRunes(strings.TrimSpace(*topic), TopicMaxChars)
	}
	return decision, nil
}

// truncateRunes caps s at limit runes without splitting a code point.
func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= limit {
		return s
	}
	return string(runes[:limit])
}

// refNum extracts the first integer from a ref (refNum in nudge-decide.ts).
func refNum(ref string) int {
	for i := 0; i < len(ref); i++ {
		if ref[i] >= '0' && ref[i] <= '9' {
			n := 0
			for ; i < len(ref) && ref[i] >= '0' && ref[i] <= '9'; i++ {
				n = n*10 + int(ref[i]-'0')
			}
			return n
		}
	}
	return 0
}

// ResolveDecisionRange finalizes the executable span against the LIVE
// compressible view. A proposed span is honored only when it is fully contained
// in one live range, and the returned endpoints are that live range's own
// endpoints (the program finalizes boundaries; sub-span granularity is out of
// scope for v1). No proposal, an out-of-view proposal, or no containment falls
// back to the largest live range by tokens. No live range at all yields
// ok=false: the caller skips injection and never invents a target.
func ResolveDecisionRange(decision Decision, ranges []RangeStat) (startRef, endRef string, ok bool) {
	if len(ranges) == 0 {
		return "", "", false
	}
	if decision.Range != "" {
		m := decisionRangeRE.FindStringSubmatch(decision.Range)
		if m != nil {
			a := atoiDigits(m[1])
			b := atoiDigits(m[2])
			if a <= b {
				for _, r := range ranges {
					if a >= refNum(r.StartRef) && b <= refNum(r.EndRef) {
						return r.StartRef, r.EndRef, true
					}
				}
			}
		}
	}
	best := ranges[0]
	for _, r := range ranges[1:] {
		if r.Tokens > best.Tokens {
			best = r
		}
	}
	return best.StartRef, best.EndRef, true
}

// atoiDigits parses an ASCII digit run captured by decisionRangeRE.
func atoiDigits(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n
}

// ExtractDecisionText pulls the model's answer text out of a non-streaming
// completion body, protocol-agnostically. It returns "" when no text part
// exists (tool-call-only or empty response); the caller treats that as a parse
// failure.
func ExtractDecisionText(protocol Protocol, body []byte) string {
	if len(body) == 0 {
		return ""
	}
	var jsonBody map[string]any
	if err := json.Unmarshal(body, &jsonBody); err != nil || jsonBody == nil {
		return ""
	}
	var parts []string
	switch protocol {
	case ProtocolAnthropic:
		if content, ok := jsonBody["content"].([]any); ok {
			for _, block := range content {
				obj, ok := block.(map[string]any)
				if !ok {
					continue
				}
				if typ, _ := obj["type"].(string); typ == "text" {
					if text, ok := obj["text"].(string); ok {
						parts = append(parts, text)
					}
				}
			}
		}
	case ProtocolOpenAIResponses:
		if text, ok := jsonBody["output_text"].(string); ok {
			parts = append(parts, text)
		}
		if output, ok := jsonBody["output"].([]any); ok {
			for _, item := range output {
				obj, ok := item.(map[string]any)
				if !ok {
					continue
				}
				content, ok := obj["content"].([]any)
				if !ok {
					continue
				}
				for _, block := range content {
					blockObj, ok := block.(map[string]any)
					if !ok {
						continue
					}
					if typ, _ := blockObj["type"].(string); typ == "output_text" {
						if text, ok := blockObj["text"].(string); ok {
							parts = append(parts, text)
						}
					}
				}
			}
		}
	default: // OpenAI Chat Completions
		if choices, ok := jsonBody["choices"].([]any); ok && len(choices) > 0 {
			if choice, ok := choices[0].(map[string]any); ok {
				if message, ok := choice["message"].(map[string]any); ok {
					if text, ok := message["content"].(string); ok {
						parts = append(parts, text)
					}
				}
			}
		}
	}
	return strings.Join(parts, "")
}
