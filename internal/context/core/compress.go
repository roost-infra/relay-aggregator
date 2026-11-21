package core

import (
	"fmt"
	"strings"
)

// Stable ApplyError codes.
const (
	ErrCodeNoRanges          = "no_ranges"
	ErrCodeInvalidRef        = "invalid_ref"
	ErrCodeUnknownRef        = "unknown_ref"
	ErrCodeConsumedRef       = "consumed_ref"
	ErrCodeProtectedRange    = "protected_range"
	ErrCodeEmptySummary      = "empty_summary"
	ErrCodeSummaryTooLong    = "summary_too_long"
	ErrCodeCompressionRatio  = "compression_ratio"
	ErrCodeNoMessages        = "no_messages"
	ErrCodeOverlap           = "overlapping_ranges"
	ErrCodeMaxBlocks         = "max_blocks"
	ErrCodeAlreadyCompressed = "already_compressed"
	ErrCodeDuplicateApply    = "duplicate_apply"
)

// ApplyError is a structured validation/application failure.
type ApplyError struct {
	Code     string
	StartRef string
	EndRef   string
	Message  string
	Err      error
}

func (e *ApplyError) Error() string {
	if e == nil {
		return "core: nil apply error"
	}
	prefix := "core"
	if e.StartRef != "" || e.EndRef != "" {
		prefix = fmt.Sprintf("range %s..%s", e.StartRef, e.EndRef)
	}
	if e.Message == "" && e.Err != nil {
		return fmt.Sprintf("%s: %v", prefix, e.Err)
	}
	return fmt.Sprintf("%s: %s", prefix, e.Message)
}

func (e *ApplyError) Unwrap() error { return e.Err }

type preparedRange struct {
	spec          Range
	start         int
	end           int
	directIDs     []string
	consumedIDs   []string
	effective     []string
	directBlock   []string
	tier          int
	sourceTokens  int64
	summaryTokens int64
	blockID       string
}

// ApplyCompression validates the whole batch first and commits only if every
// range is valid. That all-or-nothing behavior prevents a partial fold from
// opening a second seam on the model's retry. A malformed input can never
// panic out of the core: the wrapper converts any recovered panic into a
// structured error and leaves the input state unchanged.
func (k *Kernel) ApplyCompression(ranges []Range, messages []Message, state State, cfg Config) (out State, result ApplyResult, err error) {
	inputState := state
	defer func() {
		if recovered := recover(); recovered != nil {
			out = inputState
			result = ApplyResult{Errors: []string{fmt.Sprintf("core: recovered from malformed input: %v", recovered)}}
			err = &ApplyError{Code: "internal_error", Message: fmt.Sprintf("core: recovered from malformed input: %v", recovered)}
		}
	}()
	return k.applyCompression(ranges, messages, state, cfg)
}

