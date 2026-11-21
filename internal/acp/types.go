package acp

import "encoding/json"

// MessageRole mirrors MessageRole in kernel/src/types.ts.
type MessageRole string

const (
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
	RoleSystem    MessageRole = "system"
	RoleTool      MessageRole = "tool"
)

// MessageContentType mirrors MessageContentType in kernel/src/types.ts.
type MessageContentType string

const (
	ContentTypeText       MessageContentType = "text"
	ContentTypeToolCall   MessageContentType = "tool-call"
	ContentTypeToolResult MessageContentType = "tool-result"
	ContentTypeReasoning  MessageContentType = "reasoning"
)

// Compression tiers. HighestActiveTier returns 0 when no block is active.
const (
	Tier1 = 1
	Tier2 = 2
	Tier3 = 3
)

// BlockGeneration mirrors BlockGeneration in kernel/src/types.ts.
type BlockGeneration string

const (
	GenerationYoung BlockGeneration = "young"
	GenerationOld   BlockGeneration = "old"
)

// CoreMessage is the portable message unit the kernel operates on
// (kernel/src/types.ts CoreMessage).
//
// Optional TS fields are pointers so absence survives a JSON round trip.
// WireIndex has no TS type declaration: the wire codecs attach it to the
// object dynamically (#3642). It is a process-local sidecar, never serialized.
type CoreMessage struct {
	ID               string             `json:"id"`
	Role             MessageRole        `json:"role"`
	ContentType      MessageContentType `json:"contentType"`
	Text             *string            `json:"text,omitempty"`
	ToolName         *string            `json:"toolName,omitempty"`
	ToolCallID       *string            `json:"toolCallId,omitempty"`
	ThinkingTokens   *int               `json:"thinkingTokens,omitempty"`
	SummaryOfBlockID *string            `json:"summaryOfBlockId,omitempty"`
	LedgerSeq        *int               `json:"ledgerSeq,omitempty"`
	TS               *int64             `json:"ts,omitempty"`
	WireIndex        *int               `json:"-"`

	// Wire-sidecar payload fields. Upstream declares them structurally at the
	// consumption sites (protected.ts/media-refs.ts MediaSidecar) rather than
	// on CoreMessage: hosts attach them to the message object after wire
	// decoding. Go needs concrete fields to reach the same predicates. They are
	// absent from the kernel's persisted state, so nil always marshals as
	// absent and existing fixtures are unaffected.
	ImageBase64          *string `json:"imageBase64,omitempty"`
	RawOpenAIContent     any     `json:"rawOpenaiContent,omitempty"`
	RawOpenAIContentPart []any   `json:"rawOpenaiContentParts,omitempty"`
	RawAnthropicBlock    any     `json:"rawAnthropicBlock,omitempty"`
	RawAnthropicMessage  any     `json:"rawAnthropicMessage,omitempty"`
	RawOpenAIMessage     any     `json:"rawOpenaiMessage,omitempty"`
	RawResponsesItem     any     `json:"rawResponsesItem,omitempty"`
	RawGoogleParts       []any   `json:"rawGoogleParts,omitempty"`

	// Remaining BiliMessage wire sidecars (kernel/src/wire/bili-message.ts).
	// Optional upstream: nil means the field was absent, so a JSON round trip
	// keeps absence (a blank and an absent reasoning_content are different
	// requests for strict-echo thinking models).
	ImagePart              *bool   `json:"imagePart,omitempty"`
	ThinkingSignature      *string `json:"thinkingSignature,omitempty"`
	GoogleThoughtSignature *string `json:"googleThoughtSignature,omitempty"`
	ReasoningContent       *string `json:"reasoningContent,omitempty"`
	ReasoningPresent       *bool   `json:"reasoningPresent,omitempty"`
	ToolIsError            *bool   `json:"toolIsError,omitempty"`
	OriginalRole           *string `json:"originalRole,omitempty"`
	ImageMediaType         *string `json:"imageMediaType,omitempty"`
}

// EmergencyTruncateLatchEntry is one #3939-③ emergency-truncation latch entry
// (kernel/src/types.ts EmergencyTruncateLatchEntry).
type EmergencyTruncateLatchEntry struct {
	Ref  string `json:"ref"`
	Text string `json:"text"`
}

