package engine

import (
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
)

// anchorSurfaceAnthropic is the session-metadata key (-ish) of the Anthropic
// sticky head-system anchor. Only Anthropic is anchored: the OpenAI dialects
// carry the system prompt in-band, where billion-context keeps its anchor
// scope to plain-proxy Anthropic traffic.
const anchorSurfaceAnthropic = "anthropic"

// Port of billion-context src/system-anchor.ts (#1085).
//
// Clients embed ambient instructions (AGENTS.md and friends) in the HEAD of
// every request; when those files change mid-session the head bytes change and
// the provider's prefix cache misses the ENTIRE conversation. The first-seen
// head text becomes a sticky per-session anchor forwarded byte-stable; each
// LOCALIZED change appends one trailing user note carrying a compact line diff
// against the version in effect so far (each note composes sequentially onto
// the previous one). Non-localized changes (structural reshuffle, tool-def
// churn, timestamped banners) are NOT annotated — they adopt the new head
// outright: one deliberate cache miss beats appending noise.
const (
	// anchorMaxNotes is the volatile-head guard: beyond this many logged changes
	// the head content is live state by nature (a client baking runtime data
	// into its system prompt) and anchoring costs more than it saves.
	anchorMaxNotes = 8

	// diffMinShared is the localized-edit eligibility floor: at least this
	// fraction of lines (in order) must be shared between the previous and the
	// new head for the change to be treated as a file-content edit worth
	// annotating. Below it the change is structural and gets the
	// deliberate-miss treatment instead.
	diffMinShared = 0.7

	// diffMaxLines bounds the O(n·m) LCS: above this many lines on either side
	// we do not even compute a diff — huge heads are presumed structural.
	diffMaxLines = 400

	// diffContext is the number of unchanged context lines rendered around each
	// changed region.
	diffContext = 2

	anchorUpdateMarker = "[System context update]"
	anchorRemovedNote  = anchorUpdateMarker + " Previously loaded ambient instructions no longer apply."
	anchorDiffHeader   = anchorUpdateMarker + " The ambient instructions in the system prompt changed during this conversation. Each block below shows one changed region against the version in effect so far (- removed / + added); everything not shown is unchanged:\n\n"
)

// anchorOutcome is the reconcile result for one request.
type anchorOutcome struct {
	// Outbound is the head text to forward (the anchor, not necessarily the
	// incoming text).
	Outbound string
	// Notes are the pending trailing user notes, oldest first.
	Notes []string
	// Changed reports that this request observed a head change.
	Changed bool
	// Action is a content-free observability code, empty for a no-op.
	Action string
}

// diffLines is a deterministic line diff via LCS. It returns formatted hunk
// blocks (context lines prefixed with two spaces, deletions "-", additions "+")
// or ok=false when the change is not a localized edit (too large to diff, or
// the shared-line ratio is below diffMinShared).
func diffLines(oldText, newText string) ([]string, bool) {
	a := strings.Split(oldText, "\n")
	b := strings.Split(newText, "\n")
	n, m := len(a), len(b)
	if n > diffMaxLines || m > diffMaxLines {
		return nil, false
	}
	w := m + 1
	dp := make([]int, (n+1)*w)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i*w+j] = dp[(i+1)*w+j+1] + 1
			} else {
				dp[i*w+j] = maxInt(dp[(i+1)*w+j], dp[i*w+j+1])
			}
		}
	}
	if float64(dp[0])/float64(maxInt(n, m)) < diffMinShared {
		return nil, false
	}

	// Op codes: 0 keep, 1 delete (from a), 2 insert (from b).
	const (
		opKeep = iota
		opDelete
		opInsert
	)
	type op struct {
		kind  int
		index int
	}
	ops := make([]op, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, op{opKeep, i})
			i++
			j++
		case dp[(i+1)*w+j] >= dp[i*w+j+1]:
			ops = append(ops, op{opDelete, i})
			i++
		default:
			ops = append(ops, op{opInsert, j})
			j++
		}
	}
	for i < n {
		ops = append(ops, op{opDelete, i})
		i++
	}
	for j < m {
		ops = append(ops, op{opInsert, j})
		j++
	}

	// Collect maximal change runs, extend each by diffContext keep-lines, merge
	// overlapping/touching regions, then render.
	spans := make([][2]int, 0, len(ops)/2+1)
	for k := 0; k < len(ops); {
		if ops[k].kind == opKeep {
			k++
			continue
		}
		end := k
		for end < len(ops) && ops[end].kind != opKeep {
			end++
		}
		lo := k - diffContext
		if lo < 0 {
			lo = 0
		}
		hi := end + diffContext
		if hi > len(ops)-1 {
			hi = len(ops) - 1
		}
		spans = append(spans, [2]int{lo, hi})
		k = end
	}
	merged := make([][2]int, 0, len(spans))
	for _, span := range spans {
		if last := len(merged) - 1; last >= 0 && span[0] <= merged[last][1]+1 {
			if span[1] > merged[last][1] {
				merged[last][1] = span[1]
			}
			continue
		}
		merged = append(merged, span)
	}
	out := make([]string, 0, len(merged))
	for _, span := range merged {
		lines := make([]string, 0, span[1]-span[0]+1)
		for q := span[0]; q <= span[1]; q++ {
			op := ops[q]
			switch op.kind {
			case opKeep:
				lines = append(lines, "  "+a[op.index])
			case opDelete:
				lines = append(lines, "-"+a[op.index])
			default:
				lines = append(lines, "+"+b[op.index])
			}
		}
		out = append(out, strings.Join(lines, "\n"))
	}
	return out, true
}

