package acp

// Ports the preflight-reachable subset of src/external-summary-surface.ts:
// EXTERNAL_SUMMARY_NOTE and messageTimestampSections (the #4313 timestamped
// prompt variants). The rest of that module is proxy UI/settings surface
// (external-summary mode notes, auto-fold gating/backoff, tool-surface
// rewriting) consumed by server/panel code that is not part of this slice, so
// it is deliberately omitted (documented in doc.go).

import (
	"os"
	"strings"
)

// ExternalSummaryNote is EXTERNAL_SUMMARY_NOTE verbatim.
const ExternalSummaryNote = "\n\n[External summary mode: the conversation model selects consumed ranges; the configured independent summary service generates the authoritative summary. Pass ONE 'content' string JSON-encoding an array of {startId, endId, topic?} objects (the string parameter accepts a JSON-encoded array; do not send a raw JSON array argument). summary is optional and, if supplied, only a non-authoritative hint, not the committed summary. Selected source text and read-only context are sent to the configured service using its separate credentials. All candidates failing leaves originals unchanged. This mode overrides instructions above requiring you to write the final summary.]"

// ResolveMessageTimestamps is the Go seam for config.ts resolveMessageTimestamps
// (the proxy reads the resolved compress config; this slice reads the same env
// knob and treats an absent config as the upstream default, i.e. ON unless
// explicitly disabled). BILI_MESSAGE_TIMESTAMPS: absent => true, "0" => false,
// anything else => true, exactly as upstream.
func ResolveMessageTimestamps() bool {
	raw, ok := os.LookupEnv("BILI_MESSAGE_TIMESTAMPS")
	if !ok {
		return true
	}
	return raw != "0"
}

// MessageTimestampSections mirrors messageTimestampSections(sections, kind).
// When the flag is off the input is returned unchanged (upstream returns it by
// reference); when on, a copy fills exactly the gaps the pre-feature defaults
// carried: the function-builder acpTags slot when unclaimed, and the lean-pack
// howToCompress block by identity match.
func MessageTimestampSections(sections CompressPromptSections, kind string) CompressPromptSections {
	if !ResolveMessageTimestamps() {
		return sections
	}
	out := CompressPromptSections{}
	for key, value := range sections {
		out[key] = value
	}
	if kind == "" || kind == "function" {
		if _, present := out["acpTags"]; !present {
			out["acpTags"] = SectionOverride{Present: true, Text: FunctionACPTagsTimestamped}
		}
	}
	if override, present := out["howToCompress"]; present && !override.Null && override.Text == LeanHowToCompress {
		override.Text = LeanHowToCompressTimestamped
		out["howToCompress"] = override
	}
	return out
}

// resolveMessageTimestampsFromEnv is exposed for hosts that resolve the knob
// once and pass it through tests (kept unexported: the seam is
// ResolveMessageTimestamps).
func resolveMessageTimestampsFromEnv(env map[string]string) bool {
	raw := ""
	if env != nil {
		raw = env["BILI_MESSAGE_TIMESTAMPS"]
	}
	return strings.TrimSpace(raw) == "1" || strings.TrimSpace(raw) == "true"
}
