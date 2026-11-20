package wire

import (
	"encoding/json"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// Anthropic prompt caching is EXPLICIT: content blocks must carry a
// cache_control breakpoint or the upstream caches nothing. The port below
// follows billion-context src/loop/cache-control.ts (#1637) and
// src/server/prepare-anthropic.ts:
//
//   - Marks are CUMULATIVE incremental breakpoints (Anthropic's recommended
//     cadence). A marked message STAYS marked: removing a mid-history marker
//     mutates that element's bytes on the next request and breaks the byte
//     prefix exactly there. Marks die only by folding (the covered message
//     vanishes from the view).
//   - The cap is three message marks plus the system breakpoint = Anthropic's
//     four-breakpoint budget. Once the cap is reached no new marks are added
//     until a fold retires covered ones; a rolling drop would mutate an early
//     element and collapse the longest common prefix.
//   - A new mark rides the last STABLE message. Ephemeral tails (nudge, system
//     notes, retrievals) are never marked; the caller excludes them from the
//     candidate position with EphemeralTailCount rather than appending them to
//     the stable view first.
//   - Client-managed caching wins. Any client cache_control (messages, system
//     blocks, or tools entries — the budget is shared) suppresses the relay's
//     own stamps. RenderRequest preserves the client's maps untouched; the
//     engine decides whether to pass CacheMarks/CacheSystem at all.

const (
	// AnthropicMessageMarkCap is billion-context's MESSAGE_MARK_CAP. With the
	// system breakpoint it fills Anthropic's four-block cache_control budget.
	AnthropicMessageMarkCap = 3
	// AnthropicCacheBreakpointBudget is the provider's combined limit across
	// system blocks, tools entries and message blocks.
	AnthropicCacheBreakpointBudget = AnthropicMessageMarkCap + 1
	// AnthropicCacheMarkIDsKey is the session-metadata key billion-context
	// uses for the cumulative mark ledger (session.metadata.anthropicCacheMarkIds).
	AnthropicCacheMarkIDsKey = "anthropicCacheMarkIds"
)

// AnthropicMessageMarks is one turn's computed message breakpoint plan.
type AnthropicMessageMarks struct {
	// Marks maps a stable message key to true. The key is core.MessageKey —
	// the host RawID when present, else the core Ref, else the deterministic
	// content hash — so the same message keeps its key across turns. It is the
	// shape RenderOptions.CacheMarks consumes.
	Marks map[string]bool
	// MessageIDs is the ordered cumulative ledger to persist for the next
	// turn. Marks survive in this order until their message folds away.
	MessageIDs []string
}

// Empty reports whether no message carries a mark.
func (m AnthropicMessageMarks) Empty() bool { return len(m.Marks) == 0 }

// ComputeAnthropicMessageMarks ports billion-context
// computeAnthropicMessageMarks: it extends the previous turn's cumulative
// ledger with the last stable message, retires keys whose messages folded
// away, and stops adding new marks at AnthropicMessageMarkCap.
//
// previousMessageIDs is the ledger persisted by the previous turn (for the
// engine: core.State.CacheMarks). The returned MessageIDs is the ledger to
// persist for the next turn; Marks is the set RenderRequest stamps.
//
// Ephemeral tails must not be candidates: pass the number of trailing
// messages that are wire-ephemeral (nudge, injected reminder, retrieval,
// system note) as ephemeralTailCount. The reference implementation computes
// the candidate position as len(messages)-1-ephemeralTailCount for exactly
// this reason; appending the tails to the stable view and then marking the
// literal last message would put a breakpoint on content that is re-injected
// every turn and destroys the cache prefix.
func ComputeAnthropicMessageMarks(messages []core.Message, ephemeralTailCount int, previousMessageIDs []string) AnthropicMessageMarks {
	out := AnthropicMessageMarks{Marks: map[string]bool{}, MessageIDs: []string{}}
	if len(messages) == 0 || len(messages) <= ephemeralTailCount {
		return out
	}
	if ephemeralTailCount < 0 {
		ephemeralTailCount = 0
	}

	// live is the current view's key set. A mark whose message is no longer
	// present has folded away and must be retired; this is the only way a mark
	// ever dies.
	live := make(map[string]bool, len(messages))
	for _, msg := range messages {
		if key := core.MessageKey(msg); key != "" {
			live[key] = true
		}
	}

	kept := make([]string, 0, AnthropicMessageMarkCap)
	seen := make(map[string]bool, len(previousMessageIDs))
	for _, key := range previousMessageIDs {
		if key == "" || !live[key] || seen[key] {
			continue
		}
		seen[key] = true
		kept = append(kept, key)
	}

	lastIndex := len(messages) - 1 - ephemeralTailCount
	if lastIndex >= 0 {
		key := core.MessageKey(messages[lastIndex])
		if key != "" && !seen[key] && len(kept) < AnthropicMessageMarkCap {
			kept = append(kept, key)
		}
	}

	out.MessageIDs = kept
	for _, key := range kept {
		out.Marks[key] = true
	}
	return out
}

// ExtendAnthropicMessageMarks is ComputeAnthropicMessageMarks plus a budget
// fill: it keeps every live mark from the previous ledger, then adds the most
// recent stable messages (newest first, at most `limit` total marks) until the
// breakpoint budget is full.
//
// It exists for the FOLD re-request only. A fold rewrites the body at the fold
// anchor, so every cache entry written before the fold is invalid; the round
// that materializes the fold is the request that must re-establish the cache
// for the NEXT turn. The steady cadence adds one mark per turn
// (ComputeAnthropicMessageMarks), which is enough when the client resends the
// same tail — but the fold round is exactly the round whose trailing message
// the client may replace, and a plan whose only mark rides that message gives
// the next request nothing to match. Filling the (still hard-capped) budget
// with the newest stable messages keeps at least one breakpoint inside the
// folded prefix that survives a replaced tail, while preserving the reference's
// invariants: marks are cumulative, never rewritten, and live only until their
// message folds away.
//
// The result is deterministic for a given view + ledger, so the fold round and
// the next stateless reuse turn compute the same marks for the same messages
// (the reuse turn's ComputeAnthropicMessageMarks keeps this ledger and only
// appends a new last stable message when the budget allows).
func ExtendAnthropicMessageMarks(messages []core.Message, ephemeralTailCount int, previousMessageIDs []string, limit int) AnthropicMessageMarks {
	plan := ComputeAnthropicMessageMarks(messages, ephemeralTailCount, previousMessageIDs)
	if limit <= 0 || limit > AnthropicMessageMarkCap {
		limit = AnthropicMessageMarkCap
	}
	if len(messages) == 0 || len(messages) <= ephemeralTailCount || len(plan.MessageIDs) >= limit {
		return plan
	}
	seen := make(map[string]bool, len(plan.MessageIDs))
	for _, key := range plan.MessageIDs {
		seen[key] = true
	}
	lastIndex := len(messages) - 1 - ephemeralTailCount
	for i := lastIndex; i >= 0 && len(plan.MessageIDs) < limit; i-- {
		key := core.MessageKey(messages[i])
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		plan.MessageIDs = append(plan.MessageIDs, key)
		plan.Marks[key] = true
	}
	return plan
}

// ComputeAnthropicMessageMarksFromMetadata is the session-metadata-shaped
// entry point: it reads the previous ledger from
// metadata[AnthropicCacheMarkIDsKey], computes the next plan and writes the
// updated ledger back. The value is stored as []string, mirroring the
// reference's session.metadata array, and arrays/JSON strings written by an
// older or external producer are accepted on read.
//
// A nil metadata map is valid: the computation still runs, it just has no
// previous ledger and nowhere to persist the result.
func ComputeAnthropicMessageMarksFromMetadata(messages []core.Message, ephemeralTailCount int, metadata map[string]any) AnthropicMessageMarks {
	out := ComputeAnthropicMessageMarks(messages, ephemeralTailCount, AnthropicCacheMarkIDs(metadata))
	if metadata != nil {
		SetAnthropicCacheMarkIDs(metadata, out.MessageIDs)
	}
	return out
}

// AnthropicCacheMarkIDs decodes the cumulative mark ledger from a
// reference-shaped session metadata map. It accepts []string, []any of
// strings, a JSON array string, or json.RawMessage. Any other shape yields
// nil, so a corrupt ledger degrades to "start fresh" instead of failing the
// request.
func AnthropicCacheMarkIDs(metadata map[string]any) []string {
	if metadata == nil {
		return nil
	}
	switch value := metadata[AnthropicCacheMarkIDsKey].(type) {
	case nil:
		return nil
	case []string:
		return append([]string(nil), value...)
	case []any:
		out := make([]string, 0, len(value))
		for _, entry := range value {
			if id, ok := entry.(string); ok && id != "" {
				out = append(out, id)
			}
		}
		return out
	case string:
		return decodeAnthropicCacheMarkIDsJSON([]byte(value))
	case json.RawMessage:
		return decodeAnthropicCacheMarkIDsJSON(value)
	default:
		return nil
	}
}

// SetAnthropicCacheMarkIDs stores the cumulative ledger on a reference-shaped
// session metadata map. Nil metadata is ignored.
func SetAnthropicCacheMarkIDs(metadata map[string]any, ids []string) {
	if metadata == nil {
		return
	}
	metadata[AnthropicCacheMarkIDsKey] = append([]string(nil), ids...)
}

// decodeAnthropicCacheMarkIDsJSON decodes a JSON string array, dropping empty
// and non-string entries.
func decodeAnthropicCacheMarkIDsJSON(raw []byte) []string {
	var entries []any
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if id, ok := entry.(string); ok && id != "" {
			out = append(out, id)
		}
	}
	return out
}

