package core

// Message-identity and lineage primitives used by fold-coverage reconciliation
// and snapshot render.
//
// These port billion-context's content-identity ladder verbatim:
//
//	src/fold-reconcile.ts   normalizeMessageText / canonicalJson /
//	                        canonicalTextOf / normalizedIdentity /
//	                        normalizedIdentityNoToolCallId /
//	                        positionalFingerprint / turn key helpers
//	src/affinity-simhash.ts simhashHex / hammingHex / wordBagDigest
//	kernel/src/prune.ts     baseIdOf (sub-id projections)
//	src/server/snapshot-render.ts identitySig
//
// The kernel identifies a message by the hash of its content (autoMessageKey).
// That identity is exact-match only: any re-serialization of unchanged content
// mints a new key, the fold's covered ids stop matching, and the originals
// silently re-enter the wire unfolded. The helpers below define the normalized
// (formatting-churn resistant) and positional (order-carried) comparators the
// reconciliation ladder uses to re-anchor such churn.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// baseIDSeparator matches kernel/src/prune.ts baseIdOf: everything before the
// first '#' is the original message, the rest is an alternate projection of the
// same message ("base#callId", "base#r0"). Coverage is decided per original.
const baseIDSeparator = '#'

// BaseID returns the base identity of a message key (kernel/src/prune.ts
// baseIdOf). Sub-id projections are alternate renderings of the same original,
// so every coverage comparison normalizes through this function.
func BaseID(id string) string {
	if idx := strings.IndexByte(id, baseIDSeparator); idx > 0 {
		return id[:idx]
	}
	return id
}

// NormalizeMessageText ports billion-context normalizeMessageText: NFC, CRLF
// folded to LF, horizontal whitespace collapsed to one space, spaces around
// newlines dropped, blank-line runs collapsed, ends trimmed. Formatting churn
// cannot disturb it; a real edit still does.
func NormalizeMessageText(text string) string {
	if text == "" {
		return ""
	}
	text = norm.NFC.String(text)
	// /\r\n?/g -> "\n"
	if strings.ContainsRune(text, '\r') {
		text = strings.ReplaceAll(text, "\r\n", "\n")
		text = strings.ReplaceAll(text, "\r", "\n")
	}
	// /[^\S\n]+/g -> " "
	var builder strings.Builder
	builder.Grow(len(text))
	pendingSpace := false
	for _, r := range text {
		if r == '\n' {
			builder.WriteByte('\n')
			pendingSpace = false
			continue
		}
		if unicode.IsSpace(r) {
			if !pendingSpace {
				builder.WriteByte(' ')
				pendingSpace = true
			}
			continue
		}
		pendingSpace = false
		builder.WriteRune(r)
	}
	// / *\n */g -> "\n" together with /\n{2,}/g -> "\n": drop blank lines.
	lines := strings.Split(builder.String(), "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.Trim(line, " ")
		if line == "" {
			continue
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// canonicalJSON ports billion-context canonicalJson: a recursively key-sorted,
// whitespace-free projection, so a codec switch that re-serializes tool-call
// arguments (key order, spacing) cannot move the fingerprint.
func canonicalJSON(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case string:
		encoded, err := json.Marshal(v)
		if err != nil {
			return `""`
		}
		return string(encoded)
	case bool:
		if v {
			return "true"
		}
		return "false"
	case float64, json.Number, int, int64:
		return fmt.Sprint(v)
	case []any:
		parts := make([]string, 0, len(v))
		for _, entry := range v {
			parts = append(parts, canonicalJSON(entry))
		}
		return "[" + strings.Join(parts, ",") + "]"
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sortStrings(keys)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			encodedKey, err := json.Marshal(key)
			if err != nil {
				continue
			}
			parts = append(parts, string(encodedKey)+":"+canonicalJSON(v[key]))
		}
		return "{" + strings.Join(parts, ",") + "}"
	default:
		encoded, err := json.Marshal(v)
		if err != nil {
			return `null`
		}
		return string(encoded)
	}
}

// CanonicalTextOf ports canonicalTextOf: JSON-shaped payloads (tool-call
// arguments) project through canonicalJSON; everything else through
// NormalizeMessageText. Never panics; a malformed JSON payload falls back to the
// normalized text.
func CanonicalTextOf(text string) string {
	trimmed := strings.TrimLeft(text, " \t\n\r\f\v")
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return NormalizeMessageText(text)
	}
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return NormalizeMessageText(text)
	}
	return canonicalJSON(value)
}

// identityDigest is the shared sha256[:16] formatting of every identity hash.
func identityDigest(parts ...string) string {
	hash := sha256.New()
	for i, part := range parts {
		if i > 0 {
			_, _ = hash.Write([]byte{0})
		}
		_, _ = hash.Write([]byte(part))
	}
	return hex.EncodeToString(hash.Sum(nil)[:16])
}

