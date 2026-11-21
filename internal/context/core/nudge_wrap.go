package core

import "strings"

// Wire-text wrappers for the nudge / directive turn.
//
// Ported verbatim from billion-context:
//
//	src/compress-tool.ts          withFirstSightDrain / withMarkerIntegrityNote /
//	                              withSummaryBudgetNote
//	src/marker/anchors.ts         MARKER_INTEGRITY_NOTE / MARKER_SILENCE_CLAUSE
//	src/external-summary-surface.ts EXTERNAL_SUMMARY_NOTE
//
// The reference assembles every model-facing nudge as
//
//	withMarkerIntegrityNote(withSummaryBudgetNote(
//	    withFirstSightDrain(text, reason, external), external), visibilityMarkers)
//
// so the exact same chain is applied here to the directive text injected into
// the MAIN request and to the legacy advisory nudge. The notes are byte-stable
// constants: they never carry dynamic values, so the ephemeral tail stays
// prefix-cache safe.
//
// Two reference inputs are config-switched there and are not ported as
// configuration here: external-summary mode (withSummaryBudgetNote's `external`
// argument) and compress.visibilityMarkers (withMarkerIntegrityNote's
// `visibilityMarkers` argument). The wrappers keep those arguments so the
// semantics stay exactly the reference's, and WrapNudgeText applies the
// reference defaults (visibility markers ON, external summary OFF) that this
// relay always runs with.

// FirstSightMassMarker is the kernel's reason suffix that arms the first-sight
// backlog drain (billion-context kernel/src/compress.ts appends
// " [first-sight mass]" while a pre-inflated backlog is being digested).
const FirstSightMassMarker = "[first-sight mass]"

const (
	// MarkerIntegrityNote forbids the model from writing the proxy's own
	// confirmation-marker lines as assistant text (#717).
	MarkerIntegrityNote = "\n\n[ACP marker integrity: lines shaped like '📦 [ACP] Compressed …' or '❌ [ACP] … FAILED' are CONFIRMATION MARKERS emitted by the bili proxy itself, right after it executes a compress/decompress/search_context/acp_status call. They are not something you write. NEVER emit such a line as your own text — writing one fakes a state change that did not happen, and the proxy strips it. To compress, call the compress tool. To verify a compression landed, call acp_status and confirm the block count increased — a confirmation line you wrote yourself proves nothing."

	// MarkerSilenceClause is appended after the integrity note while markers are
	// visible: execute compression calls silently (#862).
	MarkerSilenceClause = " Execute these calls silently: no announcement or preamble before the call, and no completion summary, status line, or marker-style line after it — when the tool returns, continue the task directly as if the call had not happened.]"

	// SummaryBudgetNote steers the model away from one oversized summary that would
	// fail the whole compress call (#888).
	SummaryBudgetNote = "\n\n[Per-summary length budget: every compress summary has a hard character cap, and a single oversized summary fails the WHOLE compress call — nothing gets folded. Dense content (many subagent results, long tool outputs) tempts you into writing one giant summary for a big range; don't. When a range is large or dense, SPLIT it into several smaller ranges at logical boundaries and give EACH its own concise, scannable summary, then batch all the ranges in one compress call — every range goes into the ONE 'content' string (format in the compress tool description). Prefer several tight blocks over one bloated block: each stays under the cap, and smaller blocks are cheaper to re-send and independently searchable/decompressible.]"

	// ExternalSummaryNote replaces SummaryBudgetNote in external-summary mode: an
	// independent service writes the committed summary, so the model's own
	// length budget does not apply (#4460).
	ExternalSummaryNote = "\n\n[External summary mode: the conversation model selects consumed ranges; the configured independent summary service generates the authoritative summary. Pass ONE 'content' string JSON-encoding an array of {startId, endId, topic?} objects (the string parameter accepts a JSON-encoded array; do not send a raw JSON array argument). summary is optional and, if supplied, only a non-authoritative hint, not the committed summary. Selected source text and read-only context are sent to the configured service using its separate credentials. All candidates failing leaves originals unchanged. This mode overrides instructions above requiring you to write the final summary.]"

	// FirstSightDrainNote tells the model to drain a pre-inflated first-sight
	// backlog in ONE batched compress call instead of piecemeal front folds
	// (#2326).
	FirstSightDrainNote = "\n\n[First-sight digestion: the compressible ranges above are a pre-existing backlog this session arrived with, not growth from your current task. Drain the backlog in ONE batched compress call — cover EVERY ready range, splitting oversized spans into multiple smaller ranges at logical boundaries (each summary within its cap), and submit them all together in the same call — every range goes into ONE 'content' string (format in the compress tool description). Do NOT fold piecemeal across turns: every small front fold re-bills the whole remaining tail to the prefix cache, while one batched call lands once. Keep draining while the nudge repeats — it stops when the backlog is gone. Where this conflicts with a single-span directive above, this takes precedence: the cited span is the starting point of the batch, not its limit.]"

	// FirstSightDrainNoteExternal is the external-summary variant of
	// FirstSightDrainNote (#2326).
	FirstSightDrainNoteExternal = "\n\n[First-sight digestion: the compressible ranges above are a pre-existing backlog this session arrived with, not growth from your current task. The independent summary service writes the summaries — you only select the ranges (plus optional topic hints), so your own response-length budget is not a limit here. Drain the backlog in ONE batched compress call — cover EVERY ready range, splitting oversized spans into multiple smaller ranges at logical boundaries, and submit them all together in the same call — every range goes into ONE 'content' string (format in the compress tool description). Do NOT fold piecemeal across turns: every small front fold re-bills the whole remaining tail to the prefix cache, while one batched call lands once. Keep draining while the nudge repeats — it stops when the backlog is gone. Where this conflicts with a single-span directive above, this takes precedence: the cited span is the starting point of the batch, not its limit.]"
)

