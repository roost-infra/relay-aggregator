package acp

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// This file ports kernel/src/compress.ts: createCore/CompressionCore, the
// process-turn pipeline, and applyCompression.

// Ports mirrors Ports. Now is a Go-only addition (like RewriteBlockSummaryAt):
// nil reads the wall clock, and fixtures pass a pinned value so createdAt is
// comparable.
type Ports struct {
	CountTokens TokenCountFn
	Timestamps  bool
	Now         func() int64
}

// CompressionCore mirrors the CompressionCore interface.
type CompressionCore interface {
	ProcessTurn(input ProcessTurnInput) ProcessTurnResult
	Retrieve(input ApplyRetrieveInput) ApplyRetrieveResult
	ApplyCompression(input ApplyCompressionInput) ApplyCompressionResult
	DefaultNodes() []*PipelineNode
	Decompress(blockID string, state *CompressionState) *CompressionBlock
	Search(query string, state *CompressionState) []*CompressionBlock
	Status(state *CompressionState, tokenCount int, config Config) StatusReport
}

// ProcessTurnInput mirrors ProcessTurnInput.
type ProcessTurnInput struct {
	Messages         []CoreMessage
	State            *CompressionState
	Config           Config
	TokenCount       int
	TokenCountSource string // "usage", "estimate", or "" for legacy
	RenderTags       RenderStrategy
	ContentStore     *MessageContentStore
	ApplyView        []CoreMessage
}

// ApplyCompressionRange mirrors one ApplyCompressionInput ranges entry.
type ApplyCompressionRange struct {
	StartRef        string  `json:"startRef"`
	EndRef          string  `json:"endRef"`
	Summary         string  `json:"summary"`
	Topic           *string `json:"topic,omitempty"`
	CompressCallID  *string `json:"compressCallId,omitempty"`
	SummaryMaxChars *int    `json:"summaryMaxChars,omitempty"`
}

// ApplyCompressionInput mirrors ApplyCompressionInput.
type ApplyCompressionInput struct {
	Ranges              []ApplyCompressionRange
	Messages            []CoreMessage
	State               *CompressionState
	Config              Config
	ProtectedMessageIDs map[string]struct{}
}

// ApplyCompressionOutcome mirrors the inner result object.
type ApplyCompressionOutcome struct {
	BlocksCreated    int      `json:"blocksCreated"`
	TokensCompressed int      `json:"tokensCompressed"`
	Errors           []string `json:"errors"`
	Warnings         []string `json:"warnings"`
	Notes            []string `json:"notes,omitempty"`
	Noop             bool     `json:"noop,omitempty"`
}

// ApplyCompressionResult mirrors ApplyCompressionResult.
type ApplyCompressionResult struct {
	State  *CompressionState       `json:"state"`
	Result ApplyCompressionOutcome `json:"result"`
}

// ProcessTurnResult mirrors ProcessTurnResult.
type ProcessTurnResult struct {
	Messages          []CoreMessage         `json:"messages"`
	State             *CompressionState     `json:"state"`
	Nudge             *NudgeDecision        `json:"nudge,omitempty"`
	TerminalEscape    *TerminalEscapeSignal `json:"terminalEscape,omitempty"`
	TruncationSkipped string                `json:"truncationSkipped,omitempty"`
	ContentStore      *MessageContentStore  `json:"contentStore"`
}

// TerminalEscapeSignal mirrors TerminalEscapeSignal.
type TerminalEscapeSignal struct {
	Message           string  `json:"message"`
	Usage             float64 `json:"usage"`
	TokenCount        int     `json:"tokenCount"`
	ModelContextLimit int     `json:"modelContextLimit"`
	StuckEvents       int     `json:"stuckEvents"`
}

// ContextBreakdown mirrors ContextBreakdown.
type ContextBreakdown struct {
	System    int `json:"system"`
	Tool      int `json:"tool"`
	Summaries int `json:"summaries"`
	Code      int `json:"code"`
	Text      int `json:"text"`
	Total     int `json:"total"`
	Growth    int `json:"growth"`
}

// NudgeBreakdown mirrors NudgeBreakdown. Numeric fields stay float64 to mirror
// TS `number` exactly.
type NudgeBreakdown struct {
	Usage                    float64 `json:"usage"`
	Growth                   float64 `json:"growth"`
	GrowthReference          float64 `json:"growthReference"`
	EffectiveThreshold       float64 `json:"effectiveThreshold"`
	NudgeGrowthTokens        float64 `json:"nudgeGrowthTokens"`
	GrowthFloor              float64 `json:"growthFloor"`
	HasPendingNudge          float64 `json:"hasPendingNudge"`
	OverLimit                float64 `json:"overLimit"`
	EmergencyOverride        float64 `json:"emergencyOverride"`
	PendingT1                float64 `json:"pendingT1"`
	PendingT2                float64 `json:"pendingT2"`
	PendingT3                float64 `json:"pendingT3"`
	MaxPending               float64 `json:"maxPending"`
	PressureDeferredNoSample float64 `json:"pressureDeferredNoSample"`
	EstimateHoldStreak       float64 `json:"estimateHoldStreak"`
	MinPressureBenefit       float64 `json:"minPressureBenefit"`
}

// NudgeDecision mirrors NudgeDecision.
type NudgeDecision struct {
	ShouldInject       bool                `json:"shouldInject"`
	Reason             string              `json:"reason"`
	CompressibleRanges []CompressibleRange `json:"compressibleRanges"`
	ProtectedRanges    []ProtectedRange    `json:"protectedRanges"`
	ActiveBlockSpans   []BlockSpan         `json:"activeBlockSpans"`
	TierTargetBlocks   []*CompressionBlock `json:"tierTargetBlocks"`
	ContextUsage       float64             `json:"contextUsage"`
	Tier               *int                `json:"tier"`
	Breakdown          NudgeBreakdown      `json:"breakdown"`
	ContextBreakdown   *ContextBreakdown   `json:"contextBreakdown,omitempty"`
}

// StatusReport mirrors StatusReport.
type StatusReport struct {
	ContextUsage      float64        `json:"contextUsage"`
	TokenCount        int            `json:"tokenCount"`
	ModelContextLimit int            `json:"modelContextLimit"`
	ActiveBlocks      int            `json:"activeBlocks"`
	TotalBlocks       int            `json:"totalBlocks"`
	TokensCompressed  int            `json:"tokensCompressed"`
	Breakdown         map[string]int `json:"breakdown"`
}

