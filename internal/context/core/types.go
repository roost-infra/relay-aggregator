// Package core implements the pure, host-agnostic context-compression kernel.
//
// The package never performs IO, never calls a model, and never imports any
// transport, gateway, billing, or persistence package. Every entry point takes
// plain values and returns plain values, so the same code can run inside a
// relay process, in a test harness, or in a replay tool.
package core

// Protocol identifies the wire dialect a session speaks. The core itself is
// protocol-neutral; the value is carried through for adapters that need to
// choose how a decision is rendered.
type Protocol string

const (
	ProtocolAnthropic       Protocol = "anthropic"
	ProtocolOpenAIChat      Protocol = "openai-chat"
	ProtocolOpenAIResponses Protocol = "openai-responses"
)

// Message is the portable unit the core operates on. Adapters convert their
// native history into Messages before calling in, and convert the returned
// Messages back to their wire shape.
type Message struct {
	// Ref is the stable citation reference assigned by the core (mNNNNN).
	Ref string `json:"ref,omitempty"`
	// RawID is the host's stable identity for the message. It is the key the
	// ref map and every compression block use to describe coverage.
	RawID string `json:"raw_id,omitempty"`
	// Role is one of user, assistant, system, tool.
	Role string `json:"role,omitempty"`
	// ContentType is one of text, tool-call, tool-result, reasoning, image.
	ContentType string `json:"content_type,omitempty"`
	Text        string `json:"text,omitempty"`
	ToolName    string `json:"tool_name,omitempty"`
	ToolCallID  string `json:"tool_call_id,omitempty"`
	// Pinned marks the session's first user message. Prune always keeps it.
	Pinned bool              `json:"pinned,omitempty"`
	Meta   map[string]string `json:"meta,omitempty"`
}

// Block is a compressed conversation section. A block owns a set of raw
// message keys directly (the messages it folded) and, transitively, the
// coverage of any blocks it consumed (DirectBlockIDs).
type Block struct {
	BlockID             string   `json:"block_id"`
	RunID               string   `json:"run_id,omitempty"`
	Tier                int      `json:"tier"`
	Topic               string   `json:"topic,omitempty"`
	Summary             string   `json:"summary"`
	DirectMessageIDs    []string `json:"direct_message_ids,omitempty"`
	EffectiveMessageIDs []string `json:"effective_message_ids,omitempty"`
	DirectBlockIDs      []string `json:"direct_block_ids,omitempty"`
	CreatedAt           int64    `json:"created_at,omitempty"`
	SurvivedCount       int      `json:"survived_count,omitempty"`
	Generation          string   `json:"generation,omitempty"` // young|old
	// Expanded marks a host-decompressed block (billion-context
	// Block.expanded): the originals ride the wire again, so syncBlocks must
	// keep it inactive and reconciliation must not treat its lineage as
	// recoverable.
	Expanded bool `json:"expanded,omitempty"`
	Active   bool `json:"active"`
}

// BlockCoverage is one block's fold-coverage evidence from the last pass
// (billion-context FoldBlockCoverage, METADATA_FOLD_COVERAGE).
//
// Present counts covered ids observed verbatim on the wire, Reanchored counts
// covered ids reclaimed onto churned bytes (still spared — honest coverage), and
// Total is the block's real-history coverage when recorded. EverPresent latches
// once any covered id was observed present-or-reclaimed, which distinguishes
// verified loss from structural absence (hosts that never re-send raw
// originals). ZombieStreak counts consecutive passes where a strict majority of
// the block's covered ids was absent.
type BlockCoverage struct {
	Present      int  `json:"p,omitempty"`
	Reanchored   int  `json:"r,omitempty"`
	Total        int  `json:"t,omitempty"`
	EverPresent  bool `json:"e,omitempty"`
	ZombieStreak int  `json:"z,omitempty"`
}