// formatAnchorNote renders one localized-change note. An empty incoming head
// means the client removed its system prompt; it keeps the anchor flowing with
// a removal note instead of breaking the cache.
func formatAnchorNote(previous, incoming string) string {
	if incoming == "" {
		return anchorRemovedNote
	}
	hunks, ok := diffLines(previous, incoming)
	if !ok {
		return anchorRemovedNote
	}
	return anchorDiffHeader + strings.Join(hunks, "\n\n")
}

// reconcileSystemAnchor is the strict-byte sticky anchor. No normalization:
// prefix caching is a byte game, so normalizing would desync what we forward
// from what we recorded. Empty heads are skipped, never anchored. A removed head
// keeps flowing as the anchor (stale-but-labeled beats a broken cache);
// consecutive repeats are no-ops.
func reconcileSystemAnchor(state *core.State, surface, incoming string) anchorOutcome {
	if state == nil {
		return anchorOutcome{Outbound: incoming}
	}
	st, _ := state.AnchorFor(surface)
	if st.Anchor == "" && st.LastSeen == "" && len(st.Notes) == 0 {
		if incoming == "" {
			return anchorOutcome{}
		}
		state.SetAnchorFor(surface, core.SystemAnchor{Anchor: incoming, LastSeen: incoming})
		return anchorOutcome{Outbound: incoming, Action: "anchor_captured"}
	}
	if incoming == st.LastSeen {
		return anchorOutcome{Outbound: st.Anchor, Notes: append([]string(nil), st.Notes...)}
	}
	// Removal counts as localized: it keeps the anchor flowing with a removal
	// note instead of breaking the cache.
	localized := incoming == ""
	if !localized {
		_, localized = diffLines(st.LastSeen, incoming)
	}
	if !localized {
		// Structural reshuffle or oversized head: adopt the new head outright.
		state.SetAnchorFor(surface, core.SystemAnchor{Anchor: incoming, LastSeen: incoming})
		return anchorOutcome{Outbound: incoming, Changed: true, Action: "anchor_replaced_structural"}
	}
	notes := append(append([]string(nil), st.Notes...), formatAnchorNote(st.LastSeen, incoming))
	if len(notes) > anchorMaxNotes {
		// Churn guard: the head is live state by nature.
		state.SetAnchorFor(surface, core.SystemAnchor{Anchor: incoming, LastSeen: incoming})
		return anchorOutcome{Outbound: incoming, Changed: true, Action: "anchor_replaced_churn"}
	}
	state.SetAnchorFor(surface, core.SystemAnchor{Anchor: st.Anchor, LastSeen: incoming, Notes: notes})
	return anchorOutcome{Outbound: st.Anchor, Notes: notes, Changed: true, Action: "anchor_note_appended"}
}

// maxInt returns the larger of a and b.
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