// StalledHarvestRatio is STALL_HARVEST_RATIO (#5698).
const StalledHarvestRatio = 0.5

const maxTruncateLatch = 64

var compressNumericBlockIDPattern = regexp.MustCompile(`^b(\d+)$`)

func rangeError(spec ApplyCompressionRange, message string) string {
	return "range " + spec.StartRef + ".." + spec.EndRef + ": " + message
}

func numericBlockID(id string) int {
	match := compressNumericBlockIDPattern.FindStringSubmatch(id)
	if match == nil {
		return 0
	}
	value, err := strconv.Atoi(match[1])
	if err != nil {
		return 0
	}
	return value
}

func refGateDiagnostics(state *CompressionState, requestedRanges, unknownCount int) string {
	highest := HighestUsedIndex(state.MessageRefs)
	highestRef := "none"
	if highest > 0 {
		if ref, err := IndexToRef(highest); err == nil {
			highestRef = ref
		}
	}
	return fmt.Sprintf("[diagnostics: session highest allocated ref=%s (the ref space is sparse — numbers at or below it are NOT necessarily allocated, so probing numbers will not find a valid one; use only refs acp_status lists), unknown ranges in request=%d/%d, session history=%d compression(s), %d block(s)]",
		highestRef, unknownCount, requestedRanges, state.Stats.CompressionCount, len(state.Blocks))
}

func danglingMessageRefs(state *CompressionState, messages []CoreMessage, spec ApplyCompressionRange) []string {
	visible := make(map[string]struct{}, len(messages))
	for _, message := range messages {
		visible[message.ID] = struct{}{}
	}
	dangling := make([]string, 0)
	for _, ref := range []string{spec.StartRef, spec.EndRef} {
		parsed := ParseBoundary(ref)
		if parsed == nil || parsed.Kind != BoundaryKindMessage {
			continue
		}
		rawID := ""
		foundRaw := false
		if value, ok := state.MessageRefs.ByRef[parsed.Raw]; ok {
			rawID, foundRaw = value, true
		} else if padded, err := IndexToRef(parsed.NumericID); err == nil {
			if value, ok := state.MessageRefs.ByRef[padded]; ok {
				rawID, foundRaw = value, true
			}
		}
		if !foundRaw {
			padded, err := IndexToRef(parsed.NumericID)
			if err == nil {
				if containsString(state.DeadRefs, parsed.Raw) || containsString(state.DeadRefs, padded) {
					dangling = append(dangling, padded)
				}
			}
			continue
		}
		if _, isVisible := visible[rawID]; isVisible {
			continue
		}
		covered := false
		for _, block := range state.Blocks {
			if block.Active && containsString(block.EffectiveMessageIDs, rawID) {
				covered = true
				break
			}
		}
		if !covered {
			dangling = append(dangling, parsed.Raw)
		}
	}
	return dangling
}

func coveringBlockIDs(state *CompressionState, spec ApplyCompressionRange) []string {
	found := make(map[string]struct{})
	for _, ref := range []string{spec.StartRef, spec.EndRef} {
		parsed := ParseBoundary(ref)
		if parsed == nil {
			continue
		}
		rawIDs := make([]string, 0)
		if parsed.Kind == BoundaryKindMessage {
			rawID := ""
			ok := false
			if value, exists := state.MessageRefs.ByRef[parsed.Raw]; exists {
				rawID, ok = value, true
			} else if padded, err := IndexToRef(parsed.NumericID); err == nil {
				if value, exists := state.MessageRefs.ByRef[padded]; exists {
					rawID, ok = value, true
				}
			}
			if ok {
				rawIDs = []string{rawID}
			}
		} else {
			block := BlockByID(state, "b"+strconv.Itoa(parsed.NumericID))
			if block != nil {
				rawIDs = block.EffectiveMessageIDs
			}
		}
		if len(rawIDs) == 0 {
			continue
		}
		for _, candidate := range ActiveBlocks(state) {
			for _, id := range rawIDs {
				if containsString(candidate.EffectiveMessageIDs, id) {
					found[candidate.BlockID] = struct{}{}
					break
				}
			}
		}
	}
	out := make([]string, 0, len(found))
	for id := range found {
		out = append(out, id)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return numericBlockID(out[i]) < numericBlockID(out[j])
	})
	return out
}

func tierActionHint(config Config, state *CompressionState) string {
	if !config.Tiers.Enabled {
		return ""
	}
	live := make([]*CompressionBlock, 0)
	for _, block := range ActiveBlocks(state) {
		if block.Retired == nil || !*block.Retired {
			live = append(live, block)
		}
	}
	t2 := make([]*CompressionBlock, 0)
	t1 := make([]*CompressionBlock, 0)
	for _, block := range live {
		if block.Tier == 2 {
			t2 = append(t2, block)
		}
		if block.Tier == 1 {
			t1 = append(t1, block)
		}
	}
	if len(t2) >= config.Tiers.Tier3Trigger {
		return ` Tier condensation is actionable now: compress({ content: "` + t2[0].BlockID + "–" + t2[len(t2)-1].BlockID + ` optional topic\nsummary markdown..." }) merges those tier-2 blocks into one tier-3 block.`
	}
	if len(t1) >= config.Tiers.Tier2Trigger {
		return ` Tier distillation is actionable now: compress({ content: "` + t1[0].BlockID + "–" + t1[len(t1)-1].BlockID + ` optional topic\nsummary markdown..." }) merges those tier-1 blocks into one tier-2 block.`
	}
	return ""
}

// applyRefolds mirrors applyRefolds (#398).
func applyRefolds(spec *ApplyCompressionRange, state *CompressionState, runID string, config Config, blockIDs []string, minFloorCovered bool) error {
	if err := validateSummaryLength(*spec, config.Compress, minFloorCovered); err != nil {
		return err
	}
	targets := make(map[string]struct{}, len(blockIDs))
	for _, id := range blockIDs {
		targets[id] = struct{}{}
	}
	newBlocks := make([]*CompressionBlock, len(state.Blocks))
	for i, block := range state.Blocks {
		if _, target := targets[block.BlockID]; !target {
			newBlocks[i] = block
			continue
		}
		carried := ParseMediaRefsSection(block.Summary)
		scrubbed := make([]string, len(carried))
		for j, ref := range carried {
			scrubbed[j] = ScrubLoneSurrogates(ref)
		}
		copied := *block
		copied.Summary = AppendMediaRefsSection(spec.Summary, scrubbed)
		if spec.Topic != nil {
			topic := *spec.Topic
			copied.Topic = &topic
		}
		copied.RunID = runID
		restored := false
		copied.RestoredInline = &restored
		newBlocks[i] = &copied
	}
	state.Blocks = newBlocks
	return nil
}