// AnthropicMessageCarriesCacheControl reports whether a parsed core message
// retained a client-supplied cache_control: either an explicit
// MetaCacheControl value or a raw content block that carried one. It is the
// per-message half of the client-managed "do not stamp" rule.
func AnthropicMessageCarriesCacheControl(msg core.Message) bool {
	return MessageCarriesCacheControl(msg)
}

// AnthropicMessagesCarryCacheControl reports whether any parsed message
// carries a client-supplied cache_control. Client-managed caching wins: the
// relay then adds no marks of its own.
func AnthropicMessagesCarryCacheControl(messages []core.Message) bool {
	return MessagesCarryCacheControl(messages)
}

// messageMarkKey resolves msg against marks and returns the mark spelling that
// matched. Marks are computed by MessageKey, but a caller that persisted refs
// before raw ids were known may hold either alias; both are accepted so a mark
// is never silently dropped on the wrong identity spelling.
func messageMarkKey(msg core.Message, marks map[string]bool) (string, bool) {
	if len(marks) == 0 {
		return "", false
	}
	if key := core.MessageKey(msg); key != "" && marks[key] {
		return key, true
	}
	if msg.RawID != "" && marks[msg.RawID] {
		return msg.RawID, true
	}
	if ref := strings.TrimSpace(msg.Ref); ref != "" && marks[ref] {
		return ref, true
	}
	return "", false
}