// NormalizedIdentity ports normalizedIdentity: role + content type + tool name
// + tool call id + normalized text.
func NormalizedIdentity(m Message) string {
	return identityDigest(m.Role, m.ContentType, m.ToolName, m.ToolCallID, NormalizeMessageText(m.Text))
}

// NormalizedIdentityNoToolCallID ports normalizedIdentityNoToolCallId: the same
// tuple without the tool call id, so a message pairs with an inbound twin whose
// only difference is a rewritten authoritative tool-call id.
func NormalizedIdentityNoToolCallID(m Message) string {
	return identityDigest(m.Role, m.ContentType, m.ToolName, NormalizeMessageText(m.Text))
}

// identityWithText ports identityWithText: the identity of m as if its text were
// the supplied replacement.
func identityWithText(m Message, text string) string {
	return identityDigest(m.Role, m.ContentType, m.ToolName, m.ToolCallID, NormalizeMessageText(text))
}

// positionalFingerprint ports positionalFingerprint: role + tool name +
// canonical text, deliberately excluding the protocol-volatile tool-call id and
// content type. It is a CONFIDENCE comparator for the positional layer, never
// an identity: positions pair only while their fingerprints agree.
//
// Reasoning cores are id-carriers (some wires project the provider item id as
// the core text), so they fingerprint on role alone; claiming across a reasoning
// deletion folds an equivalent-by-role message into the covered span.
func positionalFingerprint(m Message) string {
	if strings.EqualFold(m.ContentType, "reasoning") {
		return identityDigest(m.Role, "reasoning-id-carrier")
	}
	return identityDigest(m.Role, m.ToolName, CanonicalTextOf(m.Text))
}

// thinkingMergeForms ports kernel/src/wire/demoted-thinking.ts FORMS: the three
// inline tag dialects hosts use to demote structured thinking into plain text.
var thinkingMergeForms = []struct{ open, close string }{
	{"<think>\n", "\n</think>"},
	{"<thinking>\n", "\n</thinking>"},
	{"```thinking\n", "\n```"},
}

// ExtractThinkingMerge ports extractThinkingMerge: split one or more inline
// demoted-thinking blocks off the head of text. Returns false when no tag opens
// the text.
func ExtractThinkingMerge(text string) (reasoning, rest string, ok bool) {
	if text == "" {
		return "", "", false
	}
	remaining := text
	parts := make([]string, 0, 2)
	for {
		matched := false
		for _, form := range thinkingMergeForms {
			if !strings.HasPrefix(remaining, form.open) {
				continue
			}
			end := strings.Index(remaining[len(form.open):], form.close)
			if end < 0 {
				continue
			}
			inner := remaining[len(form.open) : len(form.open)+end]
			if inner == "" {
				continue
			}
			parts = append(parts, inner)
			remaining = remaining[len(form.open)+end+len(form.close):]
			remaining = strings.TrimPrefix(remaining, "\n")
			matched = true
			break
		}
		if !matched {
			break
		}
	}
	if len(parts) == 0 {
		return "", "", false
	}
	return strings.Join(parts, "\n"), remaining, true
}

// turnKeyOf ports turnKeyOf: the hash of a turn's full normalized text.
func turnKeyOf(reasoning, text string) string {
	joined := reasoning + text
	if reasoning != "" && text != "" {
		joined = reasoning + "\n" + text
	}
	return identityDigest("turn", NormalizeMessageText(joined))
}

// turnKeyOfSeamless ports turnKeyOfSeamless: the same key without the seam byte
// (some hosts concatenate the parts, some emit a newline).
func turnKeyOfSeamless(reasoning, text string) string {
	return identityDigest("turn", NormalizeMessageText(reasoning+text))
}

// turnKey is one assistant core's turn evidence plus its sibling core (the text
// core of a reasoning core and vice versa).
type turnKey struct {
	primary  string
	seamless string
	sibling  string
}

// turnContexts ports turnContexts: per assistant-core id, the turn key(s) of the
// turn it belonged to, whichever wire form the turn was replayed in.
func turnContexts(messages []Message) map[string]turnKey {
	ctx := make(map[string]turnKey, len(messages))
	for i := range messages {
		m := messages[i]
		key := messageKey(m)
		if !strings.EqualFold(m.Role, "assistant") || m.ToolCallID != "" {
			continue
		}
		switch strings.ToLower(m.ContentType) {
		case "reasoning":
			if i+1 < len(messages) {
				next := messages[i+1]
				if strings.EqualFold(next.Role, "assistant") &&
					strings.EqualFold(next.ContentType, "text") && next.ToolCallID == "" {
					primary := turnKeyOf(m.Text, next.Text)
					seamless := turnKeyOfSeamless(m.Text, next.Text)
					ctx[key] = turnKey{primary: primary, seamless: seamless, sibling: messageKey(next)}
					ctx[messageKey(next)] = turnKey{primary: primary, seamless: seamless, sibling: key}
					continue
				}
			}
			ctx[key] = turnKey{primary: turnKeyOf(m.Text, "")}
		case "text":
			// Only a text core with no reasoning sibling is a standalone turn.
			if i > 0 {
				prev := messages[i-1]
				if strings.EqualFold(prev.Role, "assistant") &&
					strings.EqualFold(prev.ContentType, "reasoning") && prev.ToolCallID == "" {
					continue
				}
			}
			if reasoning, rest, ok := ExtractThinkingMerge(m.Text); ok {
				primary := turnKeyOf(reasoning, rest)
				seamless := turnKeyOfSeamless(reasoning, rest)
				ctx[key] = turnKey{primary: primary, seamless: seamless}
				continue
			}
			ctx[key] = turnKey{primary: turnKeyOf("", m.Text)}
		}
	}
	return ctx
}