// ViewLatchEntry is one #3939-⑤ fold-gated view latch entry
// (kernel/src/types.ts ViewLatchEntry). Text is null when the source bytes
// stand (passthrough).
type ViewLatchEntry struct {
	Text   *string `json:"text"`
	Hidden *bool   `json:"hidden,omitempty"`
}

// AbsorbRecord is one instant tool-result absorption record
// (kernel/src/types.ts AbsorbRecord).
type AbsorbRecord struct {
	ToolCallID      string  `json:"toolCallId"`
	CallMessageID   string  `json:"callMessageId"`
	ResultMessageID string  `json:"resultMessageId"`
	AbsorbCallID    *string `json:"absorbCallId,omitempty"`
	Summary         string  `json:"summary"`
	TokensReclaimed int     `json:"tokensReclaimed"`
	CreatedAt       int64   `json:"createdAt"`
}

// RuleRecord is one persistent acp_rule reminder
// (kernel/src/types.ts RuleRecord).
type RuleRecord struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// CompressionBlock is a compressed conversation section
// (kernel/src/types.ts CompressionBlock).
type CompressionBlock struct {
	BlockID             string          `json:"blockId"`
	RunID               string          `json:"runId"`
	Tier                int             `json:"tier"`
	Topic               *string         `json:"topic,omitempty"`
	Summary             string          `json:"summary"`
	DirectMessageIDs    []string        `json:"directMessageIds"`
	EffectiveMessageIDs []string        `json:"effectiveMessageIds"`
	DirectBlockIDs      []string        `json:"directBlockIds"`
	CompressedTokens    int             `json:"compressedTokens"`
	CreatedAt           int64           `json:"createdAt"`
	SurvivedCount       int             `json:"survivedCount"`
	Generation          BlockGeneration `json:"generation"`
	Active              bool            `json:"active"`
	Expanded            *bool           `json:"expanded,omitempty"`
	RestoredInline      *bool           `json:"restoredInline,omitempty"`
	Retired             *bool           `json:"retired,omitempty"`
	PreviousSummary     *string         `json:"previousSummary,omitempty"`
	RewrittenAt         *int64          `json:"rewrittenAt,omitempty"`
	DurationMs          *int64          `json:"durationMs,omitempty"`
	CompressCallID      *string         `json:"compressCallId,omitempty"`
	StartRef            *string         `json:"startRef,omitempty"`
	EndRef              *string         `json:"endRef,omitempty"`
	// StartSeq/EndSeq are the block's unified-ledger coverage interval.
	// Pointers are required: absent means "no claim", while [0,0] is a real
	// claim on seq 0 (see coveredSeqIntervals).
	StartSeq *int `json:"startSeq,omitempty"`
	EndSeq   *int `json:"endSeq,omitempty"`
}

// BlockSpan is a block's current ref span, pre-resolved for display
// (kernel/src/types.ts BlockSpan).
type BlockSpan struct {
	BlockID  string `json:"blockId"`
	Tier     int    `json:"tier"`
	StartRef string `json:"startRef"`
	EndRef   string `json:"endRef"`
}

// ResolvedSpan is the pointer-returned span of resolveBlockSpan
// (kernel/src/block-map.ts anonymous { startRef, endRef }).
type ResolvedSpan struct {
	StartRef string `json:"startRef"`
	EndRef   string `json:"endRef"`
}

// ResolvedBoundary is the index range produced by toResolvedBoundary
// (kernel/src/types.ts ResolvedBoundary). ProtectedGaps is currently always
// empty upstream; it is carried so callers see the same shape.
type ResolvedBoundary struct {
	StartIndex    int   `json:"startIndex"`
	EndIndex      int   `json:"endIndex"`
	ProtectedGaps []int `json:"protectedGaps"`
}

// MessageRefMap is the forward/reverse message-ref index
// (kernel/src/types.ts MessageRefMap).
type MessageRefMap struct {
	ByRaw map[string]string `json:"byRaw"`
	ByRef map[string]string `json:"byRef"`
}