// ScrubLoneSurrogates mirrors scrubLoneSurrogates. A Go string is valid UTF-8
// and cannot hold an unpaired surrogate: encoding/json already decodes such
// escapes as U+FFFD, and hand-built Go strings cannot express them. The port
// is therefore the identity, which is exact for every value Go can represent.
func ScrubLoneSurrogates(text string) string {
	return text
}

func validateSummaryLength(spec ApplyCompressionRange, cfg CompressValidationConfig, skipMin bool) error {
	summary := ""
	if spec.Summary != "" {
		summary = strings.TrimSpace(spec.Summary)
	}
	if summary == "" {
		return &ProjectionError{"Summary is empty — provide a meaningful summary of the compressed range."}
	}
	if !skipMin && cfg.MinSummaryLength > 0 && utf16Units(summary) < cfg.MinSummaryLength {
		return &ProjectionError{fmt.Sprintf("Summary too short (%d chars, min %d). The summary must capture the compressed range's key information.", utf16Units(summary), cfg.MinSummaryLength)}
	}
	effectiveMax := cfg.MaxSummaryLength
	if spec.SummaryMaxChars != nil {
		effectiveMax = *spec.SummaryMaxChars
	}
	if effectiveMax > 0 && utf16Units(summary) > effectiveMax {
		return &ProjectionError{fmt.Sprintf("Summary too long (%d chars, max %d). Strip noise — keep critical paths, decisions, errors, and code references. Or pass summaryMaxChars to increase the limit — don't lose critical info just to fit.", utf16Units(summary), effectiveMax)}
	}
	return nil
}

// --- applyCompression ------------------------------------------------------

type rangeResolution struct {
	status   string // ok | consumed | unknown | invalid
	resolved ResolvedRange
	err      error
	endpoint string
}

type core struct {
	countTokens  TokenCountFn
	timestampsOn bool
	now          func() int64
}

// CreateCore mirrors createCore.
func CreateCore(ports Ports) CompressionCore {
	countTokens := ports.CountTokens
	if countTokens == nil {
		countTokens = DefaultCountTokens
	}
	now := ports.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	return &core{countTokens: countTokens, timestampsOn: ports.Timestamps, now: now}
}