// Transcript is the server-side canonical copy of the conversation rows
// (billion-context's unified transcript). It is the snapshot-render authority:
// once a row exists, the outbound bytes for it never change, and fold-time ids
// survive client id re-mints. Rows are bounded by a byte budget; rows covered by
// an active block are never trimmed.
type Transcript struct {
	Messages []Message `json:"messages,omitempty"`
	// Rows and Dropped are observability counters: live rows and rows trimmed
	// out of the window so far.
	Rows    int `json:"rows,omitempty"`
	Dropped int `json:"dropped,omitempty"`
	// Digest covers the row identities, so a snapshot can be verified and
	// byte-stability regressions are detectable.
	Digest    string `json:"digest,omitempty"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
	// InputTokens is the last upstream input_tokens measured against this
	// transcript (billion-context session.stats.lastInputTokens). It is kept
	// alongside the snapshot so the render and the meter agree.
	InputTokens int64 `json:"input_tokens,omitempty"`
	// Epoch counts append batches. Each row's MetaMessageIndex is rewritten to
	// epoch*stride+request-index, so rows from different requests can never be
	// grouped into one outbound wire message and a row's grouping is stable.
	Epoch int `json:"epoch,omitempty"`
}

// DriftState is the persisted fold-drift episode state
// (billion-context foldDriftStreak / foldDriftSince / foldDriftEscalated and the
// one-per-episode note latches of #2193/#3641/#3724).
type DriftState struct {
	Streak              int      `json:"streak,omitempty"`
	Since               int64    `json:"since,omitempty"`
	Escalated           bool     `json:"escalated,omitempty"`
	EpochConfirmPending bool     `json:"epoch_confirm_pending,omitempty"`
	EpisodeOrder        []string `json:"episode_order,omitempty"`
	ShapeNoted          bool     `json:"shape_noted,omitempty"`
	TruncationNoted     bool     `json:"truncation_noted,omitempty"`
	TailTruncationNoted bool     `json:"tail_truncation_noted,omitempty"`
	MajorityLossNoted   bool     `json:"majority_loss_noted,omitempty"`
}

// ReconcileSummary is the content-free record of one reconciliation pass.
type ReconcileSummary struct {
	Kind      string `json:"kind,omitempty"`
	Expected  int    `json:"expected,omitempty"`
	Matched   int    `json:"matched,omitempty"`
	Missing   int    `json:"missing,omitempty"`
	Claims    int    `json:"claims,omitempty"`
	Unmatched int    `json:"unmatched,omitempty"`
	Reaped    int    `json:"reaped,omitempty"`
	At        int64  `json:"at,omitempty"`
}

// RewriteDetection is the outcome of detectUnannouncedHistoryRewrite
// (billion-context RewriteDetection): a silent client history rewrite has no
// /compact request for the announced-boundary machinery to key off, so the
// pre-turn ref-map overlap ratio is the signal.
type RewriteDetection struct {
	Detected      bool `json:"detected,omitempty"`
	KnownBefore   int  `json:"known_before,omitempty"`
	IncomingTotal int  `json:"incoming_total,omitempty"`
	KnownIncoming int  `json:"known_incoming,omitempty"`
	// ChurnExplained reports that this pass's fold reconciliation found EVERY
	// covered id on the wire (present or re-anchored, zero unmatched) — the
	// ratio collapse is sanctioned id churn, not a client rewrite.
	ChurnExplained bool `json:"churn_explained,omitempty"`
}

// Lineage is the persisted fold-reconciliation bookkeeping. It is additive
// session state: older blobs decode to the zero value and simply reconcile from
// scratch on the first turn.
type Lineage struct {
	// Order is the previous pass's wire order (the alignment backbone); it is
	// trimmed from the head beyond the window.
	Order []string `json:"order,omitempty"`
	// Positions is the positional identity copy, aligned 1:1 with Order
	// (billion-context foldPositions, #2480).
	Positions []string `json:"positions,omitempty"`
	// Coverage is the per-block coverage evidence of the last pass.
	Coverage map[string]BlockCoverage `json:"coverage,omitempty"`
	// Drift is the fold-drift episode state.
	Drift DriftState `json:"drift,omitempty"`
	// ExpectedRebase records covered ids a host legitimately retired
	// (billion-context METADATA_EXPECTED_REBASE); ids in this record are
	// excluded from drift accounting.
	ExpectedRebase map[string]string `json:"expected_rebase,omitempty"`
	// OrphanStreak counts consecutive passes with zero covered ids present in
	// the visible view, per block (billion-context orphan-gc).
	OrphanStreak map[string]int `json:"orphan_streak,omitempty"`
	// LastReconcile and LastRewrite are the last pass' outcomes.
	LastReconcile *ReconcileSummary `json:"last_reconcile,omitempty"`
	LastRewrite   *RewriteDetection `json:"last_rewrite,omitempty"`
}

// CompactionBoundary is one client-side compaction boundary
// (billion-context metadata.compactionBoundary / nativeCompactionBoundary).
type CompactionBoundary struct {
	At int64 `json:"at,omitempty"`
	// Pending marks an announced boundary whose archive step has not run yet.
	Pending bool `json:"pending,omitempty"`
	// PendingRebase marks a native compaction that still has to reset the
	// compression state.
	PendingRebase  bool     `json:"pending_rebase,omitempty"`
	Reason         string   `json:"reason,omitempty"`
	RebasedAt      int64    `json:"rebased_at,omitempty"`
	ArchivedAt     int64    `json:"archived_at,omitempty"`
	ArchivedBlocks []string `json:"archived_blocks,omitempty"`
}

// ArchiveEntry records a block archived by a compaction boundary
// (billion-context metadata.preCompactionArchive).
type ArchiveEntry struct {
	At     int64  `json:"at,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// RefMap is the bidirectional raw-key <-> ref map. It is append-only during a
// session: a key keeps its reference forever, and a reference is never reused.
type RefMap struct {
	ByRaw map[string]string `json:"by_raw"`
	ByRef map[string]string `json:"by_ref"`
}

// Usage sources recorded on UsageMeter.InputSource. The upstream's own
// input_tokens is always preferred over a local estimate; "estimate" exists
// only for upstreams that never report usage.
const (
	UsageSourceUpstream = "usage"
	UsageSourceEstimate = "estimate"
)

// UsageMeter is the cross-turn token meter persisted with the session.
//
// It is host-managed session metadata: the kernel never interprets it. The
// engine persists the upstream's reported input_tokens after settlement so the
// NEXT turn's nudge/compression decision sizes on a real measurement instead of
// a local tokenizer estimate (billion-context effectiveTokenCount). Estimates
// undercount CJK text several-fold and never trigger compression for Chinese
// sessions, which is why the measured number always wins.
type UsageMeter struct {
	// InputTokens is the upstream-reported input_tokens of the last settled
	// turn. Zero means "not measured yet" (the first turn of a session).
	InputTokens int64 `json:"input_tokens,omitempty"`
	// InputSource is UsageSourceUpstream when InputTokens came from an upstream
	// usage report, empty when no usage-grade baseline exists yet.
	InputSource string `json:"input_source,omitempty"`
	// LocalEstimate is the previous turn's locally measured outbound payload.
	// It is the no-usage fallback only: upstreams that never report usage
	// (ChatGPT-login backends) would otherwise feed 0 to the nudge forever.
	LocalEstimate int64 `json:"local_estimate,omitempty"`
	// CacheReadTokens and CacheWriteTokens are the last reported cache
	// components. Observability only.
	CacheReadTokens  int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
}

// SystemAnchor is the sticky head-system anchor of one wire surface
// (billion-context #1085).
//
// Clients embed ambient instructions (AGENTS.md and friends) in the HEAD of
// every request. When those files change mid-session the head bytes change and
// the provider's prefix cache misses the ENTIRE conversation. The first-seen
// head text becomes a sticky anchor forwarded byte-stably; each localized
// change appends one trailing note carrying a compact line diff against the
// version in effect so far. Anchors are wire-ephemeral: the notes are
// re-injected from session state every turn and never enter the fold space.
type SystemAnchor struct {
	// Anchor is the first-seen (or deliberately replaced) head text forwarded
	// to the upstream.
	Anchor string `json:"anchor,omitempty"`
	// LastSeen is the most recent client head text observed, used as the diff
	// base for the next note.
	LastSeen string `json:"last_seen,omitempty"`
	// Notes are the pending trailing diff notes, oldest first.
	Notes []string `json:"notes,omitempty"`
}

// NudgeState tracks the growth-gated nudge cadence. All token marks are
// low-water marks: they may ride down with the observed context, never up.
//
// The trigger/economics fields (everything after Anchors) are the ported
// billion-context state (kernel/src/types.ts nudge state +
// src/session-self-heal.ts + src/nudge-decide.ts). They are additive and carry
// omitempty, so a schema-v2 state decodes into a valid zero-valued v3 state.
type NudgeState struct {
	LastPerMessageNudgeTokens int64             `json:"last_per_message_nudge_tokens,omitempty"`
	LastNudgeShownTokens      int64             `json:"last_nudge_shown_tokens,omitempty"`
	BaselineTokens            int64             `json:"baseline_tokens,omitempty"`
	LastCompressionAt         int64             `json:"last_compression_at,omitempty"`
	LastCompressionTokens     int64             `json:"last_compression_tokens,omitempty"`
	Anchors                   map[string]string `json:"anchors"`

	// LastCompressionBaselineTokens is the token count observed on the turn a
	// fold was applied. It is the growth reference the tool-loop re-fold guard
	// measures against (billion-context resetNudgeBaseline: the next turn
	// re-establishes the baseline at the post-fold size; this field remembers
	// the pre-fold meter so the same history cannot be folded twice).
	LastCompressionBaselineTokens int64 `json:"last_compression_baseline_tokens,omitempty"`
	// LastCompressionSummaryTokens is sigma: the summary tokens the last fold
	// wrote. Recorded for the cache-economics report.
	LastCompressionSummaryTokens int64 `json:"last_compression_summary_tokens,omitempty"`
	// LastCompressionTurn is the session turn epoch of the last successful
	// fold. Cooldown turns are measured from here.
	LastCompressionTurn int64 `json:"last_compression_turn,omitempty"`
	// TurnIndex is the monotonic prepared-turn counter used by the idle and
	// cooldown windows (billion-context session turn epoch).
	TurnIndex int64 `json:"turn_index,omitempty"`
	// IdleRounds counts consecutive prepared turns that carried a nudge but
	// landed no fold (billion-context SELF_HEAL_WINDOW idleStreak).
	IdleRounds int `json:"idle_rounds,omitempty"`
	// ConsecutiveDecisionFailures is the nudge-decision failure ladder counter
	// (billion-context metadata.nudgeDecideFails /
	// DECIDE_FALLBACK_THRESHOLD).
	ConsecutiveDecisionFailures int `json:"consecutive_decision_failures,omitempty"`
	// SelfHealSuppressed latches nudge suppression after IdleRounds reaches the
	// configured window (billion-context nudgeSuppressed).
	SelfHealSuppressed bool `json:"self_heal_suppressed,omitempty"`
	// SelfHealSince is the unix-second time the suppression armed. It bounds
	// the latch (SELF_HEAL_SUPPRESS_CAP_MS, #3004).
	SelfHealSince int64 `json:"self_heal_since,omitempty"`
	// SelfHealReason is the stable detection code ("nudge-idle").
	SelfHealReason string `json:"self_heal_reason,omitempty"`
	// LastCacheReadTokens is the cache_read component of the previous settled
	// upstream turn, persisted for the cache-economics gate.
	LastCacheReadTokens int64 `json:"last_cache_read_tokens,omitempty"`
	// LastCacheReadAt is the unix-second time that measurement was recorded.
	LastCacheReadAt int64 `json:"last_cache_read_at,omitempty"`
}

// State is the durable session state. It is plain data and JSON-safe.
type State struct {
	SessionID     string     `json:"session_id,omitempty"`
	Blocks        []Block    `json:"blocks"`
	Refs          RefMap     `json:"refs"`
	Nudge         NudgeState `json:"nudge"`
	Stats         Stats      `json:"stats"`
	NextBlockID   int        `json:"next_block_id,omitempty"`
	NextRunID     int        `json:"next_run_id,omitempty"`
	SchemaVersion int        `json:"schema_version,omitempty"`

	// Usage is the cross-turn token meter (see UsageMeter). Nil until the first
	// settlement or prepare records a value.
	Usage *UsageMeter `json:"usage,omitempty"`
	// SystemAnchors holds the sticky head-system anchors keyed by wire surface
	// ("anthropic"). Host-managed metadata; the kernel never reads it.
	SystemAnchors map[string]SystemAnchor `json:"system_anchors,omitempty"`
	// CacheMarks are the stable message keys that carry an Anthropic
	// cache_control breakpoint (billion-context #1637). The list is cumulative:
	// a marked message stays marked because removing a mid-history marker would
	// mutate that element's bytes and break the byte prefix exactly there.
	// Entries are retired only when the covered message leaves the view.
	CacheMarks []string `json:"cache_marks,omitempty"`

	// LastComposition and LastRanges are view snapshots written by
	// ProcessTurn. Status has no message list in its contract signature, so
	// these snapshots let it report the composition and compressible ranges
	// observed on the turn that produced this state. They are advisory only
	// and carry omitempty so older persisted states remain readable.
	LastComposition map[string]int64 `json:"last_composition,omitempty"`
	LastRanges      []RangeStat      `json:"last_ranges"`

	// Transcript is the server-side canonical conversation snapshot used by the
	// snapshot render (billion-context unified transcript / #3756). Nil until a
	// turn records one.
	Transcript *Transcript `json:"transcript,omitempty"`
	// FoldSeam is the content-free prefix fingerprint of the request that
	// MATERIALIZED the most recent fold (billion-context prepare-anthropic.ts /
	// loop/cache-control.ts). The next prepared turn compares its own rendered
	// body against it and records the first divergence (system/tools heads are
	// hashed separately; message entries carry short hashes, roles and byte
	// sizes — never prompt content). It is consumed by that comparison and then
	// cleared, so it never accumulates.
	FoldSeam *FoldSeam `json:"fold_seam,omitempty"`
	// Lineage is the fold-reconciliation bookkeeping (order backbone,
	// positional identity copy, per-block coverage evidence, drift episode).
	Lineage Lineage `json:"lineage,omitempty"`
	// Compaction is the announced (client /compact) compaction boundary
	// awaiting its archive step.
	Compaction *CompactionBoundary `json:"compaction,omitempty"`
	// NativeCompaction is the detected client-native compaction boundary
	// awaiting its rebase.
	NativeCompaction *CompactionBoundary `json:"native_compaction,omitempty"`
	// PreCompactionArchive records every block archived by a boundary, so a
	// later decompress can name why the content is gone.
	PreCompactionArchive map[string]ArchiveEntry `json:"pre_compaction_archive,omitempty"`
	// DeadRefs tombstones refs freed by an archive prune, numerically sorted
	// (billion-context state.deadRefs, #3302). A citation of a dead ref is
	// classified as "content gone" rather than "typo".
	DeadRefs []string `json:"dead_refs,omitempty"`
}

// Stats is lifetime counter data. TokensCompressed counts source tokens folded
// into summaries (not summary tokens).
type Stats struct {
	TokensCompressed   int64 `json:"tokens_compressed"`
	CompressionCount   int64 `json:"compression_count"`
	FailedCompressions int64 `json:"failed_compressions"`
}

// FoldSeam is the content-free prefix fingerprint of one rendered main body.
// The engine stores it when a fold materializes and compares the next prepared
// turn against it, so a real run can report "the fold round and the reuse turn
// first differ at message N (role R, A/B bytes)" without logging prompt text.
type FoldSeam struct {
	Protocol string `json:"protocol,omitempty"`
	// SystemHash/ToolsHash hash the rendered head; EmptyHash ("-") marks an
	// absent field.
	SystemHash string `json:"system_hash,omitempty"`
	ToolsHash  string `json:"tools_hash,omitempty"`
	// StablePrefixHash covers system + tools + the messages before the first
	// wire-ephemeral note / fold anchor.
	StablePrefixHash string `json:"stable_prefix_hash,omitempty"`
	FullHash         string `json:"full_hash,omitempty"`
	StableMessages   int    `json:"stable_messages,omitempty"`
	// MessageHashes/Roles/Bytes describe every rendered message in order
	// (short hashes, wire role, raw JSON size).
	MessageHashes []string `json:"message_hashes,omitempty"`
	MessageRoles  []string `json:"message_roles,omitempty"`
	MessageBytes  []int    `json:"message_bytes,omitempty"`
	// CacheMarkPositions are the message indexes carrying a cache_control
	// breakpoint in the fold round.
	CacheMarkPositions []int `json:"cache_mark_positions,omitempty"`
	// Turn is the fold round's session turn index (audit only).
	Turn int64 `json:"turn,omitempty"`
}

// Config is the core's own configuration. Adapters merge their layered config
// into this shape before calling.
type Config struct {
	Enabled        bool  `json:"enabled"`
	MinInputTokens int64 `json:"min_input_tokens"`
	MaxInputTokens int64 `json:"max_input_tokens"`
	ContextWindow  int64 `json:"context_window"`
	// GrowthFloorTokens is the floor of the adaptive growth STEP (billion-
	// context nudge.growthFloor, default 50000):
	// step = min(GrowthCapTokens, max(GrowthFloorTokens, round(window×GrowthRatio))).
	GrowthFloorTokens int64 `json:"growth_floor_tokens"`
	// GrowthEffectiveFloor is billion-context nudge.minGrowthRatio (0.45): the
	// effective floor is max(MinGrowthFloorTokens, round(step×GrowthEffectiveFloor)).
	// Zero keeps the legacy "effective floor equals the step" behavior.
	GrowthEffectiveFloor float64 `json:"growth_effective_floor"`
	// FillFloorPct is the deprecated alias of MinContextLimitPct: it is only
	// consulted when MinContextLimitPct is zero. New configuration should set
	// MinContextLimitPct.
	FillFloorPct float64 `json:"fill_floor_pct"`
	// MaxContextLimitPct is the pressure band as a fraction of the window
	// (billion-context nudge.maxContextLimitPct, default 0.75). At or above it
	// the trigger bypasses the growth floor and cadence, gated only on the
	// pending mass clearing MinPressureBenefitTokens.
	MaxContextLimitPct float64 `json:"max_context_limit_pct,omitempty"`
	// EmergencyThresholdPct is the hard wall (nudge.emergencyThresholdPct,
	// default 0.95): over-limit pressure becomes emergency pressure.
	EmergencyThresholdPct float64 `json:"emergency_threshold_pct,omitempty"`
	// MinContextLimitPct is the first-sight usage band (nudge.minContextLimitPct,
	// default 0.45). A session with no baseline may drain its ready mass only
	// when usage reaches it.
	MinContextLimitPct float64 `json:"min_context_limit_pct,omitempty"`
	// MinPressureBenefitTokens is the smallest effective pending mass worth a
	// pressure-band nudge (nudge.minPressureBenefitTokens, default 0 = derive
	// max(5000, round(window×0.01))).
	MinPressureBenefitTokens int64 `json:"min_pressure_benefit_tokens,omitempty"`
	// GrowthCapTokens caps the adaptive growth step (nudge.growthCap, default
	// 50000). Zero disables the cap.
	GrowthCapTokens int64 `json:"growth_cap_tokens,omitempty"`
	// GrowthRatio scales the window into the growth step (nudge.growthRatio,
	// default 0.05). Zero disables the window term.
	GrowthRatio float64 `json:"growth_ratio,omitempty"`
	// MinCompressRangeChars is the smallest range, in CHARACTERS (not tokens),
	// the trigger may count as compressible or preflight may nominate
	// (compress.minCompressRange, default 5000). Zero disables the filter.
	MinCompressRangeChars int64 `json:"min_compress_range_chars,omitempty"`

	PreserveRecentMessages int      `json:"preserve_recent_messages"`
	PreserveRecentTokens   int64    `json:"preserve_recent_tokens"`
	MaxSummaryTokens       int64    `json:"max_summary_tokens"`
	MaxCompressionRatio    float64  `json:"max_compression_ratio"`
	MaxBlocks              int      `json:"max_blocks"`
	PromotionThreshold     int      `json:"promotion_threshold"`
	Tier2TriggerTokens     int64    `json:"tier2_trigger_tokens"`
	Tier3TriggerTokens     int64    `json:"tier3_trigger_tokens"`
	ProtectedTools         []string `json:"protected_tools,omitempty"`
	Timezone               string   `json:"timezone,omitempty"`

	// MinGrowthFloorTokens is the lower clamp of the adaptive growth floor
	// (billion-context nudge.minGrowthFloor, default 20000). The effective
	// floor is max(MinGrowthFloorTokens, round(step×GrowthEffectiveFloor))
	// where step is the adaptive growth step.
	MinGrowthFloorTokens int64 `json:"min_growth_floor_tokens,omitempty"`
	// IdleSuppressRounds is the consecutive nudge-without-fold window after
	// which the nudge channel is suppressed (billion-context SELF_HEAL_WINDOW,
	// default 5). Zero disables the idle latch.
	IdleSuppressRounds int `json:"idle_suppress_rounds,omitempty"`
	// IdleSuppressCapSeconds bounds the suppression latch (billion-context
	// SELF_HEAL_SUPPRESS_CAP_MS, default 600s). Zero keeps it unbounded.
	IdleSuppressCapSeconds int64 `json:"idle_suppress_cap_seconds,omitempty"`
	// CooldownTurns suppresses a new arm for this many prepared turns after a
	// successful fold. Zero keeps the growth baseline as the only cooldown.
	CooldownTurns int64 `json:"cooldown_turns,omitempty"`

	// TranscriptMaxMessages and TranscriptMaxBytes bound the persisted
	// server-side transcript window (see Transcript). Zero selects the
	// package defaults; rows covered by an active block are never trimmed.
	TranscriptMaxMessages int   `json:"transcript_max_messages,omitempty"`
	TranscriptMaxBytes    int64 `json:"transcript_max_bytes,omitempty"`
}

// Range is a model-produced compression request: replace the messages between
// StartRef and EndRef with Summary.
type Range struct {
	StartRef string `json:"start_ref"`
	EndRef   string `json:"end_ref"`
	Summary  string `json:"summary"`
	Topic    string `json:"topic,omitempty"`
}

// Nudge is the decision handed to the adapter. The adapter renders it into its
// native system/user message; the core deliberately does not inject one.
type Nudge struct {
	ShouldInject       bool            `json:"should_inject"`
	Reason             string          `json:"reason,omitempty"`
	CompressibleRanges []RangeStat     `json:"compressible_ranges,omitempty"`
	ContextUsage       float64         `json:"context_usage"`
	Trigger            TriggerDecision `json:"trigger,omitempty"`
}

// TriggerDecision is the content-free diagnostics of the trigger gate that
// decides whether this turn may arm the nudge/decision at all. It ports
// billion-context decideNudge's growth/fill reasoning plus the session self-heal
// idle latch and the decision-fallback ladder. ShouldInject on the enclosing
// Nudge is the armed bit; every field here is additive telemetry.
type TriggerDecision struct {
	// Armed mirrors Nudge.ShouldInject.
	Armed bool `json:"armed,omitempty"`
	// Reason is the stable decision code (armed or skipped).
	Reason string `json:"reason,omitempty"`
	// GrowthTokens is tokenCount - growth baseline.
	GrowthTokens int64 `json:"growth_tokens,omitempty"`
	// BaselineTokens is the growth reference used for GrowthTokens.
	BaselineTokens int64 `json:"baseline_tokens,omitempty"`
	// GrowthFloorTokens is the effective floor GrowthTokens must reach.
	GrowthFloorTokens int64 `json:"growth_floor_tokens,omitempty"`
	// GrowthStepTokens is the adaptive growth step the tier-1 pending mass
	// must reach (billion-context nudgeGrowthTokens).
	GrowthStepTokens int64 `json:"growth_step_tokens,omitempty"`
	// PendingTokens is the raw compressible mass the fold could reclaim.
	PendingTokens int64 `json:"pending_tokens,omitempty"`
	// EffectivePendingTokens is PendingTokens restricted to ranges whose real
	// character count clears MinCompressRangeChars: the mass the ladder
	// actually measures.
	EffectivePendingTokens int64 `json:"effective_pending_tokens,omitempty"`
	// MinPressureBenefitTokens is the effective-pending floor a pressure-band
	// nudge must clear (derived when the config value is zero).
	MinPressureBenefitTokens int64 `json:"min_pressure_benefit_tokens,omitempty"`
	// Pressure reports usage at or above MaxContextLimitPct.
	Pressure bool `json:"pressure,omitempty"`
	// Emergency reports usage at or above EmergencyThresholdPct.
	Emergency bool `json:"emergency,omitempty"`
	// IdleRounds is the consecutive nudge-without-fold streak.
	IdleRounds int `json:"idle_rounds,omitempty"`
	// IdleThreshold is the configured suppression window.
	IdleThreshold int `json:"idle_threshold,omitempty"`
	// SelfHealSuppressed reports the idle latch.
	SelfHealSuppressed bool `json:"self_heal_suppressed,omitempty"`
	// CooldownTurns is the remaining post-fold cooldown (0 when none).
	CooldownTurns int64 `json:"cooldown_turns,omitempty"`
	// FirstSight reports the first-sight backlog drain (a session that arrived
	// with ready mass and has never folded).
	FirstSight bool `json:"first_sight,omitempty"`
	// DecisionLadder is "try" or "fallback" (consecutive decision failures at
	// or above the threshold).
	DecisionLadder string `json:"decision_ladder,omitempty"`
}

// Trigger reasons. Stable identifiers for logs and tests.
const (
	TriggerReasonArmed            = "growth_floor_met"
	TriggerReasonFirstSight       = "first_sight_mass"
	TriggerReasonPressure         = "pressure_over_limit"
	TriggerReasonEmergency        = "pressure_emergency"
	TriggerReasonDecisionFallback = "decision_fallback"
	TriggerReasonDisabled         = "compression_disabled"
	TriggerReasonNoWindow         = "no_context_window"
	// TriggerReasonBelowFill is kept for compatibility with persisted/logged
	// reason strings. The current ladder expresses the 45% band as the
	// first-sight requirement instead of a global fill floor.
	TriggerReasonBelowFill = "below_fill_floor"
	TriggerReasonNoRanges  = "no_compressible_range"
	TriggerReasonNoPending = "no_compressible_tokens"
	// TriggerReasonBelowMinRange reports ranges that exist but are all below
	// MinCompressRangeChars.
	TriggerReasonBelowMinRange = "below_min_compress_range"
	// TriggerReasonBelowPressureBenefit reports pressure-band usage whose
	// effective pending is below MinPressureBenefitTokens.
	TriggerReasonBelowPressureBenefit = "below_min_pressure_benefit"
	// TriggerReasonBelowGrowthPending reports enough growth but a tier-1 mass
	// below the adaptive growth step.
	TriggerReasonBelowGrowthPending = "below_growth_step"
	TriggerReasonIdleSuppressed     = "self_heal_suppressed"
	TriggerReasonCooldown           = "compression_cooldown"
	TriggerReasonNoGrowth           = "no_growth_since_baseline"
)

// RangeStat describes one candidate range without exposing the context fill
// ratio to the model.
type RangeStat struct {
	StartRef string `json:"start_ref"`
	EndRef   string `json:"end_ref"`
	Tokens   int64  `json:"tokens"`
	// Chars is the range's raw character count (the unit of
	// MinCompressRangeChars). Zero means "unknown/legacy": the range is not
	// filtered by the character floor.
	Chars     int64   `json:"chars,omitempty"`
	Messages  int     `json:"messages"`
	ToolRatio float64 `json:"tool_ratio"`
}

// ProcessResult is the outcome of one ProcessTurn call.
type ProcessResult struct {
	Messages []Message `json:"messages"`
	State    State     `json:"state"`
	Nudge    *Nudge    `json:"nudge,omitempty"`
	Dropped  []string  `json:"dropped,omitempty"`
}

// ApplyResult reports what an ApplyCompression call committed.
type ApplyResult struct {
	BlocksCreated    int      `json:"blocks_created"`
	TokensCompressed int64    `json:"tokens_compressed"`
	Errors           []string `json:"errors,omitempty"`
}

// SearchHit is one ranked search result. BlockID is set for block summaries
// and for messages owned by an active block.
type SearchHit struct {
	BlockID string  `json:"block_id,omitempty"`
	Ref     string  `json:"ref,omitempty"`
	Snippet string  `json:"snippet,omitempty"`
	Score   float64 `json:"score"`
}

// StatusReport is the composition snapshot returned by Status.
type StatusReport struct {
	TokenCount         int64            `json:"token_count"`
	Composition        map[string]int64 `json:"composition"`
	ActiveBlocks       []Block          `json:"active_blocks,omitempty"`
	CompressibleRanges []RangeStat      `json:"compressible_ranges,omitempty"`
}

// Core is the contract surface used by the engine and wire adapters.
type Core interface {
	ProcessTurn(messages []Message, state State, cfg Config, tokenCount int64) ProcessResult
	ApplyCompression(ranges []Range, messages []Message, state State, cfg Config) (State, ApplyResult, error)
	ResolveBoundaries(startRef, endRef string, messages []Message, state State) (start, end int, err error)
	Decompress(blockID string, state State) (*Block, []string, error)
	Search(query string, state State, messages []Message) []SearchHit
	Status(state State, tokenCount int64, cfg Config) StatusReport
	DecideNudge(state State, tokenCount int64, cfg Config, ranges []RangeStat) Nudge
}

// Kernel is the stateless implementation of Core.
type Kernel struct{}

// New returns a Core implementation. The kernel holds no state.
func New() *Kernel { return &Kernel{} }

// NewCore is an alias for New, kept for callers that prefer an explicit name.
func NewCore() *Kernel { return &Kernel{} }

var _ Core = (*Kernel)(nil)

// DefaultConfig returns production-sane defaults. They are the billion-context
// decideNudge bands: pressure at 75% of the window, hard wall at 95%, a 45%
// first-sight band, a 50000-token growth step (5% of the window, floored at
// 50000 and capped at 50000) with an effective floor of
// max(20000, 0.45×step) = 22500, a 5000-character minimum range, and no input
// floor (eligibility is the engine's job; the trigger ladder above decides).
func DefaultConfig() Config {
	return Config{
		Enabled:                  true,
		MinInputTokens:           0,
		MaxInputTokens:           0,
		ContextWindow:            200000,
		GrowthFloorTokens:        50000,
		GrowthCapTokens:          50000,
		GrowthRatio:              0.05,
		GrowthEffectiveFloor:     0.45,
		MinGrowthFloorTokens:     DefaultMinGrowthFloorTokens,
		MaxContextLimitPct:       DefaultMaxContextLimitPct,
		EmergencyThresholdPct:    DefaultEmergencyThresholdPct,
		MinContextLimitPct:       DefaultMinContextLimitPct,
		MinPressureBenefitTokens: 0,
		MinCompressRangeChars:    DefaultMinCompressRangeChars,
		FillFloorPct:             DefaultMinContextLimitPct,
		PreserveRecentMessages:   5,
		PreserveRecentTokens:     5000,
		MaxSummaryTokens:         2000,
		MaxCompressionRatio:      0.5,
		MaxBlocks:                200,
		PromotionThreshold:       3,
		Tier2TriggerTokens:       100000,
		Tier3TriggerTokens:       200000,
		IdleSuppressRounds:       DefaultIdleSuppressRounds,
		IdleSuppressCapSeconds:   DefaultIdleSuppressCapSeconds,
		CooldownTurns:            0,
	}
}

// ValidateConfig returns human-readable configuration problems. It never
// mutates the config and never panics.
func ValidateConfig(cfg Config) []string {
	var out []string
	if cfg.ContextWindow < 0 {
		out = append(out, "context_window must be >= 0")
	}
	if cfg.FillFloorPct < 0 || cfg.FillFloorPct > 1 {
		out = append(out, "fill_floor_pct must be in [0, 1]")
	}
	if cfg.MinContextLimitPct < 0 || cfg.MinContextLimitPct > 1 {
		out = append(out, "min_context_limit_pct must be in [0, 1]")
	}
	if cfg.MaxContextLimitPct < 0 || cfg.MaxContextLimitPct > 1 {
		out = append(out, "max_context_limit_pct must be in [0, 1]")
	}
	if cfg.EmergencyThresholdPct < 0 || cfg.EmergencyThresholdPct > 1 {
		out = append(out, "emergency_threshold_pct must be in [0, 1]")
	}
	if cfg.MaxContextLimitPct > 0 && cfg.MinContextLimitPct > 0 && cfg.MinContextLimitPct > cfg.MaxContextLimitPct {
		out = append(out, "min_context_limit_pct must not exceed max_context_limit_pct")
	}
	if cfg.MaxContextLimitPct > 0 && cfg.EmergencyThresholdPct > 0 && cfg.MaxContextLimitPct > cfg.EmergencyThresholdPct {
		out = append(out, "max_context_limit_pct must not exceed emergency_threshold_pct")
	}
	if cfg.MinPressureBenefitTokens < 0 {
		out = append(out, "min_pressure_benefit_tokens must be >= 0")
	}
	if cfg.GrowthCapTokens < 0 {
		out = append(out, "growth_cap_tokens must be >= 0")
	}
	if cfg.GrowthRatio < 0 || cfg.GrowthRatio > 1 {
		out = append(out, "growth_ratio must be in [0, 1]")
	}
	if cfg.MinCompressRangeChars < 0 {
		out = append(out, "min_compress_range_chars must be >= 0")
	}
	if cfg.GrowthEffectiveFloor < 0 || cfg.GrowthEffectiveFloor > 1 {
		out = append(out, "growth_effective_floor must be in [0, 1]")
	}
	if cfg.GrowthFloorTokens < 0 || cfg.MinGrowthFloorTokens < 0 {
		out = append(out, "growth floor tokens must be >= 0")
	}
	if cfg.IdleSuppressRounds < 0 {
		out = append(out, "idle_suppress_rounds must be >= 0")
	}
	if cfg.IdleSuppressCapSeconds < 0 {
		out = append(out, "idle_suppress_cap_seconds must be >= 0")
	}
	if cfg.CooldownTurns < 0 {
		out = append(out, "cooldown_turns must be >= 0")
	}
	if cfg.MaxCompressionRatio < 0 {
		out = append(out, "max_compression_ratio must be >= 0")
	}
	if cfg.PreserveRecentMessages < 0 {
		out = append(out, "preserve_recent_messages must be >= 0")
	}
	if cfg.PreserveRecentTokens < 0 {
		out = append(out, "preserve_recent_tokens must be >= 0")
	}
	if cfg.PromotionThreshold < 0 {
		out = append(out, "promotion_threshold must be >= 0")
	}
	if cfg.Tier2TriggerTokens < 0 || cfg.Tier3TriggerTokens < 0 {
		out = append(out, "tier trigger tokens must be >= 0")
	}
	return out
}