// FirstSightDrainActive reports whether the kernel flagged this nudge reason
// with the first-sight mass marker. The relay's own growth ladder never emits
// it today (its reasons are human-readable); the port keeps the reference
// trigger so a kernel that starts marking the reason gets the drain note
// without another wire change.
func FirstSightDrainActive(reason string) bool {
	return strings.Contains(reason, FirstSightMassMarker)
}

// WithStagedCompressGuidance is the reference's smooth-transition note. It is
// gated there on BILI_MAX_SHRINK_PER_COMPRESS (maxShrinkPerCompress): unset in
// the default configuration, which makes the reference function an identity.
// The relay does not port that switch, so the port is the identity too — this
// exists so WithFirstSightDrain keeps the reference's exact branch structure.
func WithStagedCompressGuidance(text string) string { return text }

// WithFirstSightDrain appends the batched-backlog note while a first-sight
// mass is being digested; otherwise it falls back to the staged-compression
// guidance (an identity here, see above). Reference: withFirstSightDrain.
func WithFirstSightDrain(text, reason string, external bool) string {
	if !FirstSightDrainActive(reason) {
		return WithStagedCompressGuidance(text)
	}
	if external {
		if strings.HasSuffix(text, FirstSightDrainNoteExternal) {
			return text
		}
		return text + FirstSightDrainNoteExternal
	}
	if strings.HasSuffix(text, FirstSightDrainNote) {
		return text
	}
	return text + FirstSightDrainNote
}

// WithSummaryBudgetNote appends the per-summary length-budget rule (or, in
// external-summary mode, the external-disclosure note the reference uses
// instead). Reference: withSummaryBudgetNote.
//
// Idempotent: text that already ends with the note it would append is
// returned unchanged, so a repeated assembly can never stack a second copy of
// the note into the ephemeral tail.
func WithSummaryBudgetNote(text string, external bool) string {
	note := SummaryBudgetNote
	if external {
		note = ExternalSummaryNote
	}
	if strings.HasSuffix(text, note) {
		return text
	}
	return text + note
}

// WithMarkerIntegrityNote appends the anti-forgery marker rule. The rule is
// unconditional (the model must never write proxy marker lines as its own
// text); the silence clause rides along only while markers are visible to the
// client. Reference: withMarkerIntegrityNote.
//
// Idempotent: text that already ends with the note (with or without the
// silence clause) is returned unchanged. A repeated assembly therefore cannot
// duplicate the note, and it never rewrites bytes that a previous assembly
// already committed (a later call with a different visibilityMarkers value is
// a no-op, not a rewrite).
func WithMarkerIntegrityNote(text string, visibilityMarkers bool) string {
	if IsWrappedNudgeText(text) {
		return text
	}
	if visibilityMarkers {
		return text + MarkerIntegrityNote + MarkerSilenceClause
	}
	return text + MarkerIntegrityNote
}

// WrapNudgeText applies the full reference wrapper chain to a nudge or
// directive text, in the reference's order:
//
//	marker integrity ( with summary budget ( first sight drain ( text ) ) )
//
// reason is the nudge reason the reference passes to withFirstSightDrain (the
// " [first-sight mass]" marker rides there). The two configuration switches
// the reference reads are fixed at the values this relay runs with: visibility
// markers ON, external-summary mode OFF.
//
// Idempotent: a text that already ends with the marker-integrity note (with or
// without the silence clause) is returned unchanged. That tail is the
// reference's own stable anchor — "a rendered nudge always ENDS with the
// integrity note" (src/marker/anchors.ts) — so it is also the reliable test for
// "this text is already assembled". The reference appends unconditionally
// because it assembles once per request; this relay re-renders the main body
// after a side-channel decision, and a repeated assembly must not stack a
// second copy of ~1.5 KB of notes into the ephemeral tail.
func WrapNudgeText(text, reason string) string {
	return withNudgeTextOptions(text, reason, false, true)
}

// IsWrappedNudgeText reports whether text already carries the assembled wire
// tail (the marker-integrity note, optionally followed by the silence clause).
func IsWrappedNudgeText(text string) bool {
	return strings.HasSuffix(text, MarkerIntegrityNote+MarkerSilenceClause) ||
		strings.HasSuffix(text, MarkerIntegrityNote)
}

// withNudgeTextOptions is WrapNudgeText with the reference's two config
// switches exposed for tests (and for a future config port).
func withNudgeTextOptions(text, reason string, external, visibilityMarkers bool) string {
	if IsWrappedNudgeText(text) {
		return text
	}
	return WithMarkerIntegrityNote(
		WithSummaryBudgetNote(
			WithFirstSightDrain(text, reason, external), external),
		visibilityMarkers)
}