func (c *core) ApplyCompression(input ApplyCompressionInput) ApplyCompressionResult {
	state := cloneState(input.State)
	ranges := make([]ApplyCompressionRange, len(input.Ranges))
	copy(ranges, input.Ranges)
	for i := range ranges {
		if ranges[i].Summary != "" {
			ranges[i].Summary = ScrubLoneSurrogates(ranges[i].Summary)
		}
	}
	input.Ranges = ranges

	runID := ""
	hasRunID := false
	runIDOf := func() string {
		if !hasRunID {
			runID = AllocateRunID(state)
			hasRunID = true
		}
		return runID
	}
	blocksCreated := 0
	tokensCompressed := 0
	errs := make([]string, 0)
	warnings := make([]string, 0)
	notes := make([]string, 0)

	protectedMessageIDs := input.ProtectedMessageIDs
	if protectedMessageIDs == nil {
		protectedMessageIDs = ComputeProtectedRefs(input.Messages, input.State, input.Config, c.countTokens)
	}
	preExistingCoverage := CollectCoverage(state)

	classifications := make([]rangeResolution, len(input.Ranges))
	classificationSet := make([]bool, len(input.Ranges))
	classificationErrors := make([]string, 0)
	consumedRanges := make([]int, 0)
	for index, spec := range input.Ranges {
		resolved, err := ResolveBoundaries(ResolveBoundariesInput{
			StartRef: spec.StartRef,
			EndRef:   spec.EndRef,
			Messages: input.Messages,
			State:    state,
		})
		if err == nil {
			classifications[index] = rangeResolution{status: "ok", resolved: resolved}
			classificationSet[index] = true
			continue
		}
		var notFound *BoundaryNotFoundError
		if errors.As(err, &notFound) {
			status := "consumed"
			if notFound.Kind == "unknown" {
				status = "unknown"
			}
			classifications[index] = rangeResolution{status: status, err: err, endpoint: notFound.Endpoint}
			classificationSet[index] = true
			if status == "consumed" {
				consumedRanges = append(consumedRanges, index)
			} else {
				classificationErrors = append(classificationErrors, rangeError(spec, notFound.Error()))
			}
			continue
		}
		classifications[index] = rangeResolution{status: "invalid", err: err}
		classificationSet[index] = true
		classificationErrors = append(classificationErrors, rangeError(spec, err.Error()))
	}

	visibleIDsForDead := make(map[string]struct{}, len(input.Messages))
	for _, message := range input.Messages {
		visibleIDsForDead[message.ID] = struct{}{}
	}
	deadRefs := make([]string, 0)
	if state.DeadRefs != nil {
		for _, ref := range state.DeadRefs {
			rawID, ok := state.MessageRefs.ByRef[ref]
			if ok {
				if _, visible := visibleIDsForDead[rawID]; visible {
					continue
				}
			}
			deadRefs = append(deadRefs, ref)
		}
	}
	danglingBySpec := make(map[int][]string)
	for index, spec := range input.Ranges {
		if !classificationSet[index] || classifications[index].status != "consumed" {
			continue
		}
		dangling := danglingMessageRefs(state, input.Messages, spec)
		if len(dangling) == 0 {
			continue
		}
		danglingBySpec[index] = dangling
		for _, ref := range dangling {
			if !containsString(deadRefs, ref) {
				deadRefs = append(deadRefs, ref)
			}
		}
	}
	if len(deadRefs) > 0 {
		unique := make(map[string]struct{}, len(deadRefs))
		ordered := make([]string, 0, len(deadRefs))
		for _, ref := range deadRefs {
			if _, seen := unique[ref]; seen {
				continue
			}
			unique[ref] = struct{}{}
			ordered = append(ordered, ref)
		}
		sort.SliceStable(ordered, func(i, j int) bool {
			return deadRefNum(ordered[i]) < deadRefNum(ordered[j])
		})
		state.DeadRefs = ordered
	} else {
		state.DeadRefs = nil
	}

	resolvableCount := 0
	unknownCount := 0
	for index := range input.Ranges {
		if !classificationSet[index] {
			continue
		}
		switch classifications[index].status {
		case "ok":
			resolvableCount++
		case "unknown":
			unknownCount++
		}
	}

	refoldDecisions := make(map[int]RefoldDecision)
	isRefoldCandidate := func(resolution rangeResolution) bool {
		if resolution.status == "consumed" {
			return true
		}
		if resolution.status != "ok" {
			return false
		}
		if resolution.resolved.BoundaryKind == "block" {
			return false
		}
		for _, id := range resolution.resolved.MessageIDs {
			if _, covered := preExistingCoverage[id]; !covered {
				return false
			}
		}
		return true
	}
	for index, spec := range input.Ranges {
		if !classificationSet[index] {
			continue
		}
		if isRefoldCandidate(classifications[index]) {
			refoldDecisions[index] = EvaluateRefold(state, spec.StartRef, spec.EndRef)
		}
	}
	allRefold := len(input.Ranges) > 0 && unknownCount == 0
	if allRefold {
		for index := range input.Ranges {
			if !classificationSet[index] || !isRefoldCandidate(classifications[index]) {
				allRefold = false
				break
			}
			decision, ok := refoldDecisions[index]
			if !ok || decision.Kind != "refold" {
				allRefold = false
				break
			}
		}
	}
	_ = allRefold

	type rangeSpan struct {
		index int
		start int
		end   int
	}
	rangeSpans := make([]rangeSpan, 0)
	for index := range input.Ranges {
		if !classificationSet[index] || classifications[index].status != "ok" {
			continue
		}
		rangeSpans = append(rangeSpans, rangeSpan{
			index: index,
			start: classifications[index].resolved.StartIndex,
			end:   classifications[index].resolved.EndIndex,
		})
	}
	sortedRanges := append([]rangeSpan(nil), rangeSpans...)
	sort.SliceStable(sortedRanges, func(i, j int) bool { return sortedRanges[i].start < sortedRanges[j].start })
	skipSpecs := make(map[int]struct{})
	acceptedMaxIndex := -1
	for _, entry := range sortedRanges {
		if entry.start <= acceptedMaxIndex {
			skipSpecs[entry.index] = struct{}{}
			warnings = append(warnings, "Skipped range ("+input.Ranges[entry.index].StartRef+".."+input.Ranges[entry.index].EndRef+
				") — overlaps an earlier range in the batch; the earlier range takes precedence. Keep ranges disjoint.")
			continue
		}
		if entry.end > acceptedMaxIndex {
			acceptedMaxIndex = entry.end
		}
	}

	if input.Config.Compress.MinCompressRange > 0 && len(input.Ranges) > 0 {
		totalRangeChars := 0
		hasBlockBoundaryRange := false
		countedRanges := 0
		for index, spec := range input.Ranges {
			if !classificationSet[index] || classifications[index].status != "ok" {
				continue
			}
			if _, skipped := skipSpecs[index]; skipped {
				continue
			}
			if classifications[index].resolved.BoundaryKind == "block" {
				hasBlockBoundaryRange = true
				continue
			}
			countedRanges++
			for _, id := range classifications[index].resolved.MessageIDs {
				for _, message := range input.Messages {
					if message.ID == id {
						if message.Text != nil {
							totalRangeChars += utf16Units(*message.Text)
						}
						break
					}
				}
			}
			_ = spec
		}
		if !allRefold && !hasBlockBoundaryRange && totalRangeChars < input.Config.Compress.MinCompressRange {
			diagnostics := refGateDiagnostics(state, len(input.Ranges), unknownCount)
			var firstConsumed *ApplyCompressionRange
			if len(consumedRanges) > 0 {
				firstConsumed = &input.Ranges[consumedRanges[0]]
			}
			covering := make([]string, 0)
			if firstConsumed != nil {
				covering = coveringBlockIDs(state, *firstConsumed)
			}
			coverDetail := "its refs no longer point to directly compressible content (stale block ref(s) distilled or consumed by higher-tier blocks)"
			if len(covering) > 0 {
				coverDetail = "its content is already summarized in active block(s) " + strings.Join(covering, ", ")
				if len(covering) == 1 {
					coverDetail += " — use search_context or decompress " + covering[0] + " if you need details from it"
				}
			}
			refoldReasons := make([]string, 0)
			seenReasons := make(map[string]struct{})
			for _, consumedIndex := range consumedRanges {
				decision, ok := refoldDecisions[consumedIndex]
				if !ok || decision.Kind != "blocked" {
					continue
				}
				for _, reason := range decision.Reasons {
					if _, seen := seenReasons[reason]; seen {
						continue
					}
					seenReasons[reason] = struct{}{}
					refoldReasons = append(refoldReasons, reason)
				}
			}
			refoldSuffix := func(reasons []string) string {
				if len(reasons) == 0 {
					return ""
				}
				return " Refold blocked: " + strings.Join(reasons, "; ") +
					". Restore the affected block(s) inline (decompress with inline:true), then recompressing the same range updates them in place"
			}
			refoldDetail := refoldSuffix(refoldReasons)
			okBlockedReasons := make([]string, 0)
			seenBlocked := make(map[string]struct{})
			for index := range input.Ranges {
				if _, skipped := skipSpecs[index]; skipped {
					continue
				}
				if !classificationSet[index] || classifications[index].status != "ok" {
					continue
				}
				decision, ok := refoldDecisions[index]
				if !ok || decision.Kind != "blocked" {
					continue
				}
				for _, reason := range decision.Reasons {
					if _, seen := seenBlocked[reason]; seen {
						continue
					}
					seenBlocked[reason] = struct{}{}
					okBlockedReasons = append(okBlockedReasons, reason)
				}
			}
			danglingRefs := make([]string, 0)
			for _, consumedIndex := range consumedRanges {
				danglingRefs = append(danglingRefs, danglingBySpec[consumedIndex]...)
			}
			unknownEndpoints := make([]string, 0)
			seenEndpoints := make(map[string]struct{})
			for index, spec := range input.Ranges {
				if !classificationSet[index] || classifications[index].status != "unknown" {
					continue
				}
				endpoint := classifications[index].endpoint
				value := ""
				if endpoint == "start" {
					value = spec.StartRef
				} else {
					value = spec.EndRef
				}
				label := endpoint + "Id=" + value
				if _, seen := seenEndpoints[label]; seen {
					continue
				}
				seenEndpoints[label] = struct{}{}
				unknownEndpoints = append(unknownEndpoints, label)
			}
			var gateMessage *string
			switch {
			case resolvableCount == 0 && len(consumedRanges) == 0 && unknownCount > 0:
				message := "None of the " + strconv.Itoa(len(input.Ranges)) + " requested range(s) resolved — every ref is unknown to this session"
				if len(unknownEndpoints) > 0 {
					message += ", failing endpoints: " + strings.Join(unknownEndpoints, ", ")
				}
				message += ". Refs are per-session snapshots, assigned once when a message is first rendered; no compress reassigns them. An unknown ref is usually a stale artifact from an earlier generation (switching model or upstream mid-conversation starts a fresh session whose refs restart at m00001, and a native-compaction rebase resets them the same way) or a typo — but a number at or below the highest allocated ref may also simply be an unallocated gap: the ref space is sparse. " +
					diagnostics + " Do not probe for valid numbers. Run acp_status, then call the compress tool again using only the refs it reports."
				gateMessage = &message
			case len(consumedRanges) > 0:
				first := input.Ranges[consumedRanges[0]]
				if len(danglingRefs) > 0 {
					message := "Requested range(s) cannot be anchored (e.g. " + first.StartRef + ".." + first.EndRef + "): refs " +
						strings.Join(danglingRefs, ", ") +
						" are known to this session but no longer back any visible or folded message — the client rewrote or dropped those messages (an edit reissues a new ref; host-native compaction or a bulk history rewrite drops them outright), and no active block covers them. These refs are now recorded as DEAD: no range that includes them can compress now or later, whatever the neighbors. Do not retry this range in any form — run acp_status and target only the live refs it reports. " + diagnostics
					gateMessage = &message
				} else {
					message := "Requested range(s) already compressed (e.g. " + first.StartRef + ".." + first.EndRef + ") — " +
						coverDetail + refoldDetail + ". Nothing new to compress in that window. " + diagnostics +
						" Continue the task, or run acp_status and target one of the CURRENT compressible ranges it reports." +
						tierActionHint(input.Config, state)
					gateMessage = &message
				}
			case countedRanges > 0:
				message := "Total compressible content too small (" + strconv.Itoa(totalRangeChars) + " chars across " +
					strconv.Itoa(countedRanges) + " range(s), min " + strconv.Itoa(input.Config.Compress.MinCompressRange) +
					"). Combine more messages into your range(s) to meet the threshold." + refoldSuffix(okBlockedReasons)
				gateMessage = &message
			default:
				gateMessage = nil
			}
			if gateMessage == nil {
				return ApplyCompressionResult{
					State: input.State,
					Result: ApplyCompressionOutcome{
						Errors:   append([]string(nil), classificationErrors...),
						Warnings: []string{},
					},
				}
			}
			reversalNotes := make([]string, 0)
			for index := range input.Ranges {
				if _, skipped := skipSpecs[index]; skipped {
					continue
				}
				if !classificationSet[index] || classifications[index].status != "ok" {
					continue
				}
				if note := classifications[index].resolved.ReversedNote; note != nil {
					reversalNotes = append(reversalNotes, *note)
				}
			}
			if len(reversalNotes) > 0 {
				combined := *gateMessage + " " + strings.Join(reversalNotes, " ")
				gateMessage = &combined
			}
			pureResubmit := countedRanges == 0 && len(consumedRanges) > 0 && len(danglingRefs) == 0 && unknownCount == 0
			if pureResubmit {
				return ApplyCompressionResult{
					State: state,
					Result: ApplyCompressionOutcome{
						Errors:   []string{},
						Warnings: []string{*gateMessage + " Nothing failed and nothing needed redoing — do not resend these ranges."},
						Noop:     true,
					},
				}
			}
			return ApplyCompressionResult{
				State: state,
				Result: ApplyCompressionOutcome{
					Errors:   append([]string{*gateMessage}, classificationErrors...),
					Warnings: []string{},
				},
			}
		}
	}

	// #3003 summary-length pre-check (#5894 batch floor).
	batchFloorByTotal := false
	{
		foldCandidates := make([]int, 0)
		for index := range input.Ranges {
			if _, skipped := skipSpecs[index]; skipped {
				continue
			}
			if !classificationSet[index] {
				continue
			}
			foldsFresh := classifications[index].status == "ok"
			foldsRefold := classifications[index].status == "consumed" &&
				refoldDecisions[index].Kind == "refold"
			if !foldsFresh && !foldsRefold {
				continue
			}
			foldCandidates = append(foldCandidates, index)
		}
		lengthFailures := make([]string, 0)
		minLen := input.Config.Compress.MinSummaryLength
		if len(foldCandidates) == 1 {
			solo := input.Ranges[foldCandidates[0]]
			if err := validateSummaryLength(solo, input.Config.Compress, false); err != nil {
				lengthFailures = append(lengthFailures, rangeError(solo, err.Error()))
			}
		} else {
			for _, index := range foldCandidates {
				spec := input.Ranges[index]
				if err := validateSummaryLength(spec, input.Config.Compress, true); err != nil {
					lengthFailures = append(lengthFailures, rangeError(spec, err.Error()))
				}
			}
			if minLen > 0 && len(foldCandidates) > 1 {
				total := 0
				for _, index := range foldCandidates {
					total += utf16Units(strings.TrimSpace(input.Ranges[index].Summary))
				}
				if total < minLen {
					lengthFailures = append(lengthFailures, "Batch summary too short ("+strconv.Itoa(total)+" chars across "+
						strconv.Itoa(len(foldCandidates))+" ranges, min "+strconv.Itoa(minLen)+
						"). The combined summaries must capture the compressed content's key information.")
				}
			}
		}
		batchFloorByTotal = len(foldCandidates) > 1
		if len(lengthFailures) > 0 {
			return ApplyCompressionResult{
				State: state,
				Result: ApplyCompressionOutcome{
					Errors: append([]string{"Batch rejected before folding any range — " + strconv.Itoa(len(lengthFailures)) +
						" of " + strconv.Itoa(len(input.Ranges)) +
						" requested range(s) failed summary-length validation: " + strings.Join(lengthFailures, " | ") +
						". Nothing was folded, so no prefix was rewritten. Fix it one way or the other and resend: shorten or split each offending range's summary to fit its cap, then resend the whole batch; or drop the offending range(s) and resend only the rest that validate."},
						classificationErrors...),
					Warnings: []string{},
				},
			}
		}
	}

	preLoopState := cloneState(state)
	applyErrors := make([]string, 0)
	warningsBase := len(warnings)
	preFoldBlockIDs := make(map[string]struct{}, len(state.Blocks))
	for _, block := range state.Blocks {
		preFoldBlockIDs[block.BlockID] = struct{}{}
	}

	for index, spec := range input.Ranges {
		if _, skipped := skipSpecs[index]; skipped {
			continue
		}
		if !classificationSet[index] {
			continue
		}
		resolution := classifications[index]
		if resolution.status == "consumed" {
			decision := refoldDecisions[index]
			if decision.Kind == "refold" {
				if err := applyRefolds(&spec, state, runIDOf(), input.Config, blockIDsOf(decision.Blocks), batchFloorByTotal); err != nil {
					applyErrors = append(applyErrors, rangeError(spec, err.Error()))
				} else {
					blocksCreated += len(decision.Blocks)
				}
				continue
			}
			reasons := []string{}
			if decision.Kind == "blocked" {
				reasons = decision.Reasons
			}
			dangling := danglingBySpec[index]
			if len(dangling) > 0 {
				warnings = append(warnings, "Skipped range ("+spec.StartRef+".."+spec.EndRef+") — its refs "+
					strings.Join(dangling, ", ")+" are DEAD (the client rewrote or dropped those messages); this range can never compress, do not retry it.")
			} else if len(reasons) > 0 {
				warnings = append(warnings, "Skipped range ("+spec.StartRef+".."+spec.EndRef+") — already compressed: "+
					strings.Join(reasons, "; ")+"; nothing to compress.")
			} else {
				warnings = append(warnings, "Skipped range ("+spec.StartRef+".."+spec.EndRef+") — already compressed (messages consumed by existing block(s)); nothing to compress.")
			}
			continue
		}
		if resolution.status == "unknown" || resolution.status == "invalid" {
			errs = append(errs, rangeError(spec, resolution.err.Error()))
			continue
		}
		warnings = append(warnings, resolution.resolved.SnappedBoundaries...)
		if note := resolution.resolved.ReversedNote; note != nil {
			notes = append(notes, *note)
		}
		outcome, err := c.applySingleRange(&spec, input, state, runIDOf(), protectedMessageIDs, preExistingCoverage, batchFloorByTotal)
		if err != nil {
			applyErrors = append(applyErrors, rangeError(spec, err.Error()))
			continue
		}
		if outcome.Noop {
			// zero blocks
		} else if outcome.Refolded != nil {
			blocksCreated += len(outcome.Refolded)
		} else {
			blocksCreated++
		}
		tokensCompressed += outcome.Tokens
		warnings = append(warnings, outcome.Warnings...)
	}

	if len(applyErrors) > 0 {
		warningsCopy := append([]string(nil), warnings[:warningsBase]...)
		return ApplyCompressionResult{
			State: preLoopState,
			Result: ApplyCompressionOutcome{
				Errors: append([]string{"Batch rejected before folding any range — " + strconv.Itoa(len(applyErrors)) +
					" of " + strconv.Itoa(len(input.Ranges)) +
					" requested range(s) failed during application: " + strings.Join(applyErrors, " | ") +
					". Nothing was folded, so no prefix was rewritten. Fix or drop the offending range(s), then resend the whole batch."},
					classificationErrors...),
				Warnings: warningsCopy,
			},
		}
	}

	state.Stats.CompressionCount += blocksCreated
	state.Stats.TokensCompressed += tokensCompressed

	if blocksCreated > 0 {
		foldStartRef := -1
		haveFoldStart := false
		for _, block := range state.Blocks {
			if _, existed := preFoldBlockIDs[block.BlockID]; existed {
				continue
			}
			for _, id := range block.EffectiveMessageIDs {
				ref, ok := state.MessageRefs.ByRaw[id]
				if !ok {
					continue
				}
				if num := RefNum(&ref); num != nil && *num >= 0 {
					if !haveFoldStart || *num < foldStartRef {
						foldStartRef = *num
						haveFoldStart = true
					}
				}
			}
		}
		if haveFoldStart {
			if state.PendingOrphanSweepMinRef == nil {
				state.PendingOrphanSweepMinRef = intPtr(foldStartRef)
			} else if foldStartRef < *state.PendingOrphanSweepMinRef {
				state.PendingOrphanSweepMinRef = intPtr(foldStartRef)
			}
		}
		state.Nudge.LastPerMessageNudgeTokens = 0
		state.Nudge.LastNudgeShownTokens = 0
		state.Nudge.LastShownByTier = map[int]float64{}
		zero := 0.0
		zeroInt := 0
		state.Nudge.AbsorbedDebt = &zero
		state.Nudge.AbsorbCount = &zeroInt
		distilled := false
		for _, block := range state.Blocks {
			if _, existed := preFoldBlockIDs[block.BlockID]; existed {
				continue
			}
			if block.Tier > 1 {
				distilled = true
			}
		}
		firePending := state.Nudge.LastT1FirePending
		if distilled {
			falseValue := false
			state.Nudge.T1HarvestStall = &falseValue
			state.Nudge.LastT1FirePending = nil
		} else if firePending != nil && *firePending > 0 {
			stall := float64(tokensCompressed) < StalledHarvestRatio*(*firePending)
			state.Nudge.T1HarvestStall = &stall
			state.Nudge.LastT1FirePending = nil
		}
		zeroStreak := 0
		state.TerminalStreak = &zeroStreak
		state.EmergencyTruncateLatch = nil
		state.RenderDeferredRefs = nil
		state.ViewLatches = nil
	}

	outcome := ApplyCompressionOutcome{
		BlocksCreated:    blocksCreated,
		TokensCompressed: tokensCompressed,
		Errors:           errs,
		Warnings:         warnings,
	}
	if len(notes) > 0 {
		outcome.Notes = notes
	}
	if blocksCreated == 0 && len(errs) == 0 {
		outcome.Noop = true
	}
	return ApplyCompressionResult{State: state, Result: outcome}
}