// NudgeState is the persisted nudge bookkeeping
// (kernel/src/types.ts NudgeState). Token amounts stay float64 to mirror TS
// `number` exactly.
type NudgeState struct {
	LastPerMessageNudgeTokens float64         `json:"lastPerMessageNudgeTokens"`
	LastNudgeShownTokens      float64         `json:"lastNudgeShownTokens"`
	BaselineTokens            float64         `json:"baselineTokens"`
	Anchors                   map[string]any  `json:"anchors"`
	LastShownByTier           map[int]float64 `json:"lastShownByTier"`
	AbsorbedDebt              *float64        `json:"absorbedDebt,omitempty"`
	AbsorbCount               *int            `json:"absorbCount,omitempty"`
	LastT1FirePending         *float64        `json:"lastT1FirePending,omitempty"`
	T1HarvestStall            *bool           `json:"t1HarvestStall,omitempty"`
	EstimateHoldStreak        *int            `json:"estimateHoldStreak,omitempty"`
}

// CompressionStats is the persisted lifetime counter set
// (kernel/src/types.ts CompressionStats). AbsorbedTokens, StoredCount and
// RetrievalCount are optional upstream (absent on pre-feature persisted
// states); at every read site upstream coalesces absence to 0, so plain ints
// are equivalent. They marshal as absent while zero, matching an old blob's
// shape; a decoded zero is indistinguishable from absence at every read site.
type CompressionStats struct {
	TokensCompressed int `json:"tokensCompressed"`
	CompressionCount int `json:"compressionCount"`
	AbsorbedTokens   int `json:"absorbedTokens"`
	StoredCount      int `json:"storedCount"`
	RetrievalCount   int `json:"retrievalCount"`
}

// CompressionState is the persisted per-session compression state
// (kernel/src/types.ts CompressionState).
//
// TimestampsHighWaterRefSeq and NextRuleID are optional upstream; absence is
// read as 0 and 1 respectively. Both map to plain ints: CreateInitialState sets
// NextRuleID=1, and the only high-water read is `?? 0`.
type CompressionState struct {
	Blocks                    []*CompressionBlock           `json:"blocks"`
	MessageRefs               MessageRefMap                 `json:"messageRefs"`
	TokenSnapshot             map[string]int                `json:"tokenSnapshot"`
	Nudge                     NudgeState                    `json:"nudge"`
	Stats                     CompressionStats              `json:"stats"`
	Absorbed                  []AbsorbRecord                `json:"absorbed"`
	TerminalStreak            *int                          `json:"terminalStreak,omitempty"`
	Rules                     []RuleRecord                  `json:"rules"`
	NextRuleID                int                           `json:"nextRuleId,omitempty"`
	HiddenOrphanRefs          []string                      `json:"hiddenOrphanRefs,omitempty"`
	SweptOrphanCallIDs        []string                      `json:"sweptOrphanCallIds,omitempty"`
	PendingOrphanSweepMinRef  *int                          `json:"pendingOrphanSweepMinRef,omitempty"`
	EmergencyTruncateLatch    []EmergencyTruncateLatchEntry `json:"emergencyTruncateLatch,omitempty"`
	RefLedgerAligned          bool                          `json:"refLedgerAligned,omitempty"`
	TimestampsHighWaterRefSeq int                           `json:"timestampsHighWaterRefSeq,omitempty"`
	SuppressMintingOnce       bool                          `json:"suppressMintingOnce,omitempty"`
	RenderDeferredRefs        []string                      `json:"renderDeferredRefs,omitempty"`
	ViewLatches               map[string]ViewLatchEntry     `json:"viewLatches,omitempty"`
	ViewLatchConfigDigest     *string                       `json:"viewLatchConfigDigest,omitempty"`
	DeadRefs                  []string                      `json:"deadRefs,omitempty"`
	TSStamps                  map[string]int64              `json:"tsStamps,omitempty"`
	LastPassIDs               []string                      `json:"lastPassIds,omitempty"`
	NextBlockID               int                           `json:"nextBlockId"`
	NextRunID                 int                           `json:"nextRunId"`
	// CacheSamples is the bounded per-request usage ledger the cache report
	// decomposes (upstream session cache ledger). Host-owned: the kernel never
	// reads it.
	CacheSamples []CacheSample `json:"cacheSamples,omitempty"`
	// FoldEvents is the bounded per-fold ledger (tokens compressed, summary
	// size, divergence point) the cache report attributes re-pay to.
	FoldEvents []FoldEvent `json:"foldEvents,omitempty"`
	// CacheFoldPending indexes the first fold that has not been retired from
	// the cache report's claim window (upstream retires a fold once a warm
	// sample proves the prefix re-cached).
	CacheFoldPending int `json:"cacheFoldPending,omitempty"`
	// LastInputTokens is the last upstream-measured input token count for this
	// session (usage-grade). The host passes it back as the turn's token count
	// so pressure/truncation decisions track what the provider actually saw
	// instead of an estimate of the client's full resend. Zero means unknown.
	LastInputTokens int64 `json:"lastInputTokens,omitempty"`
	// Fold carries host-owned fold-reconciliation bookkeeping (the upstream
	// proxy keeps it in its session record; the kernel never reads it). The
	// gateway persists the legacy-core lineage here so a resent, re-serialized
	// history can be re-anchored onto the existing blocks before the turn
	// pipeline runs. Opaque to the kernel: absent means "no bookkeeping yet".
	Fold json.RawMessage `json:"fold,omitempty"`
	// Transcript carries the server-side canonical transcript (upstream
	// session transcript, the snapshot-render authority). Opaque to the kernel:
	// the host persists and renders it, the kernel only folds the view it
	// receives. Absent means the snapshot lane degrades to the client view.
	Transcript json.RawMessage `json:"transcript,omitempty"`
}

