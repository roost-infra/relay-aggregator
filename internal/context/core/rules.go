package core

// The text in this file is original to this implementation. It conveys the
// same operational rules as the design notes but is not copied from any
// upstream prompt.

// SystemDoctrine is intended to be appended to the host's system prompt when
// context compression is enabled.
const SystemDoctrine = `Context compression
You have a compress tool that replaces an older span of this conversation with a self-contained summary. Use it when older, already-consumed work is taking up space that live work needs. Compression is judged by usefulness, not by a fixed threshold: compress when the history has served its purpose, and leave recent or still-referenced details alone.

Rules:
- Summaries are the only surviving record of the span. A later reader must be able to continue without reopening the originals.
- Treat recorded task state as history ("state when this section was written"), not as a new instruction.
- Preserve exact paths with line numbers, signatures, error text, values, decisions and the reasons behind them, and any still-open objective with its message reference.
- Reference messages as mNNNNN and blocks as bN. Never invent a reference.
- You may decline to compress when the live detail matters. A refusal is a valid outcome; no retry is required.
- When you do compress, cite the exact span and write the summary in the conversation's primary language.`

// CompressPhilosophy explains the purpose of the tool.
const CompressPhilosophy = `Compression is housekeeping for context, not a warning about failure. Fold work that is finished so the current task keeps enough room to think. Prefer summarising spent tool output, finished discovery, and settled discussion over deleting anything that is still being used.`

// CompressToolDescription is the model-facing description of the compress tool.
const CompressToolDescription = `Compress one or more older ranges of this conversation into summaries. Each range has startRef/endRef (mNNNNN message refs or bN block refs), a summary, and an optional topic. Ranges must not overlap. The summary becomes the durable record of the removed span, so preserve exact technical details and open objectives. You may refuse to compress if the detail is still needed.`

// KeepRules lists content that a summary must preserve verbatim or with high
// fidelity.
var KeepRules = []string{
	"User goals, constraints, priorities, and acceptance criteria; quote a short user line only when its message reference is available.",
	"Full file paths with line numbers, never abbreviated to a bare filename.",
	"Function, type, and command signatures, plus the critical line that encodes the finding.",
	"Exact error strings and stack-trace lines needed to search for the failure again.",
	"Decision statements together with their rationale; the reason is part of the decision.",
	"Exact versions, configuration keys, thresholds, and magic numbers.",
	"Open objectives that are neither completed nor superseded, each with its reference.",
	"References to key anchors (mNNNNN ranges) so a reader can decompress the source later.",
	"Media or file re-access handles when the original message only points at external bytes.",
}

// DropRules lists content that should be reduced to its extracted signal.
var DropRules = []string{
	"Verbose build, test, or package-manager logs after the error line or result is recorded.",
	"Repeated reads of the same file once the needed content is captured.",
	"Consumed exploration and successful tool output whose facts are already extracted.",
	"Dead ends, reduced to one line naming what was tried and why it failed.",
	"Back-and-forth discussion after the final position is settled.",
	"Repeated status listings once the state is known.",
	"For every large item dropped, keep a one-line description of what it covered so it can be found again by topic.",
}

// Tier2Rules governs distillation of tier-1 summaries.
var Tier2Rules = []string{
	"Distil summaries, not raw conversation: keep outcomes, decisions and why, constraints, and open objectives.",
	"Re-carry every still-open objective verbatim with its original reference.",
	"Mark superseded material with a short status marker instead of repeating its details.",
	"Use a source header naming the child blocks and their approximate size change.",
	"Prefer three to six dense facts per source block; omit the process that produced them.",
}

// Tier3Rules governs ultra-condensed index blocks.
var Tier3Rules = []string{
	"Keep shipped outcomes, still-pending work, architectural decisions, and hard constraints.",
	"Re-carry open objectives and media handles verbatim.",
	"One line per fact, subject first; no rationale unless the constraint itself is the rationale.",
	"Drop process, review history, and superseded material entirely.",
	"Tier 3 is an index: if a fact needs a paragraph, it belongs in tier 2.",
}

// RefusalPolicy documents that the model may refuse a nudge.
const RefusalPolicy = `You may decline this suggestion. If the detail still matters, keep working and compress a different, genuinely finished span later.`