func deadRefNum(ref string) int {
	value := strings.TrimPrefix(ref, "m")
	number, err := strconv.Atoi(value)
	if err != nil {
		return 0
	}
	return number
}

func blockIDsOf(blocks []*CompressionBlock) []string {
	ids := make([]string, len(blocks))
	for i, block := range blocks {
		ids[i] = block.BlockID
	}
	return ids
}

type singleRangeOutcome struct {
	Tokens   int
	Warnings []string
	Refolded []string
	Noop     bool
}

func (c *core) applySingleRange(spec *ApplyCompressionRange, input ApplyCompressionInput, state *CompressionState, runID string, protectedMessageIDs map[string]struct{}, preExistingCoverage map[string]struct{}, minFloorCovered bool) (singleRangeOutcome, error) {
	warnings := make([]string, 0)
	projection, err := ProjectUnit(UnitProjectionInput{
		Messages:            input.Messages,
		State:               state,
		Config:              input.Config,
		StartRef:            spec.StartRef,
		EndRef:              spec.EndRef,
		PreExistingCoverage: preExistingCoverage,
		ProtectedMessageIDs: protectedMessageIDs,
		Warnings:            &warnings,
	})
	if err != nil {
		return singleRangeOutcome{}, err
	}
	if projection.Fatal != nil {
		if projection.Fatal.Kind == "zone" {
			highest := HighestUsedIndex(state.MessageRefs)
			highestRef := "none"
			if highest > 0 {
				if ref, err := IndexToRef(highest); err == nil {
					highestRef = ref
				}
			}
			return singleRangeOutcome{
				Warnings: []string{"Range " + spec.StartRef + ".." + spec.EndRef +
					" folded nothing — it lies entirely inside the protected zone (the last " + strconv.Itoa(input.Config.PreserveRecentMessages) +
					" messages and/or the most recent user message), which always stays visible. Nothing failed; do not resend this range. Session highest allocated ref is " +
					highestRef + " — target older ranges only."},
				Noop: true,
			}, nil
		}
		return singleRangeOutcome{}, projection.Fatal.Err
	}

	filteredIDs := projection.FilteredIDs
	consumedBlockIDs := projection.ConsumedBlockIDs
	effectiveMessageIDs := projection.EffectiveMessageIDs
	outputTier := projection.OutputTier
	isBlockBoundary := projection.IsBlockBoundary

	retiredConsumed := make([]string, 0)
	for _, id := range consumedBlockIDs {
		block := BlockByID(state, id)
		if block != nil && block.Retired != nil && *block.Retired {
			retiredConsumed = append(retiredConsumed, id)
		}
	}
	if len(retiredConsumed) > 0 {
		return singleRangeOutcome{}, &ProjectionError{"Range " + spec.StartRef + ".." + spec.EndRef +
			" would consume retired block(s) " + strings.Join(retiredConsumed, ", ") +
			" — their summaries are out of the resident view by explicit user decision. Re-target the range excluding them, or call acp_restore({ blockId }) first if they should be foldable again."}
	}

	if !isBlockBoundary && len(filteredIDs) == 0 && len(consumedBlockIDs) > 0 {
		decision := EvaluateRefold(state, spec.StartRef, spec.EndRef)
		if decision.Kind == "refold" {
			if err := applyRefolds(spec, state, runID, input.Config, blockIDsOf(decision.Blocks), minFloorCovered); err != nil {
				return singleRangeOutcome{}, err
			}
			return singleRangeOutcome{Warnings: warnings, Refolded: blockIDsOf(decision.Blocks)}, nil
		}
		first := consumedBlockIDs[0]
		last := consumedBlockIDs[len(consumedBlockIDs)-1]
		return singleRangeOutcome{
			Warnings: []string{"Range " + spec.StartRef + ".." + spec.EndRef +
				" folded nothing — every message in it is already covered by active block(s) " + strings.Join(consumedBlockIDs, ", ") +
				". Nothing failed and nothing needed redoing; do not resend this range. To rewrite or merge those blocks, reference them by block ID (" +
				first + ".." + last + ") instead."},
			Noop: true,
		}, nil
	}

	if err := validateSummaryLength(*spec, input.Config.Compress, minFloorCovered); err != nil {
		return singleRangeOutcome{}, err
	}

	if len(filteredIDs) == 0 && len(consumedBlockIDs) == 0 {
		highest := HighestUsedIndex(state.MessageRefs)
		highestRef := "none"
		if highest > 0 {
			if ref, err := IndexToRef(highest); err == nil {
				highestRef = ref
			}
		}
		combined := append([]string(nil), warnings...)
		combined = append(combined, "Range "+spec.StartRef+".."+spec.EndRef+
			" folded nothing — all of its content is protected or filtered (protected tool calls/results, media, or the recent-message zone), which always stays visible. Nothing failed; do not resend this range. Session highest allocated ref is "+
			highestRef+".")
		return singleRangeOutcome{Warnings: combined, Noop: true}, nil
	}

	compressedTokens := 0
	for _, id := range filteredIDs {
		for _, message := range input.Messages {
			if message.ID == id {
				compressedTokens += CountMessageTokens(message, c.countTokens)
				break
			}
		}
	}
	for _, consumedID := range consumedBlockIDs {
		if consumed := BlockByID(state, consumedID); consumed != nil {
			compressedTokens += c.countTokens(consumed.Summary)
		}
	}

	directMessages := make([]*CoreMessage, 0, len(filteredIDs))
	for _, id := range filteredIDs {
		var found *CoreMessage
		for i := range input.Messages {
			if input.Messages[i].ID == id {
				found = &input.Messages[i]
				break
			}
		}
		directMessages = append(directMessages, found)
	}
	consumedBlocks := make([]*CompressionBlock, 0, len(consumedBlockIDs))
	for _, id := range consumedBlockIDs {
		consumedBlocks = append(consumedBlocks, BlockByID(state, id))
	}
	foldMediaRefs := CollectFoldMediaRefs(directMessages, consumedBlocks)
	for i, ref := range foldMediaRefs {
		foldMediaRefs[i] = ScrubLoneSurrogates(ref)
	}
	blockID := AllocateBlockID(state)
	startSeq, endSeq, hasInterval := resolveCoverageInterval(directMessages, consumedBlocks)
	summary := AppendMediaRefsSection(spec.Summary, foldMediaRefs)
	block := &CompressionBlock{
		BlockID:             blockID,
		RunID:               runID,
		Tier:                outputTier,
		Topic:               spec.Topic,
		Summary:             summary,
		DirectMessageIDs:    copyStringsKeepEmpty(filteredIDs),
		EffectiveMessageIDs: effectiveMessageIDs.Slice(),
		DirectBlockIDs:      copyStringsKeepEmpty(consumedBlockIDs),
		CompressedTokens:    compressedTokens,
		CreatedAt:           c.now(),
		Generation:          GenerationYoung,
		Active:              true,
		CompressCallID:      spec.CompressCallID,
		StartRef:            stringPtr(spec.StartRef),
		EndRef:              stringPtr(spec.EndRef),
	}
	if hasInterval {
		block.StartSeq = intPtr(startSeq)
		block.EndSeq = intPtr(endSeq)
	}
	state.Blocks = append(state.Blocks, block)
	for _, consumedID := range consumedBlockIDs {
		if consumed := BlockByID(state, consumedID); consumed != nil {
			consumed.Active = false
		}
	}
	return singleRangeOutcome{Tokens: compressedTokens, Warnings: warnings}, nil
}