func (k *Kernel) applyCompression(ranges []Range, messages []Message, state State, cfg Config) (State, ApplyResult, error) {
	state = cloneState(state)
	ensureState(&state)
	result := ApplyResult{}

	if len(ranges) == 0 {
		return rejectApply(&state, result, &ApplyError{Code: ErrCodeNoRanges, Message: "at least one range is required"})
	}

	protection := computeProtection(messages, state, cfg)
	covered := coveredMessageKeys(state)
	msgIndex := buildMessageIndex(messages)

	var prepared []preparedRange
	seenSpans := make([][2]int, 0, len(ranges))
	markerSeen := make(map[string]bool)
	totalConsumed := 0
	skipped := 0

	for _, spec := range ranges {
		spec.StartRef = strings.TrimSpace(spec.StartRef)
		spec.EndRef = strings.TrimSpace(spec.EndRef)
		spec.Summary = strings.TrimSpace(spec.Summary)
		spec.Topic = strings.TrimSpace(spec.Topic)

		marker := applyMarker(spec)
		if markerSeen[marker] {
			// The exact same range repeated inside one batch is an idempotent
			// resubmit: apply it once.
			skipped++
			continue
		}
		markerSeen[marker] = true
		if _, exists := state.Nudge.Anchors[marker]; exists {
			// This range already produced a block. Idempotency means a replay
			// succeeds without creating a second block.
			skipped++
			continue
		}

		start, end, err := k.ResolveBoundaries(spec.StartRef, spec.EndRef, messages, state)
		if err == nil {
			start, end = expandToolPairs(messages, start, end)
			start, end = expandReasoningRuns(messages, start, end)
		}
		if err != nil {
			code := ErrCodeInvalidRef
			var be *BoundaryError
			if ok := asBoundaryError(err, &be); ok {
				switch be.Code {
				case "unknown_ref":
					code = ErrCodeUnknownRef
				case "consumed_ref":
					code = ErrCodeConsumedRef
				}
			}
			return rejectApply(&state, result, &ApplyError{Code: code, StartRef: spec.StartRef, EndRef: spec.EndRef, Message: err.Error(), Err: err})
		}
		for _, span := range seenSpans {
			if start <= span[1] && span[0] <= end {
				return rejectApply(&state, result, applyErr(spec, ErrCodeOverlap, fmt.Sprintf("range overlaps an earlier range in the batch (indices %d..%d)", start, end)))
			}
		}
		seenSpans = append(seenSpans, [2]int{start, end})

		for idx := start; idx <= end; idx++ {
			if isRenderedSummary(messages[idx]) {
				continue
			}
			if kind, hard := protection.hardProtectionReason(idx); hard {
				reason := protectionMessage(idx, kind, messages[idx], protection[idx].Tool)
				return rejectApply(&state, result, applyErr(spec, ErrCodeProtectedRange, reason))
			}
		}

		if spec.Summary == "" {
			return rejectApply(&state, result, applyErr(spec, ErrCodeEmptySummary, "summary is empty; the summary is the only surviving record of this span"))
		}
		summaryTokens := EstimateTokens(spec.Summary)
		if cfg.MaxSummaryTokens > 0 && summaryTokens > cfg.MaxSummaryTokens {
			return rejectApply(&state, result, applyErr(spec, ErrCodeSummaryTooLong, fmt.Sprintf("summary is about %d tokens, above the %d-token limit", summaryTokens, cfg.MaxSummaryTokens)))
		}

		hasBlock := IsBlockRef(spec.StartRef) || IsBlockRef(spec.EndRef)
		directIDs := make([]string, 0)
		for idx := start; idx <= end; idx++ {
			m := messages[idx]
			if isRenderedSummary(m) {
				continue
			}
			key := messageKey(m)
			if _, isCovered := covered[key]; isCovered {
				continue
			}
			directIDs = append(directIDs, key)
		}
		directIDs = dedupeStrings(directIDs)

		consumed := make([]Block, 0)
		for _, b := range state.Blocks {
			if !b.Active {
				continue
			}
			at, ok := blockRepresentationIndex(b, msgIndex)
			if !ok || at < start || at > end {
				continue
			}
			consumed = append(consumed, b)
		}
		sortBlocksByID(consumed)

		if len(directIDs) == 0 && len(consumed) == 0 {
			coveredInRange := false
			for idx := start; idx <= end; idx++ {
				if _, isCovered := covered[messageKey(messages[idx])]; isCovered {
					coveredInRange = true
					break
				}
			}
			if coveredInRange {
				skipped++
				continue
			}
			return rejectApply(&state, result, applyErr(spec, ErrCodeNoMessages, "the range contains no compressible message and no block"))
		}
		if !hasBlock && len(directIDs) == 0 && len(consumed) > 0 {
			// Already-folded span (for example a caller that did not persist
			// the idempotency marker). No-op rather than an error so a retry
			// cannot enter a failure loop.
			skipped++
			continue
		}

		var sourceTokens int64
		for _, key := range directIDs {
			if idx, ok := msgIndex.byKey[key]; ok {
				sourceTokens += CountMessageTokens(messages[idx])
			}
		}
		consumedIDs := make([]string, 0, len(consumed))
		directBlocks := make([]string, 0, len(consumed))
		effective := append([]string(nil), directIDs...)
		seen := make(map[string]bool, len(effective))
		for _, key := range effective {
			seen[key] = true
		}
		tier := 1
		for _, b := range consumed {
			consumedIDs = append(consumedIDs, b.BlockID)
			directBlocks = append(directBlocks, b.BlockID)
			sourceTokens += EstimateTokens(b.Summary)
			if b.Tier+1 > tier {
				tier = b.Tier + 1
			}
			for _, key := range b.EffectiveMessageIDs {
				if !seen[key] {
					seen[key] = true
					effective = append(effective, key)
				}
			}
		}
		if tier > 3 {
			tier = 3
		}
		if len(effective) == 0 {
			return rejectApply(&state, result, applyErr(spec, ErrCodeNoMessages, "the range resolves to zero messages"))
		}
		if sourceTokens <= 0 {
			return rejectApply(&state, result, applyErr(spec, ErrCodeNoMessages, "the range has no measurable source content"))
		}
		ratio := float64(summaryTokens) / float64(sourceTokens)
		if cfg.MaxCompressionRatio > 0 && ratio > cfg.MaxCompressionRatio {
			return rejectApply(&state, result, applyErr(spec, ErrCodeCompressionRatio, fmt.Sprintf("summary keeps about %.0f%% of the source, above the %.0f%% limit; compress more selectively or widen the range", ratio*100, cfg.MaxCompressionRatio*100)))
		}
		if summaryTokens >= sourceTokens {
			return rejectApply(&state, result, applyErr(spec, ErrCodeCompressionRatio, "summary is not smaller than the source content; this would not reclaim context"))
		}

		totalConsumed += len(consumed)
		prepared = append(prepared, preparedRange{
			spec:          spec,
			start:         start,
			end:           end,
			directIDs:     directIDs,
			consumedIDs:   consumedIDs,
			effective:     effective,
			directBlock:   directBlocks,
			tier:          tier,
			sourceTokens:  sourceTokens,
			summaryTokens: summaryTokens,
		})
	}

	if len(prepared) == 0 && skipped > 0 {
		return state, ApplyResult{}, nil
	}
	if cfg.MaxBlocks > 0 {
		after := 0
		for _, b := range state.Blocks {
			if b.Active {
				after++
			}
		}
		after = after - totalConsumed + len(prepared)
		if after > cfg.MaxBlocks {
			return rejectApply(&state, result, &ApplyError{Code: ErrCodeMaxBlocks, Message: fmt.Sprintf("block limit reached (%d active after this batch, max %d)", after, cfg.MaxBlocks)})
		}
	}

	runID := allocateRunID(&state)
	var compressed int64
	for i := range prepared {
		p := &prepared[i]
		blockID := allocateBlockID(&state)
		p.blockID = blockID
		topic := p.spec.Topic
		if topic == "" {
			topic = deriveTopic(p.spec.Summary)
		}
		block := Block{
			BlockID:             blockID,
			RunID:               runID,
			Tier:                p.tier,
			Topic:               topic,
			Summary:             p.spec.Summary,
			DirectMessageIDs:    append([]string(nil), p.directIDs...),
			EffectiveMessageIDs: append([]string(nil), p.effective...),
			DirectBlockIDs:      append([]string(nil), p.directBlock...),
			CreatedAt:           nowUnix(),
			SurvivedCount:       0,
			Generation:          "young",
			Active:              true,
		}
		for _, consumedID := range p.consumedIDs {
			for bi := range state.Blocks {
				if state.Blocks[bi].BlockID == consumedID {
					state.Blocks[bi].Active = false
				}
			}
		}
		state.Blocks = append(state.Blocks, block)
		state.Nudge.Anchors[applyMarker(p.spec)] = blockID
		compressed += p.sourceTokens
	}
	state.Stats.CompressionCount += int64(len(prepared))
	state.Stats.TokensCompressed += compressed
	// The pre-fold token count is the growth reference the tool-loop re-fold
	// guard and the economics report measure against. It is computed with the
	// same estimator the fold ranges use; the engine overrides it with the
	// upstream meter when one is available.
	var baselineTokens int64
	for i := range messages {
		baselineTokens += CountMessageTokens(messages[i])
	}
	var summaryTokens int64
	for i := range prepared {
		summaryTokens += prepared[i].summaryTokens
	}
	resetNudgeBaseline(&state, compressed, baselineTokens, summaryTokens)
	ensureState(&state)

	result.BlocksCreated = len(prepared)
	result.TokensCompressed = compressed
	return state, result, nil
}