// MarshalJSON mirrors the property-presence rules of the TS state object:
// hiddenOrphanRefs / sweptOrphanCallIds are omitted while undefined but emitted
// as [] when the kernel sets an empty list (createInitialState sets neither;
// the hide-compress-calls node sets hiddenOrphanRefs even when empty). Every
// other optional field keeps its documented omitempty behavior.
func (state CompressionState) MarshalJSON() ([]byte, error) {
	type stateAlias CompressionState
	shadow := struct {
		stateAlias
		HiddenOrphanRefs   *[]string `json:"hiddenOrphanRefs,omitempty"`
		SweptOrphanCallIDs *[]string `json:"sweptOrphanCallIds,omitempty"`
	}{stateAlias: stateAlias(state)}
	if state.HiddenOrphanRefs != nil {
		value := state.HiddenOrphanRefs
		shadow.HiddenOrphanRefs = &value
	}
	if state.SweptOrphanCallIDs != nil {
		value := state.SweptOrphanCallIDs
		shadow.SweptOrphanCallIDs = &value
	}
	return json.Marshal(shadow)
}

// --- Config type surface -------------------------------------------------
//
// These types mirror kernel/src/types.ts so later ports (config.ts, compress,
// recommend) can share one shape. DefaultConfig and ValidateConfig live in
// config.go; MessageFilters and its runtime live in filter.go. Config is not
// serialized by the kernel, so these structs carry no JSON tags.

// NudgeForce is NudgeConfig.Force ("soft" | "strong").
type NudgeForce string

const (
	NudgeForceSoft   NudgeForce = "soft"
	NudgeForceStrong NudgeForce = "strong"
)

// TierGrowthTokens is NudgeConfig.TierGrowthTokens.
type TierGrowthTokens struct {
	T1 *float64
	T2 *float64
	T3 *float64
}

// TierConfig mirrors TierConfig in kernel/src/types.ts.
type TierConfig struct {
	Enabled      bool
	Tier2Trigger int
	Tier3Trigger int
}

// NudgeConfig mirrors NudgeConfig in kernel/src/types.ts.
type NudgeConfig struct {
	MaxContextLimitPct            float64
	MinContextLimitPct            float64
	Frequency                     int
	IterationThreshold            int
	Force                         NudgeForce
	GrowthRatio                   float64
	GrowthFloor                   float64
	GrowthCap                     float64
	MinGrowthFloor                float64
	MinGrowthRatio                float64
	EmergencyThresholdPct         float64
	Tier2GrowthMultiplier         float64
	TierGrowthTokens              *TierGrowthTokens
	MinPressureBenefitTokens      *float64
	RequireUsageSampleForPressure *bool
	MaxEstimateHoldRounds         *int
}

// TruncateConfig mirrors TruncateConfig in kernel/src/types.ts.
type TruncateConfig struct {
	Threshold           float64
	TerminalEscapeAfter *int
}

// CompressValidationConfig mirrors CompressValidationConfig.
type CompressValidationConfig struct {
	MinCompressRange int
	MaxSummaryLength int
	MinSummaryLength int
}

// AbsorbConfig mirrors AbsorbConfig.
type AbsorbConfig struct {
	Enabled             bool
	ToolName            string
	MinToolTokens       int
	ContextThresholdPct float64
	ExcludeTools        []string
	MediaOnly           *bool
}