func resolveCoverageInterval(directMessages []*CoreMessage, consumedBlocks []*CompressionBlock) (int, int, bool) {
	type segment struct{ start, end int }
	segments := make([]segment, 0)
	for _, message := range directMessages {
		if message == nil || message.LedgerSeq == nil {
			return 0, 0, false
		}
		segments = append(segments, segment{start: *message.LedgerSeq, end: *message.LedgerSeq})
	}
	for _, consumed := range consumedBlocks {
		if consumed == nil || consumed.StartSeq == nil || consumed.EndSeq == nil ||
			*consumed.EndSeq < *consumed.StartSeq || *consumed.StartSeq < 0 || *consumed.EndSeq < 0 {
			return 0, 0, false
		}
		segments = append(segments, segment{start: *consumed.StartSeq, end: *consumed.EndSeq})
	}
	if len(segments) == 0 {
		return 0, 0, false
	}
	sort.SliceStable(segments, func(i, j int) bool {
		if segments[i].start != segments[j].start {
			return segments[i].start < segments[j].start
		}
		return segments[i].end < segments[j].end
	})
	merged := segments[0]
	for _, current := range segments[1:] {
		if current.start <= merged.end+1 {
			if current.end > merged.end {
				merged.end = current.end
			}
			continue
		}
		return 0, 0, false
	}
	return merged.start, merged.end, true
}