func rejectApply(state *State, result ApplyResult, err error) (State, ApplyResult, error) {
	state.Stats.FailedCompressions++
	result.Errors = append(result.Errors, err.Error())
	return *state, result, err
}

func applyErr(spec Range, code, message string) *ApplyError {
	return &ApplyError{Code: code, StartRef: spec.StartRef, EndRef: spec.EndRef, Message: message}
}

// expandToolPairs widens a resolved range so a tool-call and every matching
// tool-result are folded together. A range that takes only one half would make
// prune strip the other as an orphan, silently losing content that the summary
// never described.
func expandToolPairs(messages []Message, start, end int) (int, int) {
	if start < 0 || end < start || end >= len(messages) {
		return start, end
	}
	type pairSpan struct{ first, last int }
	pairs := make(map[string]pairSpan)
	for i := range messages {
		if messages[i].ToolCallID == "" {
			continue
		}
		ct := strings.ToLower(messages[i].ContentType)
		if ct != "tool-call" && ct != "tool-result" {
			continue
		}
		pair, ok := pairs[messages[i].ToolCallID]
		if !ok {
			pairs[messages[i].ToolCallID] = pairSpan{first: i, last: i}
			continue
		}
		if i < pair.first {
			pair.first = i
		}
		if i > pair.last {
			pair.last = i
		}
		pairs[messages[i].ToolCallID] = pair
	}
	for changed := true; changed; {
		changed = false
		for i := start; i <= end && i < len(messages); i++ {
			id := messages[i].ToolCallID
			if id == "" {
				continue
			}
			pair, ok := pairs[id]
			if !ok {
				continue
			}
			if pair.first < start {
				start = pair.first
				changed = true
			}
			if pair.last > end {
				end = pair.last
				changed = true
			}
		}
	}
	return start, end
}