// messageMarked reports whether msg is named by marks.
func messageMarked(msg core.Message, marks map[string]bool) bool {
	_, ok := messageMarkKey(msg, marks)
	return ok
}

// anthropicMarkTargets maps core-message index -> "stamp here". It selects at
// most AnthropicMessageMarkCap messages, so the provider's four-breakpoint
// budget (three message marks plus the system breakpoint) holds even when the
// core identity is coarser than the reference's per-block canonical id.
//
// billion-context mints a distinct cluster id per block, so one mark always
// names one block. The Go core keeps the host RawID, which an Anthropic wire
// message shares across all of its content blocks; a content-hash fallback can
// likewise collide for repeated identical messages. For each marked identity
// this helper therefore picks the LAST message carrying it (matching the
// reference's "last stable message" intent) and then keeps only the latest cap
// targets in document order. With unique keys — the normal case — this is
// exactly the caller's mark set and changes nothing.
func anthropicMarkTargets(messages []core.Message, marks map[string]bool) map[int]bool {
	targets := make(map[int]bool, AnthropicMessageMarkCap)
	if len(marks) == 0 || len(messages) == 0 {
		return targets
	}
	resolved := make([]string, len(messages))
	last := make(map[string]int, len(marks))
	for i, msg := range messages {
		key, ok := messageMarkKey(msg, marks)
		if !ok {
			continue
		}
		resolved[i] = key
		last[key] = i
	}
	ordered := make([]int, 0, len(last))
	for i := range messages {
		if resolved[i] != "" && last[resolved[i]] == i {
			ordered = append(ordered, i)
		}
	}
	if len(ordered) > AnthropicMessageMarkCap {
		ordered = ordered[len(ordered)-AnthropicMessageMarkCap:]
	}
	for _, i := range ordered {
		targets[i] = true
	}
	return targets
}