func cloneState(state *CompressionState) *CompressionState {
	blocks := make([]*CompressionBlock, len(state.Blocks))
	for i, block := range state.Blocks {
		copied := *block
		copied.DirectMessageIDs = copyStringsKeepEmpty(block.DirectMessageIDs)
		copied.EffectiveMessageIDs = copyStringsKeepEmpty(block.EffectiveMessageIDs)
		copied.DirectBlockIDs = copyStringsKeepEmpty(block.DirectBlockIDs)
		blocks[i] = &copied
	}
	clone := &CompressionState{
		Blocks: blocks,
		MessageRefs: MessageRefMap{
			ByRaw: copyStringMap(state.MessageRefs.ByRaw),
			ByRef: copyStringMap(state.MessageRefs.ByRef),
		},
		TokenSnapshot:    map[string]int{},
		Nudge:            state.Nudge,
		Stats:            state.Stats,
		Absorbed:         append(make([]AbsorbRecord, 0, len(state.Absorbed)), state.Absorbed...),
		Rules:            append(make([]RuleRecord, 0, len(state.Rules)), state.Rules...),
		NextRuleID:       state.NextRuleID,
		NextBlockID:      state.NextBlockID,
		NextRunID:        state.NextRunID,
		TerminalStreak:   state.TerminalStreak,
		RefLedgerAligned: state.RefLedgerAligned,
	}
	if state.Nudge.Anchors != nil {
		clone.Nudge.Anchors = map[string]any{}
		for key, value := range state.Nudge.Anchors {
			clone.Nudge.Anchors[key] = value
		}
	}
	if state.TokenSnapshot != nil {
		for key, value := range state.TokenSnapshot {
			clone.TokenSnapshot[key] = value
		}
	}
	if state.HiddenOrphanRefs != nil {
		clone.HiddenOrphanRefs = copyStringsKeepEmpty(state.HiddenOrphanRefs)
	}
	if state.SweptOrphanCallIDs != nil {
		clone.SweptOrphanCallIDs = copyStringsKeepEmpty(state.SweptOrphanCallIDs)
	}
	clone.PendingOrphanSweepMinRef = state.PendingOrphanSweepMinRef
	if state.DeadRefs != nil {
		clone.DeadRefs = copyStringsKeepEmpty(state.DeadRefs)
	}
	if state.LastPassIDs != nil {
		clone.LastPassIDs = copyStringsKeepEmpty(state.LastPassIDs)
	}
	if state.TSStamps != nil {
		clone.TSStamps = make(map[string]int64, len(state.TSStamps))
		for key, value := range state.TSStamps {
			clone.TSStamps[key] = value
		}
	}
	if state.TimestampsHighWaterRefSeq != 0 {
		clone.TimestampsHighWaterRefSeq = state.TimestampsHighWaterRefSeq
	}
	clone.SuppressMintingOnce = state.SuppressMintingOnce
	// The remaining fields are additive state that a partial clone used to
	// drop silently (the upstream uses structuredClone, so every field must
	// survive). Losing ViewLatches/RenderDeferredRefs re-renders a latched
	// view; losing EmergencyTruncateLatch restores history the provider
	// already saw clipped; losing Fold discards the fold-reconciliation
	// backbone.
	if state.EmergencyTruncateLatch != nil {
		clone.EmergencyTruncateLatch = append(make([]EmergencyTruncateLatchEntry, 0, len(state.EmergencyTruncateLatch)), state.EmergencyTruncateLatch...)
	}
	if state.RenderDeferredRefs != nil {
		clone.RenderDeferredRefs = copyStringsKeepEmpty(state.RenderDeferredRefs)
	}
	if state.ViewLatches != nil {
		clone.ViewLatches = make(map[string]ViewLatchEntry, len(state.ViewLatches))
		for key, value := range state.ViewLatches {
			clone.ViewLatches[key] = value
		}
	}
	clone.ViewLatchConfigDigest = state.ViewLatchConfigDigest
	if state.Fold != nil {
		clone.Fold = append(json.RawMessage(nil), state.Fold...)
	}
	if state.Transcript != nil {
		clone.Transcript = append(json.RawMessage(nil), state.Transcript...)
	}
	clone.LastInputTokens = state.LastInputTokens
	clone.CacheSamples = append([]CacheSample(nil), state.CacheSamples...)
	clone.FoldEvents = append([]FoldEvent(nil), state.FoldEvents...)
	clone.CacheFoldPending = state.CacheFoldPending
	return clone
}

func copyStringsKeepEmpty(source []string) []string {
	if source == nil {
		return nil
	}
	return append(make([]string, 0, len(source)), source...)
}

func copyStringMap(source map[string]string) map[string]string {
	copied := make(map[string]string, len(source))
	for key, value := range source {
		copied[key] = value
	}
	return copied
}
