package acp

import (
	"crypto/sha256"
	"encoding/hex"
)

// This file ports kernel/src/wire/util.ts and kernel/src/wire/formats.ts.

// HashID mirrors hashId: SHA-256 of the UTF-8 bytes, lowercase hex, first 16
// chars. Message ids derived from it stay byte-identical to the TS proxy.
func HashID(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])[:16]
}

// ConversationIdentitySource mirrors the ConversationIdentity source union.
type ConversationIdentitySource string

const (
	IdentitySourceHeader             ConversationIdentitySource = "header"
	IdentitySourceBodySession        ConversationIdentitySource = "body-session"
	IdentitySourceMetadataSession    ConversationIdentitySource = "metadata-session"
	IdentitySourcePreviousResponse   ConversationIdentitySource = "previous-response"
	IdentitySourceContentFingerprint ConversationIdentitySource = "content-fingerprint"
	// IdentitySourcePromptCacheKey is the #2218/#2645 promotion of a Responses
	// body's prompt_cache_key over a content-fingerprint id.
	IdentitySourcePromptCacheKey ConversationIdentitySource = "prompt-cache-key"
	IdentitySourceGenerated      ConversationIdentitySource = "generated"
)

// ConversationIdentity mirrors ConversationIdentity in util.ts: a conversation
// key plus how it was derived. Session-key composition stays in the host.
type ConversationIdentity struct {
	Value          string
	Source         ConversationIdentitySource
	ClientProvided bool
}

// WireFormat mirrors WireFormat in formats.ts.
type WireFormat string

const (
	WireFormatAnthropic WireFormat = "anthropic"
	WireFormatOpenai    WireFormat = "openai"
	WireFormatResponses WireFormat = "responses"
	WireFormatGoogle    WireFormat = "google"
)

// WireFormats mirrors WIRE_FORMATS — every codec shipped by this port.
var WireFormats = []WireFormat{
	WireFormatAnthropic,
	WireFormatOpenai,
	WireFormatResponses,
	WireFormatGoogle,
}

// IsWireFormat mirrors isWireFormat.
func IsWireFormat(value any) bool {
	text, ok := value.(string)
	if !ok {
		return false
	}
	for _, format := range WireFormats {
		if string(format) == text {
			return true
		}
	}
	return false
}

// DetectWireFormat mirrors detectWireFormat: classify a provider request body
// by the codec that can parse it. ok is false when no codec handles the body;
// the caller must pass such payloads through untransformed.
func DetectWireFormat(payload any) (WireFormat, bool) {
	if !wireIsObject(payload) {
		return "", false
	}
	// Gemini native carries the conversation in `contents`; no other dialect
	// does, so the check is unambiguous.
	if wireIsArray(wireGet(payload, "contents")) {
		return WireFormatGoogle, true
	}
	if wireIsArray(wireGet(payload, "input")) {
		return WireFormatResponses, true
	}
	messages, ok := wireArrayItems(wireGet(payload, "messages"))
	if !ok {
		return "", false
	}
	if wireHas(payload, "system") || wireHas(payload, "anthropic_version") {
		return WireFormatAnthropic, true
	}
	for _, message := range messages {
		if !wireIsObject(message) {
			continue
		}
		if content, ok := wireArrayItems(wireGet(message, "content")); ok {
			for _, block := range content {
				if !wireIsObject(block) {
					continue
				}
				blockType, ok := wireGetString(block, "type")
				if !ok {
					continue
				}
				switch blockType {
				case "tool_use", "tool_result", "thinking":
					return WireFormatAnthropic, true
				}
				if blockType == "text" && wireHas(block, "cache_control") {
					return WireFormatAnthropic, true
				}
			}
		}
		if wireIsArray(wireGet(message, "tool_calls")) {
			return WireFormatOpenai, true
		}
		role, _ := wireGetString(message, "role")
		if role == "tool" {
			if _, ok := wireGetString(message, "tool_call_id"); ok {
				return WireFormatOpenai, true
			}
		}
		if role == "system" || role == "developer" {
			return WireFormatOpenai, true
		}
	}
	// Both chat formats share role+messages; default to openai — the safer
	// guess for OpenAI-compatible endpoints (GLM, DeepSeek, vLLM).
	return WireFormatOpenai, true
}