// fnv1a32 is FNV-1a 32-bit with a caller-chosen basis (two bases yield the two
// independent 32-bit halves of a 64-bit simhash feature id).
func fnv1a32(text string, basis uint32) uint32 {
	hash := basis
	for _, b := range []byte(text) {
		hash ^= uint32(b)
		hash *= 16777619
	}
	return hash
}

// simhashMaxFeatures ports MAX_FEATURES: shingle features sampled by a uniform
// stride so a small mutation anywhere still moves the sketch.
const simhashMaxFeatures = 256

// SimhashHex ports simhashHex: a 64-bit simhash over consecutive word-token
// bigrams, rendered as 16 lowercase hex chars. Deterministic; identical
// canonical text always yields the identical sketch.
func SimhashHex(canonical string) string {
	tokens := wordTokens(canonical)
	featureCount := len(tokens) - 1
	if featureCount < 1 {
		featureCount = 1
	}
	stride := 1
	if sampled := (featureCount + simhashMaxFeatures - 1) / simhashMaxFeatures; sampled > 1 {
		stride = sampled
	}
	var vector [64]int
	for f := 0; f < featureCount; f += stride {
		var feature string
		if len(tokens) < 2 {
			feature = canonical
			if len(tokens) == 1 {
				feature = tokens[0]
			}
		} else {
			if f+1 >= len(tokens) {
				break
			}
			feature = tokens[f] + "\x01" + tokens[f+1]
		}
		low := fnv1a32(feature, 2166136261)
		high := fnv1a32(feature, 2166136261^0x9e3779b9)
		for b := 0; b < 64; b++ {
			var bit uint32
			if b < 32 {
				bit = (low >> uint(b)) & 1
			} else {
				bit = (high >> uint(b-32)) & 1
			}
			if bit == 1 {
				vector[b]++
			} else {
				vector[b]--
			}
		}
	}
	var lo, hi uint32
	for b := 0; b < 32; b++ {
		if vector[b] > 0 {
			lo |= 1 << uint(b)
		}
		if vector[b+32] > 0 {
			hi |= 1 << uint(b)
		}
	}
	return fmt.Sprintf("%08x%08x", hi, lo)
}

// HammingHex ports hammingHex: the number of differing bits between two 16-hex
// simhashes, or -1 when either side is malformed (callers treat unknown distance
// as divergent).
func HammingHex(a, b string) int {
	if len(a) != 16 || len(b) != 16 {
		return -1
	}
	left, errLeft := strconv.ParseUint(a, 16, 64)
	right, errRight := strconv.ParseUint(b, 16, 64)
	if errLeft != nil || errRight != nil {
		return -1
	}
	return popcount64(left ^ right)
}

func popcount64(x uint64) int {
	count := 0
	for x != 0 {
		x &= x - 1
		count++
	}
	return count
}

// WordBagDigest ports wordBagDigest: an order-independent sum of per-word FNV
// hashes over the lowercase alphanumeric tokens. A re-render (key reorder,
// whitespace/bracket churn) keeps the bag; any added or removed word changes it.
// This is the edit-honesty gate on the simhash tier.
func WordBagDigest(text string) uint64 {
	const modulus = uint64(0x1fffffffffffff)
	acc := uint64(1)
	for _, token := range wordTokens(strings.ToLower(text)) {
		acc = (acc + uint64(fnv1a32(token, 0x811c9dc5))) % modulus
	}
	return acc
}

// wordTokens splits text into unicode letter/number runs, matching the
// reference's /[\p{L}\p{N}_]+/gu token class (the underscore is included in the
// word class there, so it joins adjacent runs).
func wordTokens(text string) []string {
	tokens := make([]string, 0, len(text)/4)
	var current strings.Builder
	flush := func() {
		if current.Len() > 0 {
			tokens = append(tokens, current.String())
			current.Reset()
		}
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' {
			current.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return tokens
}

// IdentitySig ports snapshot-render identitySig (#3658/#4390): role + content
// type + tool name + raw text. Equal signature means the same logical message
// even when the id bytes were re-minted by an upgrade.
func IdentitySig(m Message) string {
	return m.Role + "|" + m.ContentType + "|" + m.ToolName + "|" + m.Text
}

func sortStrings(values []string) { sort.Strings(values) }