// expandReasoningRuns keeps an assistant reasoning run with the text/tool-call
// it belongs to. Strict thinking models reject a reasoning block that lost its
// companion, and a fold that leaves one side visible would make prune drop it.
func expandReasoningRuns(messages []Message, start, end int) (int, int) {
	if start < 0 || end < start || end >= len(messages) {
		return start, end
	}
	for changed := true; changed; {
		changed = false
		for i := start; i <= end && i < len(messages); i++ {
			m := messages[i]
			if !strings.EqualFold(m.Role, "assistant") {
				continue
			}
			ct := strings.ToLower(m.ContentType)
			switch ct {
			case "text", "tool-call":
				j := i - 1
				for j >= 0 {
					prev := messages[j]
					if !strings.EqualFold(prev.Role, "assistant") || !strings.EqualFold(prev.ContentType, "reasoning") {
						break
					}
					if j < start {
						start = j
						changed = true
					}
					j--
				}
			case "reasoning":
				j := i
				for j+1 < len(messages) && strings.EqualFold(messages[j+1].Role, "assistant") &&
					strings.EqualFold(messages[j+1].ContentType, "reasoning") {
					j++
				}
				if j+1 < len(messages) {
					next := messages[j+1]
					if strings.EqualFold(next.Role, "assistant") &&
						(strings.EqualFold(next.ContentType, "text") || strings.EqualFold(next.ContentType, "tool-call")) &&
						j+1 > end {
						end = j + 1
						changed = true
					}
				}
			}
		}
	}
	return start, end
}

func applyMarker(spec Range) string {
	start := NormalizeRef(spec.StartRef)
	end := NormalizeRef(spec.EndRef)
	if start > end {
		start, end = end, start
	}
	return "apply:" + start + ".." + end
}

func asBoundaryError(err error, target **BoundaryError) bool {
	if be, ok := err.(*BoundaryError); ok {
		*target = be
		return true
	}
	return false
}

func blockRepresentationIndex(b Block, idx *messageIndex) (int, bool) {
	if i, ok := idx.byKey[SummaryMessageID(b.BlockID)]; ok {
		return i, true
	}
	earliest := -1
	for _, key := range b.DirectMessageIDs {
		if i, ok := idx.byKey[key]; ok && (earliest < 0 || i < earliest) {
			earliest = i
		}
	}
	for _, key := range b.EffectiveMessageIDs {
		if i, ok := idx.byKey[key]; ok && (earliest < 0 || i < earliest) {
			earliest = i
		}
	}
	if earliest >= 0 {
		return earliest, true
	}
	return 0, false
}

func deriveTopic(summary string) string {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return ""
	}
	lines := strings.Split(summary, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		line = strings.TrimLeft(line, "#*-• \t")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		return clampTextRunes(line, 60)
	}
	return ""
}
