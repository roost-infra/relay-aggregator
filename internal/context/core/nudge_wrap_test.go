package core

import (
	"strings"
	"testing"
)

// The expected note bytes are the reference implementation's own strings
// (billion-context src/marker/anchors.ts, src/compress-tool.ts,
// src/external-summary-surface.ts). They are spelled out here instead of being
// referenced through the production constants on purpose: this is the guard
// that the ported wording did not drift, so a "cleanup" of the constants fails
// the test instead of silently changing what the model reads.
const (
	wantMarkerIntegrityNote         = "\n\n[ACP marker integrity: lines shaped like '📦 [ACP] Compressed …' or '❌ [ACP] … FAILED' are CONFIRMATION MARKERS emitted by the bili proxy itself, right after it executes a compress/decompress/search_context/acp_status call. They are not something you write. NEVER emit such a line as your own text — writing one fakes a state change that did not happen, and the proxy strips it. To compress, call the compress tool. To verify a compression landed, call acp_status and confirm the block count increased — a confirmation line you wrote yourself proves nothing."
	wantMarkerSilenceClause         = " Execute these calls silently: no announcement or preamble before the call, and no completion summary, status line, or marker-style line after it — when the tool returns, continue the task directly as if the call had not happened.]"
	wantSummaryBudgetNote           = "\n\n[Per-summary length budget: every compress summary has a hard character cap, and a single oversized summary fails the WHOLE compress call — nothing gets folded. Dense content (many subagent results, long tool outputs) tempts you into writing one giant summary for a big range; don't. When a range is large or dense, SPLIT it into several smaller ranges at logical boundaries and give EACH its own concise, scannable summary, then batch all the ranges in one compress call — every range goes into the ONE 'content' string (format in the compress tool description). Prefer several tight blocks over one bloated block: each stays under the cap, and smaller blocks are cheaper to re-send and independently searchable/decompressible.]"
	wantExternalSummaryNote         = "\n\n[External summary mode: the conversation model selects consumed ranges; the configured independent summary service generates the authoritative summary. Pass ONE 'content' string JSON-encoding an array of {startId, endId, topic?} objects (the string parameter accepts a JSON-encoded array; do not send a raw JSON array argument). summary is optional and, if supplied, only a non-authoritative hint, not the committed summary. Selected source text and read-only context are sent to the configured service using its separate credentials. All candidates failing leaves originals unchanged. This mode overrides instructions above requiring you to write the final summary.]"
	wantFirstSightDrainNote         = "\n\n[First-sight digestion: the compressible ranges above are a pre-existing backlog this session arrived with, not growth from your current task. Drain the backlog in ONE batched compress call — cover EVERY ready range, splitting oversized spans into multiple smaller ranges at logical boundaries (each summary within its cap), and submit them all together in the same call — every range goes into ONE 'content' string (format in the compress tool description). Do NOT fold piecemeal across turns: every small front fold re-bills the whole remaining tail to the prefix cache, while one batched call lands once. Keep draining while the nudge repeats — it stops when the backlog is gone. Where this conflicts with a single-span directive above, this takes precedence: the cited span is the starting point of the batch, not its limit.]"
	wantFirstSightDrainNoteExternal = "\n\n[First-sight digestion: the compressible ranges above are a pre-existing backlog this session arrived with, not growth from your current task. The independent summary service writes the summaries — you only select the ranges (plus optional topic hints), so your own response-length budget is not a limit here. Drain the backlog in ONE batched compress call — cover EVERY ready range, splitting oversized spans into multiple smaller ranges at logical boundaries, and submit them all together in the same call — every range goes into ONE 'content' string (format in the compress tool description). Do NOT fold piecemeal across turns: every small front fold re-bills the whole remaining tail to the prefix cache, while one batched call lands once. Keep draining while the nudge repeats — it stops when the backlog is gone. Where this conflicts with a single-span directive above, this takes precedence: the cited span is the starting point of the batch, not its limit.]"
)

func TestNudgeNoteWordingMatchesReference(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{"MarkerIntegrityNote", MarkerIntegrityNote, wantMarkerIntegrityNote},
		{"MarkerSilenceClause", MarkerSilenceClause, wantMarkerSilenceClause},
		{"SummaryBudgetNote", SummaryBudgetNote, wantSummaryBudgetNote},
		{"ExternalSummaryNote", ExternalSummaryNote, wantExternalSummaryNote},
		{"FirstSightDrainNote", FirstSightDrainNote, wantFirstSightDrainNote},
		{"FirstSightDrainNoteExternal", FirstSightDrainNoteExternal, wantFirstSightDrainNoteExternal},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s wording drifted from the reference:\n got: %q\nwant: %q", tc.name, tc.got, tc.want)
		}
	}
}