// BlockOpsConfig mirrors BlockOpsConfig.
type BlockOpsConfig struct {
	Enabled bool
}

// RulesConfig mirrors RulesConfig.
type RulesConfig struct {
	Enabled      *bool
	MaxRules     *int
	MaxRuleChars *int
}

// CrushStrategyOverride mirrors CrushStrategyOverride.
type CrushStrategyOverride struct {
	Enabled      *bool
	ExcludeTools []string
}

// CrushConfig mirrors CrushConfig.
type CrushConfig struct {
	Enabled      bool
	MinReduction float64
	Strategies   map[string]CrushStrategyOverride
}

// CcrConfig mirrors CcrConfig.
type CcrConfig struct {
	Enabled              bool
	ToolName             string
	MinToolTokens        int
	ExcludeTools         []string
	MaxHeadChars         int
	RetrieveInlineTokens *int
}

// Config mirrors Config in kernel/src/types.ts.
// Function hooks are nullable: nil mirrors an unset TS field.
type Config struct {
	Tiers                    TierConfig
	Nudge                    NudgeConfig
	PromotionThreshold       int
	Truncate                 TruncateConfig
	Compress                 CompressValidationConfig
	ProtectedTools           []string
	IsToolProtected          func(toolName string, toolInputText *string) bool
	IsCompressTool           func(toolName string) bool
	IsMessageProtected       func(msg CoreMessage) bool
	MessagePathOf            func(msg CoreMessage) *string
	ProtectedLatestTools     []string
	NeverPreserveRecentTools []string
	PreserveRecentTools      []string
	PreserveRecentMessages   int
	PreserveRecentTokens     int
	ModelContextLimit        int
	Absorb                   *AbsorbConfig
	BlockOps                 *BlockOpsConfig
	Rules                    *RulesConfig
	Crush                    *CrushConfig
	Ccr                      *CcrConfig
	MessageFilters           *MessageFiltersConfig
}

// --- Recommendation types (kernel/src/types.ts) -------------------------

// CompressibleRange mirrors CompressibleRange. Optional fields use pointers so
// absence (upstream undefined) stays distinguishable: Chars nil means "fall
// back to tokens*4", StartIndex/EndIndex nil means "no array position".
type CompressibleRange struct {
	StartRef      string `json:"startRef"`
	EndRef        string `json:"endRef"`
	StartIndex    *int   `json:"startIndex,omitempty"`
	EndIndex      *int   `json:"endIndex,omitempty"`
	Count         int    `json:"count"`
	Tokens        int    `json:"tokens"`
	Chars         *int   `json:"chars,omitempty"`
	ToolPct       int    `json:"toolPct"`
	TextPct       int    `json:"textPct"`
	UserMsgs      *int   `json:"userMsgs,omitempty"`
	Dangerous     *bool  `json:"dangerous,omitempty"`
	NoMergeBefore *bool  `json:"noMergeBefore,omitempty"`
}

// ProtectedRange mirrors ProtectedRange.
type ProtectedRange struct {
	StartRef      string   `json:"startRef"`
	EndRef        string   `json:"endRef"`
	Count         int      `json:"count"`
	Tokens        int      `json:"tokens"`
	Tools         []string `json:"tools"`
	StartIndex    int      `json:"startIndex"`
	EndIndex      int      `json:"endIndex"`
	NoMergeBefore *bool    `json:"noMergeBefore,omitempty"`
}

// ContextRanges mirrors ContextRanges.
type ContextRanges struct {
	Compressible []CompressibleRange `json:"compressible"`
	Protected    []ProtectedRange    `json:"protected"`
}

// Recommendation mirrors Recommendation.
type Recommendation struct {
	ContextRanges     ContextRanges       `json:"contextRanges"`
	RecommendedRanges []CompressibleRange `json:"recommendedRanges"`
	NothingToCompress bool                `json:"nothingToCompress"`
}

// CompressRangeSpec mirrors CompressRangeSpec: one parsed compress range.
type CompressRangeSpec struct {
	StartRef        string  `json:"startRef"`
	EndRef          string  `json:"endRef"`
	Summary         string  `json:"summary"`
	Topic           *string `json:"topic,omitempty"`
	CompressCallID  *string `json:"compressCallId,omitempty"`
	SummaryMaxChars *int    `json:"summaryMaxChars,omitempty"`
}