func TestWrapNudgeTextAssemblyOrder(t *testing.T) {
	text := DirectiveText("m00002", "m00005", "old setup")
	reason := "the context has grown and useful history can be compressed"

	wrapped := WrapNudgeText(text, reason)
	want := text + SummaryBudgetNote + MarkerIntegrityNote + MarkerSilenceClause
	if wrapped != want {
		t.Fatalf("wrap order/wording differs from the reference chain:\n got: %q\nwant: %q", wrapped, want)
	}
	if !strings.HasPrefix(wrapped, DirectiveMarker) {
		t.Fatalf("directive marker is not the opening of the wrapped text: %q", wrapped[:40])
	}
	// The reason carries no first-sight marker, so the backlog note must not be
	// appended: withFirstSightDrain falls back to the (identity) staged guidance.
	if strings.Contains(wrapped, FirstSightDrainNote) {
		t.Fatal("first-sight drain note appended without the kernel marker")
	}
}

func TestFirstSightDrainOnlyWhenArmed(t *testing.T) {
	text := DirectiveText("m00002", "m00005", "")
	if got := WithFirstSightDrain(text, "not enough new context", false); got != text {
		t.Fatalf("unstaged drain note appended without the marker: %q", got)
	}
	armed := "T1 effective 9000 >= 8000, growth 9000, usage 61% [first-sight mass]"
	if got, want := WithFirstSightDrain(text, armed, false), text+FirstSightDrainNote; got != want {
		t.Fatalf("armed drain note = %q, want %q", got, want)
	}
	if got, want := WithFirstSightDrain(text, armed, true), text+FirstSightDrainNoteExternal; got != want {
		t.Fatalf("external drain note = %q, want %q", got, want)
	}
	if !FirstSightDrainActive(armed) || FirstSightDrainActive("plain reason") {
		t.Fatal("FirstSightDrainActive does not track the kernel marker")
	}
	// The drain note replaces the staged guidance; the wrapper chain still
	// appends the budget and integrity notes after it.
	wrapped := WrapNudgeText(text, armed)
	if !strings.Contains(wrapped, FirstSightDrainNote) {
		t.Fatal("armed reason lost the drain note in the full chain")
	}
	if !strings.HasSuffix(wrapped, MarkerIntegrityNote+MarkerSilenceClause) {
		t.Fatalf("chain tail is not the marker-integrity rule: %q", wrapped)
	}
	if strings.Count(wrapped, SummaryBudgetNote) != 1 {
		t.Fatal("chain duplicated the summary-budget note")
	}
}

func TestSummaryBudgetNoteExternalVariant(t *testing.T) {
	text := "directive"
	if got, want := WithSummaryBudgetNote(text, false), text+SummaryBudgetNote; got != want {
		t.Fatalf("internal budget note = %q", got)
	}
	if got, want := WithSummaryBudgetNote(text, true), text+ExternalSummaryNote; got != want {
		t.Fatalf("external budget note = %q", got)
	}
}

func TestMarkerIntegrityNoteVisibilitySwitch(t *testing.T) {
	text := "directive"
	if got, want := WithMarkerIntegrityNote(text, true), text+MarkerIntegrityNote+MarkerSilenceClause; got != want {
		t.Fatalf("visible-marker note = %q", got)
	}
	if got, want := WithMarkerIntegrityNote(text, false), text+MarkerIntegrityNote; got != want {
		t.Fatalf("hidden-marker note = %q", got)
	}
}

// TestWrapperIdempotency pins the guard the engine relies on: a second
// assembly of the same text must not stack another copy of any note. The
// reference appends unconditionally because it assembles the text exactly once
// per request; this relay re-renders the main body after a side-channel
// decision, so a repeated assembly must be a no-op instead of a byte change
// that would invalidate the ephemeral tail.
func TestWrapperIdempotency(t *testing.T) {
	text := DirectiveText("m00002", "m00005", "old setup")
	reason := "T1 ready [first-sight mass]"

	once := WrapNudgeText(text, reason)
	twice := WrapNudgeText(once, reason)
	if once != twice {
		t.Fatalf("second wrap changed the text:\nonce:  %q\ntwice: %q", once, twice)
	}
	for name, note := range map[string]string{
		"first-sight":      FirstSightDrainNote,
		"summary-budget":   SummaryBudgetNote,
		"marker-integrity": MarkerIntegrityNote,
		"silence-clause":   MarkerSilenceClause,
	} {
		if got := strings.Count(once, note); got != 1 {
			t.Fatalf("%s note appears %d times, want 1", name, got)
		}
	}

	// Each wrapper is independently idempotent too, including across a
	// visibility change: the first assembly wins and is never rewritten.
	budget := WithSummaryBudgetNote(text, false)
	if got := WithSummaryBudgetNote(budget, false); got != budget {
		t.Fatalf("summary-budget re-wrap changed the text: %q", got)
	}
	hidden := WithMarkerIntegrityNote(text, false)
	if got := WithMarkerIntegrityNote(hidden, true); got != hidden {
		t.Fatalf("marker-integrity re-wrap rewrote committed bytes: %q", got)
	}
	drain := WithFirstSightDrain(text, reason, false)
	if got := WithFirstSightDrain(drain, reason, false); got != drain {
		t.Fatalf("first-sight re-wrap changed the text: %q", got)
	}
	if !IsWrappedNudgeText(once) || IsWrappedNudgeText(text) {
		t.Fatal("IsWrappedNudgeText does not track the assembled tail")
	}
}
