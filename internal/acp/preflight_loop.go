package acp

// Ports preflightCompress and its fold-walk helpers from src/preflight.ts: the
// two-tier range ordering, the external-summary batch lane, the #726 halving
// worklist, the #1841 futility gates, the #330 relax path, the #2952 bounded
// tier-distillation recovery and the #2383 deterministic-digest emergency
// regime. Fold commits go through PreflightDeps.ApplyRanges (stream.ts is out
// of this slice); everything else is the kernel port in this package.

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

func derefInt(value *int, fallback int) int {
	if value == nil {
		return fallback
	}
	return *value
}

func boolPtrOf(value bool) *bool { return &value }

func intPtrOf(value int) *int { return &value }

func stringArrayValue(values []string) []any {
	out := make([]any, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}
	return out
}

func refMaps(messages []CoreMessage, state *CompressionState) (map[string]int, map[int]string) {
	refToIdx := map[string]int{}
	idxToRef := map[int]string{}
	if state == nil {
		return refToIdx, idxToRef
	}
	byRaw := state.MessageRefs.ByRaw
	if byRaw == nil {
		byRaw = map[string]string{}
	}
	for index, message := range messages {
		ref, ok := byRaw[message.ID]
		if !ok || ref == "" {
			continue
		}
		if _, seen := refToIdx[ref]; !seen {
			refToIdx[ref] = index
		}
		idxToRef[index] = ref
	}
	return refToIdx, idxToRef
}

func foldTargetKey(block *CompressionBlock, state *CompressionState) string {
	sources := make([]any, 0, len(block.DirectBlockIDs))
	for _, id := range block.DirectBlockIDs {
		var source *CompressionBlock
		for _, candidate := range state.Blocks {
			if candidate.BlockID == id {
				source = candidate
				break
			}
		}
		if source == nil {
			sources = append(sources, nil)
			continue
		}
		var topic any
		if source.Topic != nil {
			topic = *source.Topic
		}
		sources = append(sources, &jsArray{items: []any{
			source.BlockID, source.Tier, topic, source.Summary,
			stringArrayValue(source.DirectMessageIDs), stringArrayValue(source.EffectiveMessageIDs),
			stringArrayValue(source.DirectBlockIDs),
		}})
	}
	value := &jsArray{items: []any{
		stringArrayValue(block.DirectMessageIDs),
		stringArrayValue(block.EffectiveMessageIDs),
		&jsArray{items: sources},
	}}
	return StringifyWireJSON(value)
}

func coveredMessageChars(messages []CoreMessage, ids []string) int {
	covered := map[string]struct{}{}
	for _, id := range ids {
		covered[id] = struct{}{}
	}
	chars := 0
	for _, message := range messages {
		if _, ok := covered[message.ID]; ok && message.Text != nil {
			chars += utf16Units(*message.Text)
		}
	}
	return chars
}

func previewFoldTargetKey(core CompressionCore, messages []CoreMessage, state *CompressionState, config Config, startRef string, endRef string) *string {
	summary := strings.Repeat("x", int(math.Max(minSummaryChars, float64(configMinSummaryLength(config)))))
	preview := core.ApplyCompression(ApplyCompressionInput{
		Messages: messages, State: state, Config: config,
		Ranges: []ApplyCompressionRange{{StartRef: startRef, EndRef: endRef, Summary: summary}},
	})
	known := map[string]struct{}{}
	for _, block := range state.Blocks {
		known[block.BlockID] = struct{}{}
	}
	for _, block := range preview.State.Blocks {
		if _, ok := known[block.BlockID]; !ok {
			key := foldTargetKey(block, state)
			return &key
		}
	}
	return nil
}

// noEmergencyTruncate mirrors noEmergencyTruncate: inflate the window so the
// truncate node cannot trim the payload preflight is judging.
func noEmergencyTruncate(config Config) Config {
	config.ModelContextLimit = config.ModelContextLimit * 100
	return config
}

// relaxedConfig mirrors relaxedConfig: the soft recent zone is a preference
// under overflow.
func relaxedConfig(config Config) Config {
	config.PreserveRecentMessages = 0
	config.PreserveRecentTokens = 0
	return config
}

var compressedFailurePrefix = regexp.MustCompile(`^\[Compression (?:FAILED|refused)[:\s]*`)

// PreflightCompress mirrors preflightCompress.
func PreflightCompress(deps PreflightDeps, messages []CoreMessage) PreflightResult {
	d := &deps
	if d.Log == nil {
		d.Log = func(string, string) {}
	}
	if d.ApplyRanges == nil {
		d.ApplyRanges = func(ranges []ParsedRange, ctx *RewriteCtx, opts ApplyRangesOptions) ProxyToolResult {
			return ProxyToolResult{Outcome: "refused", Text: "no ApplyRanges implementation configured (stream.ts lane is a Go seam)"}
		}
	}
	limit := d.Config.ModelContextLimit
	imageReserve := derefInt(d.ImageReserve, 0)
	wireOverhead := derefInt(d.WireOverhead, 0)
	kFactor := CurrentCalibrationFactor(d.Session.calibrationStats(), d.Session.lastModel())
	kOrigin := d.Session.Stats.CalibratedEstimateOrigin
	calibrateFoldMass := func(rawMass float64) float64 {
		return ApplyEstimateCalibration(rawMass, kFactor, kOrigin, d.UpstreamOrigin)
	}
	viewDeltaCorrection := math.Max(0, float64(derefInt(d.ViewDeltaCorrection, 0)))
	foldTarget := math.Min(float64(limit), float64(derefInt(d.CompressionTarget, limit)))
	textTarget := math.Max(0, foldTarget-float64(imageReserve)-viewDeltaCorrection)
	refreshImages := func(view []CoreMessage) {
		if d.MeasureImageReserve != nil {
			imageReserve = d.MeasureImageReserve(view)
		}
		textTarget = math.Max(0, foldTarget-float64(imageReserve)-viewDeltaCorrection)
	}
	imageSavingBound := func(ranges []CompressibleRange, view []CoreMessage) int {
		if d.MeasureImageReserve == nil || imageReserve <= 0 {
			return 0
		}
		refToIdx, _ := refMaps(messages, d.Session.State)
		removed := map[string]struct{}{}
		for _, item := range ranges {
			start, startOK := refToIdx[item.StartRef]
			end, endOK := refToIdx[item.EndRef]
			if !startOK || !endOK || start > end {
				continue
			}
			for index := start; index <= end; index++ {
				removed[messages[index].ID] = struct{}{}
			}
		}
		remaining := make([]CoreMessage, 0, len(view))
		for _, message := range view {
			if _, gone := removed[message.ID]; !gone {
				remaining = append(remaining, message)
			}
		}
		return maxInt(0, imageReserve-d.MeasureImageReserve(remaining))
	}
	result := PreflightResult{
		PayloadEstimate: ApplyEstimateCalibration(float64(EstimateCoreMessages(messages)+wireOverhead), kFactor, kOrigin, d.UpstreamOrigin) + float64(imageReserve),
		FitsWindow:      true,
	}
	fitExitForward := false
	if limit <= 0 {
		return result
	}
	if EpochConfirmPending(d.Session) {
		if result.PayloadEstimate+viewDeltaCorrection < float64(limit) {
			d.log("debug", fmt.Sprintf("[preflight] fold epoch confirmation pending for %s — compression paused (verbatim passthrough) until the resent history realigns (#3641)", d.Session.ID))
			return result
		}
		d.log("warn", fmt.Sprintf("[preflight] fold epoch confirmation pending for %s, but the verbatim payload (~%d tokens) exceeds the model window %d — folding the resent history instead of refusing the turn (#6069)", d.Session.ID, int(math.Round(result.PayloadEstimate+viewDeltaCorrection)), limit))
	}
	if d.ExternalSummary == nil && d.ExternalSummaryConfig != nil {
		factory := d.SummaryPlanFactory
		if factory == nil {
			factory = func(raw any, sessionID string) (*ConfiguredSummaryPlan, error) {
				return ConfiguredSummaryPlanFromRail(raw, sessionID)
			}
		}
		plan, err := factory(d.ExternalSummaryConfig, d.Session.ID)
		if err != nil {
			d.log("warn", "[external-summary] configuration unavailable; using legacy preflight: "+err.Error())
		} else if plan != nil {
			d.ExternalSummary = plan
		}
	}
	budget := maxInt(minChunkTokens, int(math.Floor(float64(limit)*chunkFraction)))
	minChars := configMinCompressRange(d.Config)
	maxSummaryLength := configMaxSummaryLength(d.Config)
	minSummaryLength := configMinSummaryLength(d.Config)
	coveredRawIDs := map[string]struct{}{}
	for _, block := range d.Session.State.Blocks {
		if block.Active {
			for _, id := range block.EffectiveMessageIDs {
				coveredRawIDs[id] = struct{}{}
			}
		}
	}
	coveredIdx := func(index int) bool {
		if index < 0 || index >= len(messages) {
			return false
		}
		_, ok := coveredRawIDs[messages[index].ID]
		return ok
	}
	baselineKnown := !d.UnknownBaseline
	countText := func(text string) int {
		if baselineKnown {
			return DefaultCountTokens(text)
		}
		return utf16Units(text)
	}
	currentTokens := float64(d.Session.Stats.LastInputTokens)
	if !baselineKnown {
		currentTokens = float64(EstimateCoreMessagesUpper(messages))
	}
	decisionTokens := float64(0)
	finalUpper := float64(0)
	if !baselineKnown {
		finalUpper = float64(EstimateCoreMessagesUpper(messages))
	}
	startTokens := float64(-1)
	var failure *PreflightFailure
	var lastUnusableDetail *string
	activeConfig := d.Config
	relaxed := false
	relaxedExhaustedDetail := fmt.Sprintf("the payload still exceeds the window after folding everything compressible, including the soft-protected recent zone (last %d messages + most recent user message), which was relaxed under overflow; hard protectedTools remain excluded. Raise the model context window or restart the session to recover.", d.Config.PreserveRecentMessages)
	skipSet := map[string]struct{}{}
	for key := range DeadSkipKeys(d.Session) {
		skipSet[key] = struct{}{}
	}
	skipReasons := make([]string, 0, 8)
	noteSkip := func(reason string) {
		if len(skipReasons) >= 8 {
			return
		}
		trimmed := SafePrefix(reason, 200)
		for _, existing := range skipReasons {
			if existing == trimmed {
				return
			}
		}
		skipReasons = append(skipReasons, trimmed)
	}
	subMinNoted := false
	deadNoted := false
	deadDroppedTotal := 0
	summaryCalls := 0
	budgetHit := false
	transientRetryBudget := transientEmptyRetryBudget
	probeGated := d.ExternalSummary == nil
	probeHost := "?"
	if host := safeHost(d.URL); host != nil {
		probeHost = *host
	}
	probeKey := probeHost + "|" + d.Model
	var probeState *DeterministicProbeState
	if probeGated {
		probeState = ReadDeterministicProbeState(d.Session.Metadata)
	}
	probeDead := probeGated && probeState != nil && probeState.Dead && probeState.Key == probeKey
	if probeDead {
		d.log("info", fmt.Sprintf("[preflight] carrying the dead-probe verdict from a previous turn for %s: at most one canary probe this turn; configure compress.externalSummary or switch the model to restore folding (#2832)", probeKey))
	}
	canarySpent := false
	stickyFailureDetail := fmt.Sprintf("the summary probe path is dead for %s: %d consecutive completions ended normally (end_turn/stop/completed) with zero answer text — the model answered inside its thinking channel or the relay strips text blocks, so every probe bills the span and returns the same empty answer. Restore folding by configuring compress.externalSummary (a working summary model), switching the session's model, or fixing the relay's thinking/text handling (#2832)", probeKey, deterministicEmptyStickyLimit)
	recordDeterministicEmpty := func() {
		if !probeGated {
			return
		}
		state := probeState
		if state == nil || state.Key != probeKey {
			state = &DeterministicProbeState{Key: probeKey}
		}
		state.Strikes++
		if !probeDead && state.Strikes >= deterministicEmptyStickyLimit {
			probeDead = true
			state.Dead = true
			canarySpent = true
			d.log("warn", fmt.Sprintf("[preflight] dead-probe verdict armed: %d consecutive deterministic empty completions (normal stop, zero text) for %s. Every further probe bills the span and returns the same empty answer — stopping further probes this turn (one canary probe per turn until a probe succeeds). Restore folding by configuring compress.externalSummary (a working summary model), switching the session's model, or fixing the relay's thinking/text handling (block fingerprints in the lines above; #2832)", state.Strikes, probeKey))
		}
		probeState = state
		if d.Session.Metadata == nil {
			d.Session.Metadata = map[string]any{}
		}
		d.Session.Metadata[deterministicProbeMetadataKey] = state
	}
	clearDeterministicProbe := func() {
		state := probeState
		if !probeGated || state == nil || state.Key != probeKey {
			return
		}
		d.log("info", fmt.Sprintf("[preflight] summary probe for %s answered with usable text again — clearing the dead-probe verdict (%d strike(s) recorded)", probeKey, state.Strikes))
		delete(d.Session.Metadata, deterministicProbeMetadataKey)
		probeState = nil
		probeDead = false
	}
	rangesTried := 0
	poolQueueDrop := false
	triedKeys := map[string]struct{}{}
	rangesRemaining := 0
	entryLocal := float64(EstimateCoreMessagesUpper(messages)) + float64(imageReserve) + float64(wireOverhead)
	if baselineKnown {
		entryLocal = float64(EstimateCoreMessages(messages)) + float64(imageReserve) + float64(wireOverhead)
	}
	entryTokens := float64(0)
	if baselineKnown {
		entryTokens = float64(d.Session.Stats.LastInputTokens)
	}
	if entryLocal > entryTokens {
		entryTokens = entryLocal
	}
	overshootRatio := 1.0
	if limit > 0 && entryTokens > 0 {
		overshootRatio = entryTokens / float64(limit)
	}
	summaryBudget := minInt(MaxSummaryCallsPerPreflight*2, maxInt(MaxSummaryCallsPerPreflight, int(math.Ceil(float64(MaxSummaryCallsPerPreflight)*overshootRatio))))
	roundBudget := minInt(MaxPreflightRounds*2, maxInt(MaxPreflightRounds, int(math.Ceil(float64(MaxPreflightRounds)*overshootRatio))))
	if summaryBudget > MaxSummaryCallsPerPreflight {
		d.log("warn", fmt.Sprintf("[preflight] payload ~%d tok vs window %d (~%.1fx) — raising summarization budget %d -> %d, rounds %d -> %d", int(entryTokens), limit, overshootRatio, MaxSummaryCallsPerPreflight, summaryBudget, MaxPreflightRounds, roundBudget))
	}
	entryOvershoot := 1.0
	if limit > 0 && entryLocal > 0 {
		entryOvershoot = entryLocal / float64(limit)
	}
	emergencyFold := entryOvershoot > emergencyFoldCoverage
	effectiveRoundCap := roundBudget
	if emergencyFold {
		effectiveRoundCap = emergencyRoundCap
		d.log("warn", fmt.Sprintf("[preflight] payload ~%d tok vs window %d (~%.1fx) exceeds the LLM fold path's coverage bound (%.1fx) — folding with deterministic digests instead of summarization calls; originals stay restorable via decompress (#2383)", int(entryLocal), limit, entryOvershoot, emergencyFoldCoverage))
	}
	foldOrderLogged := false

	tiersEnabled := d.Config.Tiers.Enabled
	tierRecoveryAttempted := false
	eligibleForTierRecovery := func() bool {
		if !tiersEnabled || tierRecoveryAttempted || d.aborted() || emergencyFold {
			return false
		}
		if summaryCalls >= summaryBudget {
			return false
		}
		tier1, tier2 := 0, 0
		for _, block := range d.Session.State.Blocks {
			if !block.Active {
				continue
			}
			if block.Tier == 1 {
				tier1++
			} else if block.Tier == 2 {
				tier2++
			}
		}
		return tier1 >= 2 || tier2 >= 2
	}
	type tierRecoveryResult struct {
		recovered    bool
		callsUsed    int
		netSaved     float64
		honestDetail string
	}
	attemptTierRecovery := func() tierRecoveryResult {
		callsUsed := 0
		netSaved := float64(0)
		var measuredNudge *NudgeDecision
		var est float64
		measureEst := func() float64 {
			turn := d.Core.ProcessTurn(ProcessTurnInput{
				Messages: messages, State: d.Session.State,
				Config:     noEmergencyTruncate(CcrLoopConfig(d.Session, activeConfig)),
				TokenCount: int(math.Round(currentTokens)), RenderTags: RenderStrategyTextOnly,
				ContentStore: ContentStoreOf(d.Session),
			})
			measuredNudge = turn.Nudge
			d.Session.State = turn.State
			AdoptContentStore(d.Session, turn.ContentStore)
			view := ApplyAbsorbView(turn.Messages, turn.State, activeConfig, int(math.Round(currentTokens)))
			refreshImages(view)
			value := ApplyEstimateCalibration(float64(EstimateCoreMessages(view)+wireOverhead), kFactor, kOrigin, d.UpstreamOrigin) + float64(imageReserve)
			result.PayloadEstimate = value
			if !baselineKnown {
				finalUpper = float64(EstimateCoreMessagesUpper(view)) + float64(imageReserve) + float64(wireOverhead)
				currentTokens = math.Max(currentTokens, finalUpper)
			}
			return value
		}
		msgIndex := map[string]int{}
		for index, message := range messages {
			msgIndex[message.ID] = index
		}
		spanExtent := func(ids []string) (int, int) {
			lo, hi := math.MaxInt32, -1
			for _, id := range ids {
				index, ok := msgIndex[id]
				if !ok {
					continue
				}
				if index < lo {
					lo = index
				}
				if index > hi {
					hi = index
				}
			}
			if lo <= hi {
				return lo, hi
			}
			return -1, -1
		}
		spanContent := func(lo int, hi int) string {
			cover := map[string]string{}
			for _, block := range d.Session.State.Blocks {
				if block.Active {
					for _, id := range block.EffectiveMessageIDs {
						cover[id] = block.BlockID
					}
				}
			}
			parts := make([]string, 0, 4)
			index := lo
			for index <= hi {
				message := messages[index]
				coverID, hasCover := cover[message.ID]
				if hasCover {
					var block *CompressionBlock
					for _, candidate := range d.Session.State.Blocks {
						if candidate.BlockID == coverID {
							block = candidate
							break
						}
					}
					if block != nil {
						label := block.BlockID
						if block.Topic != nil {
							label = block.BlockID + ": " + *block.Topic
						}
						parts = append(parts, "[summarized "+label+"]\n"+block.Summary)
					}
					for index <= hi {
						next := messages[index]
						if nextCover, ok := cover[next.ID]; ok && nextCover == coverID {
							index++
							continue
						}
						break
					}
				} else {
					text := ""
					if message.Text != nil {
						text = *message.Text
					}
					parts = append(parts, "["+string(message.Role)+"] "+text)
					index++
				}
			}
			return strings.Join(parts, "\n\n")
		}
		stopReason := "fit"
		exhaustedWhy := ""
		est = measureEst()
		for callsUsed < maxTierDistillCalls && summaryCalls < summaryBudget && est+viewDeltaCorrection >= float64(limit) && !d.aborted() {
			active := make([]*CompressionBlock, 0, len(d.Session.State.Blocks))
			for _, block := range d.Session.State.Blocks {
				if block.Active {
					active = append(active, block)
				}
			}
			tier1 := make([]*CompressionBlock, 0)
			tier2 := make([]*CompressionBlock, 0)
			for _, block := range active {
				if block.Tier == 1 {
					tier1 = append(tier1, block)
				} else if block.Tier == 2 {
					tier2 = append(tier2, block)
				}
			}
			type pool struct {
				tier   int
				blocks []*CompressionBlock
			}
			pools := make([]pool, 0, 2)
			if len(tier1) >= 2 {
				pools = append(pools, pool{tier: 1, blocks: tier1})
			}
			if len(tier2) >= 2 {
				pools = append(pools, pool{tier: 2, blocks: tier2})
			}
			poolProblems := make([]string, 0, 2)
			type positioned struct {
				block *CompressionBlock
				lo    int
				hi    int
			}
			type chosen struct {
				sourceTier int
				first      *CompressionBlock
				last       *CompressionBlock
				lo         int
				hi         int
			}
			var pick *chosen
			for _, currentPool := range pools {
				positionedBlocks := make([]positioned, 0, len(currentPool.blocks))
				for _, block := range currentPool.blocks {
					lo, hi := spanExtent(block.EffectiveMessageIDs)
					if lo >= 0 {
						positionedBlocks = append(positionedBlocks, positioned{block: block, lo: lo, hi: hi})
					}
				}
				sort.SliceStable(positionedBlocks, func(i, j int) bool { return positionedBlocks[i].lo < positionedBlocks[j].lo })
				if len(positionedBlocks) < 2 {
					poolProblems = append(poolProblems, fmt.Sprintf("tier-%d: only %d of %d active block(s) positionable on the wire (need two)", currentPool.tier, len(positionedBlocks), len(currentPool.blocks)))
					continue
				}
				cFirst, cLast, cLo, cHi := -1, -1, -1, -1
				for start := 0; start < len(positionedBlocks) && cLast < 0; start++ {
					lo, hi := positionedBlocks[start].lo, positionedBlocks[start].hi
					lastIdx := start
					for end := start + 1; end < len(positionedBlocks); end++ {
						extLo, extHi := positionedBlocks[end].lo, positionedBlocks[end].hi
						nLo, nHi := minInt(lo, extLo), maxInt(hi, extHi)
						if utf16Units(spanContent(nLo, nHi)) > tierDistillSourceCharBudget {
							break
						}
						lo, hi, lastIdx = nLo, nHi, end
					}
					if lastIdx > start {
						cFirst, cLast, cLo, cHi = start, lastIdx, lo, hi
					}
				}
				if cLast < 0 {
					poolProblems = append(poolProblems, fmt.Sprintf("tier-%d: no two-block span stayed under the %s-character source budget", currentPool.tier, formatThousands(tierDistillSourceCharBudget)))
					continue
				}
				pick = &chosen{sourceTier: currentPool.tier, first: positionedBlocks[cFirst].block, last: positionedBlocks[cLast].block, lo: cLo, hi: cHi}
				break
			}
			if pick == nil {
				stopReason = "exhausted"
				if len(pools) == 0 {
					exhaustedWhy = "no tier held two or more active blocks to distill"
				} else {
					exhaustedWhy = strings.Join(poolProblems, "; ")
				}
				break
			}
			rules := d.Prompts.Tier2DistillRules
			if pick.sourceTier == 2 {
				rules = d.Prompts.Tier3CondenseRules
			}
			sections := CompressPromptSections(nil)
			if d.Surface != nil {
				sections = d.Surface.PromptSections
			}
			system := BuildCompressSystemPrompt(&d.Prompts, MessageTimestampSections(sections, "function")) +
				"\n\n" + rules + fmt.Sprintf("\n\nTASK: The tier-%d block summaries below must be distilled into ONE tier-%d summary because the session context exceeds the model window and raw-message folding alone cannot close the gap. Follow every rule above. Output ONLY the distilled summary text — no preamble, no closing remarks, no tool calls.", pick.sourceTier, pick.sourceTier+1)
			content := spanContent(pick.lo, pick.hi)
			targetKey := previewFoldTargetKey(d.Core, messages, d.Session.State, activeConfig, pick.first.BlockID, pick.last.BlockID)
			if targetKey == nil {
				stopReason = "unavailable"
				break
			}
			outcome, err := summarizeRange(d, content, pick.first.BlockID, pick.last.BlockID, nil, &system)
			if err != nil {
				var httpError *UpstreamHTTPError
				detail := ""
				if errors.As(err, &httpError) {
					snippet := SafePrefix(strings.TrimSpace(httpError.Body), 200)
					detail = fmt.Sprintf("HTTP %d after %d attempt(s)", httpError.Status, httpError.Attempts)
					if snippet != "" {
						detail += ": " + snippet
					}
				} else {
					detail = SafePrefix(err.Error(), 200)
				}
				d.log("warn", fmt.Sprintf("[preflight] tier-%d->%d distillation summary call failed (%s); stopping recovery (#2952)", pick.sourceTier, pick.sourceTier+1, detail))
				stopReason = "unavailable"
				break
			}
			if !outcome.OK() {
				d.log("warn", fmt.Sprintf("[preflight] tier-%d->%d distillation produced no usable summary (%s); stopping recovery (#2952)", pick.sourceTier, pick.sourceTier+1, outcome.Unusable))
				stopReason = "unavailable"
				break
			}
			if next := previewFoldTargetKey(d.Core, messages, d.Session.State, activeConfig, pick.first.BlockID, pick.last.BlockID); next == nil || *next != *targetKey {
				d.log("warn", "[preflight] discarded tier-distillation summary: fold targets changed while awaiting the summary")
				stopReason = "unavailable"
				break
			}
			ctx := &RewriteCtx{Core: d.Core, Config: activeConfig, Messages: messages, Session: d.Session, LastNudge: measuredNudge, Log: func(message string) { d.log("info", message) }}
			topic := fmt.Sprintf("preflight tier-%d distill (#2952)", pick.sourceTier+1)
			fold := ParseCompressInput(map[string]any{"content": []any{map[string]any{
				"startId": pick.first.BlockID, "endId": pick.last.BlockID, "summary": outcome.Summary, "topic": topic,
			}}}, nil, func(string) {})
			applied := d.ApplyRanges(fold, ctx, ApplyRangesOptions{LoopTracking: false})
			if applied.Outcome == "refused" {
				d.log("warn", fmt.Sprintf("[preflight] tier distillation apply refused: %s; stopping recovery (#2952)", SafePrefix(applied.Text, 200)))
				stopReason = "unavailable"
				break
			}
			d.Session.Stats.LastInputTokens += DefaultCountTokens(outcome.Summary)
			after := measureEst()
			gained := est - after
			callsUsed++
			summaryCalls++
			result.CompressedRanges++
			result.SavedTokens += math.Max(0, gained)
			if gained <= 0 {
				d.log("warn", fmt.Sprintf("[preflight] tier-%d->%d distillation netted %.0f tokens (no shrink); stopping recovery (#2952)", pick.sourceTier, pick.sourceTier+1, gained))
				stopReason = "no-shrink"
				break
			}
			netSaved += gained
			est = after
			if est+viewDeltaCorrection < float64(limit) {
				stopReason = "fit"
				break
			}
			d.log("info", fmt.Sprintf("[preflight] tier-%d->%d distillation merged b-range %s..%s into one block; net -%.0f tok, payload ~%d vs window %d (%d/%d calls, #2952)", pick.sourceTier, pick.sourceTier+1, pick.first.BlockID, pick.last.BlockID, gained, int(after), limit, callsUsed, maxTierDistillCalls))
		}
		if stopReason == "fit" && est+viewDeltaCorrection >= float64(limit) {
			stopReason = "cap"
		}
		recovered := est+viewDeltaCorrection < float64(limit)
		if recovered {
			currentTokens = math.Min(currentTokens, est)
		}
		overBy := math.Max(0, est+viewDeltaCorrection-float64(limit))
		why := "a distillation pass produced no further shrink"
		switch stopReason {
		case "exhausted":
			why = "every compression tier is exhausted"
			if exhaustedWhy != "" {
				why = exhaustedWhy
			}
		case "cap":
			why = fmt.Sprintf("the bounded distillation call budget was reached after %d call(s)", callsUsed)
		case "unavailable":
			why = "the distillation summary was unavailable"
		}
		honestDetail := fmt.Sprintf("futile round: folding compressible raw messages plus tier distillation (%d summary call(s), net ~%.0f tokens saved) still leaves the payload ~%.0f tokens over the window — %s. These figures are measured on the post-fold wire view; the separately displayed context total additionally floors on the upstream usage baseline, which also bills the system prompt and tool definitions. Raise the model context window or restart the session.", callsUsed, netSaved, overBy, why)
		return tierRecoveryResult{recovered: recovered, callsUsed: callsUsed, netSaved: netSaved, honestDetail: honestDetail}
	}

	for round := 0; round < effectiveRoundCap; round++ {
		if d.aborted() {
			failure = abortedFailure()
			break
		}
		if poolQueueDrop {
			break
		}
		turn := d.Core.ProcessTurn(ProcessTurnInput{
			Messages: messages, State: d.Session.State,
			Config:     noEmergencyTruncate(CcrLoopConfig(d.Session, activeConfig)),
			TokenCount: int(math.Round(currentTokens)), RenderTags: RenderStrategyTextOnly,
			ContentStore: ContentStoreOf(d.Session),
		})
		d.Session.State = turn.State
		AdoptContentStore(d.Session, turn.ContentStore)
		turn.Messages = ApplyAbsorbView(turn.Messages, turn.State, activeConfig, int(math.Round(currentTokens)))
		baselineFloor := 0
		if len(messages) > 0 {
			if d.Session.Stats.LastInputTokensSource == "usage" || d.Session.Stats.LastInputTokensSource == "overflow-arm" {
				baselineFloor = d.Session.Stats.LastInputTokens
			}
		} else {
			baselineFloor = d.Session.Stats.LastInputTokens
		}
		refreshImages(turn.Messages)
		rawRoundText := float64(EstimateCoreMessages(turn.Messages) + wireOverhead)
		roundText := ApplyEstimateCalibration(rawRoundText, kFactor, kOrigin, d.UpstreamOrigin)
		currentTokens = math.Max(float64(baselineFloor), roundText+float64(imageReserve))
		decisionTokens = math.Max(math.Max(0, float64(baselineFloor-imageReserve)), roundText)
		if !baselineKnown {
			finalUpper = float64(EstimateCoreMessagesUpper(turn.Messages)) + float64(imageReserve) + float64(wireOverhead)
			currentTokens = math.Max(currentTokens, finalUpper)
		}
		result.PayloadEstimate = roundText + float64(imageReserve)
		if startTokens < 0 {
			startTokens = currentTokens
		}
		armedBaseline := d.Session.Stats.LastInputTokensSource == "overflow-arm"
		if (armedBaseline && decisionTokens < textTarget) || (!armedBaseline && roundText < textTarget) {
			fitExitForward = true
			if baselineFloor >= int(textTarget) && !armedBaseline {
				d.log("info", fmt.Sprintf("[preflight] payload fits by its own estimate (~%d/%d target, window %d); stopping instead of folding further despite a higher usage baseline (~%d tok measured under a prior model/route) — forwarding (#4288)", int(math.Round(result.PayloadEstimate)), int(textTarget), limit, baselineFloor))
			}
			if !armedBaseline && float64(baselineFloor) < textTarget && result.PayloadEstimate >= fitForwardEstimateOnlyMargin*float64(limit) {
				d.log("warn", fmt.Sprintf("[preflight] fit-forward on estimate only: ~%d tok vs window %d with no usage measurement backing the fit (baseline ~%d) — the local estimate excludes the system prompt + tool definitions, so upstream may still reject with context overflow; if it does, the overflow-arm rescue folds next turn (#5408/#4288)", int(math.Round(result.PayloadEstimate)), limit, baselineFloor))
			}
			break
		}
		var advertised []CompressibleRange
		if turn.Nudge != nil {
			advertised = turn.Nudge.CompressibleRanges
		}
		viable := ViableRanges(advertised, func(item CompressibleRange) int { return item.Tokens })
		aboveMin := make([]CompressibleRange, 0, len(viable))
		for _, item := range viable {
			chars := item.Tokens * 4
			if item.Chars != nil {
				chars = *item.Chars
			}
			if minChars <= 0 || chars >= minChars {
				aboveMin = append(aboveMin, item)
			}
		}
		ranges := FilterDeadCompressibleRanges(d.Session, aboveMin)
		deadDropped := len(aboveMin) - len(ranges)
		if deadDropped > 0 {
			deadDroppedTotal += deadDropped
			if !deadNoted {
				deadNoted = true
				d.log("debug", fmt.Sprintf("[preflight] %d candidate range(s) suppressed: previously-dead structural verdicts (#2638)", deadDropped))
			}
		}
		if len(ranges) == 0 && len(aboveMin) == 0 && len(viable) > 0 && !subMinNoted {
			subMinNoted = true
			d.log("warn", fmt.Sprintf("[preflight] %d viable range(s) are below minCompressRange (%d chars); none foldable", len(viable), minChars))
			noteSkip(fmt.Sprintf("all %d viable range(s) below minCompressRange (%d chars)", len(viable), minChars))
		}
		rangesRemaining = len(ranges)
		if len(ranges) > 0 {
			result.HadFoldableCandidates = true
		}
		if !emergencyFold || round&31 == 0 {
			d.log("info", fmt.Sprintf("[preflight] round %d/%d: payload ~%d tok vs window %d (deficit %d), %d viable range(s)", round+1, effectiveRoundCap, int(math.Round(result.PayloadEstimate)), limit, int(math.Max(0, math.Round(result.PayloadEstimate-float64(limit)))), len(ranges)))
		}
		if baselineKnown && len(ranges) > 0 {
			gateRefs, _ := refMaps(messages, d.Session.State)
			resolvableMass := func(rs []CompressibleRange) int {
				total := 0
				for _, item := range rs {
					start, startOK := gateRefs[item.StartRef]
					end, endOK := gateRefs[item.EndRef]
					if startOK && endOK && start <= end {
						total += item.Tokens
					}
				}
				return total
			}
			potential := resolvableMass(ranges)
			deficit := result.PayloadEstimate + viewDeltaCorrection - float64(limit)
			if potential > 0 && deficit > 0 && imageSavingBound(ranges, turn.Messages) == 0 && calibrateFoldMass(float64(potential))*futilitySlack < deficit {
				if !relaxed {
					probe := d.Core.ProcessTurn(ProcessTurnInput{
						Messages: messages, State: d.Session.State,
						Config:     noEmergencyTruncate(CcrLoopConfig(d.Session, relaxedConfig(d.Config))),
						TokenCount: int(math.Round(currentTokens)), RenderTags: RenderStrategyTextOnly,
						ContentStore: ContentStoreOf(d.Session),
					})
					var probeRanges []CompressibleRange
					if probe.Nudge != nil {
						probeRanges = probe.Nudge.CompressibleRanges
					}
					relaxedViable := ViableRanges(probeRanges, func(item CompressibleRange) int { return item.Tokens })
					relaxedFiltered := make([]CompressibleRange, 0, len(relaxedViable))
					for _, item := range relaxedViable {
						chars := item.Tokens * 4
						if item.Chars != nil {
							chars = *item.Chars
						}
						if minChars <= 0 || chars >= minChars {
							relaxedFiltered = append(relaxedFiltered, item)
						}
					}
					relaxedRanges := FilterDeadCompressibleRanges(d.Session, relaxedFiltered)
					relaxedPotential := resolvableMass(relaxedRanges)
					if imageSavingBound(relaxedRanges, probe.Messages) > 0 || calibrateFoldMass(float64(relaxedPotential))*futilitySlack >= deficit {
						activeConfig = relaxedConfig(d.Config)
						relaxed = true
						foldTarget = float64(limit)
						textTarget = math.Max(0, foldTarget-float64(imageReserve)-viewDeltaCorrection)
						summaryCalls = 0
						budgetHit = false
						transientRetryBudget = transientEmptyRetryBudget
						d.log("warn", fmt.Sprintf("[preflight] foldable mass outside the protected recent zone (~%d tok) cannot close the %d-tok gap; relaxing soft protection up front and retrying (#1841)", int(calibrateFoldMass(float64(potential))), int(deficit)))
						continue
					}
					potential = relaxedPotential
				}
				zoneNote := ""
				if relaxed {
					zoneNote = ", including the relaxed recent zone"
				}
				if eligibleForTierRecovery() {
					d.log("info", fmt.Sprintf("[preflight] raw-fold pool (~%d tok%s) below deficit (~%d tok); deferring to bounded tier-distillation recovery (#2952)", int(calibrateFoldMass(float64(potential))), zoneNote, int(deficit)))
					break
				}
				deterministic := lastUnusableDetail == nil && !poolQueueDrop
				failure = &PreflightFailure{
					Kind: PreflightFailureExhausted, Deterministic: boolPtrOf(deterministic),
					Detail: fmt.Sprintf("futile round: the maximum possible saving from all foldable content (~%d tokens%s) is below the required reduction (~%d tokens) — no combination of folds can bring the payload under the target. Raise the model context window or restart the session.", int(calibrateFoldMass(float64(potential))), zoneNote, int(deficit)),
				}
				d.log("warn", fmt.Sprintf("[preflight] skipping futile round: max possible saving ~%d tok < required ~%d tok%s; zero summarization calls spent (#1841)", int(calibrateFoldMass(float64(potential))), int(deficit), zoneNote))
				break
			}
		}
		if len(ranges) == 0 {
			if !relaxed && result.PayloadEstimate+viewDeltaCorrection >= float64(limit) {
				activeConfig = relaxedConfig(d.Config)
				relaxed = true
				foldTarget = float64(limit)
				textTarget = math.Max(0, foldTarget-float64(imageReserve)-viewDeltaCorrection)
				summaryCalls = 0
				budgetHit = false
				transientRetryBudget = transientEmptyRetryBudget
				d.log("warn", "[preflight] no compressible ranges outside the protected recent zone; relaxing soft protection (preserveRecentMessages/Tokens -> 0) and retrying")
				continue
			}
			if eligibleForTierRecovery() {
				suffix := ""
				if relaxed {
					suffix = " even with the soft zone relaxed"
				}
				d.log("info", "[preflight] no compressible ranges remain"+suffix+"; deferring to bounded tier-distillation recovery (#2952)")
				break
			}
			detail := "no compressible ranges remain in the conversation"
			if relaxed {
				detail = relaxedExhaustedDetail
			} else if subMinNoted {
				detail = fmt.Sprintf("no foldable compressible ranges remain: all %d viable range(s) are below minCompressRange (%d chars)", len(viable), minChars)
			} else if deadNoted {
				detail = fmt.Sprintf("no foldable compressible ranges remain: %d range(s) carry previously-dead structural verdicts (#2638)", deadDroppedTotal)
			}
			failure = &PreflightFailure{Kind: PreflightFailureExhausted, Deterministic: boolPtrOf(true), Detail: detail}
			break
		}
		zoneBoundary := -1
		if relaxed {
			zoneBoundary = recentZoneBoundaryRef(d, messages, int(math.Round(currentTokens)))
		}
		tierOf := func(item CompressibleRange) int {
			if zoneBoundary >= 0 && refNum(item.EndRef) > zoneBoundary {
				return 2
			}
			return 1
		}
		ordered := append([]CompressibleRange(nil), ranges...)
		sort.SliceStable(ordered, func(i, j int) bool {
			tierI, tierJ := tierOf(ordered[i]), tierOf(ordered[j])
			if tierI != tierJ {
				return tierI < tierJ
			}
			if tierI == 1 && ordered[i].Tokens != ordered[j].Tokens {
				return ordered[i].Tokens > ordered[j].Tokens
			}
			return refNum(ordered[i].StartRef) < refNum(ordered[j].StartRef)
		})
		if !foldOrderLogged && len(ordered) > 0 {
			foldOrderLogged = true
			shown := make([]string, 0, 8)
			for index, item := range ordered {
				if index >= 8 {
					break
				}
				zone := ""
				if tierOf(item) == 2 {
					zone = ", zone"
				}
				shown = append(shown, fmt.Sprintf("%s:%s (%d tok%s)", item.StartRef, item.EndRef, item.Tokens, zone))
			}
			more := ""
			if len(ordered) > 8 {
				more = fmt.Sprintf(", ... (+%d more)", len(ordered)-8)
			}
			d.log("info", "[preflight] fold order (largest first outside the recent zone, #2682): "+strings.Join(shown, ", ")+more)
		}
		appliedThisRound := 0
		futileBail := false
		bailRemaining := float64(0)
		bailDeficit := float64(0)

		renderRange := func(planned *CompressionBlock, mapsIdxToRef map[int]string, emergency bool) (string, []DigestEntry, []string) {
			idxById := map[string]int{}
			for index, message := range messages {
				idxById[message.ID] = index
			}
			byRaw := d.Session.State.MessageRefs.ByRaw
			parts := make([]string, 0, len(planned.DirectMessageIDs))
			entries := make([]DigestEntry, 0, len(planned.DirectMessageIDs))
			dropped := make([]string, 0)
			for _, id := range planned.DirectMessageIDs {
				index, ok := idxById[id]
				if !ok {
					dropped = append(dropped, "message "+id+" not found in current messages")
					continue
				}
				message := messages[index]
				text := ""
				if message.Text != nil {
					text = *message.Text
				}
				var ref *string
				if mapped, ok := byRaw[message.ID]; ok && mapped != "" {
					ref = &mapped
				}
				notes := ImagePlaceholdersForSummary(message, ref)
				if len(notes) > 0 {
					note := strings.Join(notes, " ")
					if text == ImagePlaceholder {
						text = note
					} else if text != "" {
						text = text + "\n" + note
					} else {
						text = note
					}
				}
				if text == "" {
					dropped = append(dropped, "message "+id+" rendered no text")
					continue
				}
				label := string(message.Role)
				switch message.ContentType {
				case ContentTypeToolCall:
					label = "assistant tool-call " + toolNameOr(message.ToolName)
				case ContentTypeToolResult:
					label = "tool result " + toolNameOr(message.ToolName)
				case ContentTypeReasoning:
					label = "assistant reasoning"
				}
				parts = append(parts, "["+label+"]\n"+text)
				if emergency {
					mapped := "?"
					if value, ok := mapsIdxToRef[index]; ok {
						mapped = value
					}
					entries = append(entries, DigestEntry{Ref: mapped, Label: label, Text: text})
				}
			}
			for _, id := range planned.DirectBlockIDs {
				var block *CompressionBlock
				for _, candidate := range d.Session.State.Blocks {
					if candidate.BlockID == id {
						block = candidate
						break
					}
				}
				if block == nil {
					dropped = append(dropped, "child block "+id+" missing from state")
					continue
				}
				label := block.BlockID
				if block.Topic != nil {
					label = block.BlockID + ": " + *block.Topic
				}
				parts = append(parts, "[summarized "+label+"]\n"+block.Summary)
				if emergency {
					entries = append(entries, DigestEntry{Ref: block.BlockID, Label: "summarized " + label, Text: block.Summary})
				}
			}
			return strings.Join(parts, "\n\n"), entries, dropped
		}

		commitFold := func(skipKey string, startRef string, endRef string, summary string, effectiveMessageIDs []string, externalFold bool, targetKey string) bool {
			state := d.Session.State
			preview := d.Core.ApplyCompression(ApplyCompressionInput{
				Messages: messages, State: state, Config: activeConfig,
				Ranges: []ApplyCompressionRange{{StartRef: startRef, EndRef: endRef, Summary: summary}},
			})
			known := map[string]struct{}{}
			for _, block := range state.Blocks {
				known[block.BlockID] = struct{}{}
			}
			var target *CompressionBlock
			for _, block := range preview.State.Blocks {
				if _, ok := known[block.BlockID]; !ok {
					target = block
					break
				}
			}
			if target == nil || foldTargetKey(target, state) != targetKey {
				d.log("warn", "[preflight] discarded summary for "+skipKey+": fold targets changed while awaiting the summary")
				noteSkip(skipKey + ": fold targets changed while awaiting the summary")
				skipSet[skipKey] = struct{}{}
				return false
			}
			ctx := &RewriteCtx{
				Core: d.Core, Config: activeConfig, Messages: messages, Session: d.Session,
				LastNudge: turn.Nudge, Log: func(message string) { d.log("info", message) },
			}
			creditBefore := d.Session.Stats.CompressCreditTokens
			topic := "preflight overflow compress"
			if d.CompressReason != nil && *d.CompressReason == PreflightReasonGrowth {
				topic = "preflight auto-fold (growth)"
			}
			fold := ParseCompressInput(map[string]any{"content": []any{map[string]any{
				"startId": startRef, "endId": endRef, "summary": summary, "topic": topic,
			}}}, nil, func(string) {})
			if externalFold {
				for index := range fold {
					fold[index].CompressCallID = stringPtr(NewExternalCallID())
				}
			}
			applied := d.ApplyRanges(fold, ctx, ApplyRangesOptions{LoopTracking: false})
			if applied.Outcome == "refused" {
				d.log("warn", "[preflight] "+applied.Text)
				cleaned := compressedFailurePrefix.ReplaceAllString(applied.Text, "")
				noteSkip(skipKey + ": apply failed — " + SafePrefix(cleaned, 200))
				skipSet[skipKey] = struct{}{}
				return false
			}
			failure = nil
			compressed := d.Session.Stats.CompressCreditTokens - creditBefore
			folded := compressed
			if !baselineKnown {
				folded = coveredMessageChars(messages, effectiveMessageIDs)
			}
			currentTokens = math.Max(0, currentTokens-float64(folded)+float64(countText(summary)))
			d.Session.Stats.LastInputTokens += DefaultCountTokens(summary)
			appliedThisRound++
			result.CompressedRanges++
			return true
		}

		if !emergencyFold && len(ordered) >= 2 && !budgetHit && d.ExternalSummary != nil {
			type batchNomination struct {
				skipKey             string
				startRef            string
				endRef              string
				content             string
				chunks              []string
				instructions        string
				effectiveMessageIDs []string
				targetKey           string
				spanUnits           int
				offset              int
			}
			nominations := make([]batchNomination, 0, maxPreflightSummaryBatch)
			workTotal := 0
			reservedCalls := 0
			for oi := 0; oi < len(ordered) && len(nominations) < maxPreflightSummaryBatch; oi++ {
				item := ordered[oi]
				skipKey := item.StartRef + ":" + item.EndRef
				if _, skipped := skipSet[skipKey]; skipped {
					continue
				}
				refToIdx, _ := refMaps(messages, d.Session.State)
				startIdx, startOK := refToIdx[item.StartRef]
				endIdx, endOK := refToIdx[item.EndRef]
				if !startOK || !endOK || startIdx > endIdx {
					skipSet[skipKey] = struct{}{}
					why := ""
					if !startOK {
						why = "start ref " + item.StartRef + " is absent from the current messages"
					} else if !endOK {
						why = "end ref " + item.EndRef + " is absent from the current messages"
					} else {
						why = fmt.Sprintf("position resolution inverted the range (%d > %d)", startIdx, endIdx)
					}
					d.log("warn", "[preflight] skipping range "+skipKey+": "+why)
					noteSkip(skipKey + ": " + why)
					continue
				}
				if _, tried := triedKeys[skipKey]; !tried {
					triedKeys[skipKey] = struct{}{}
					rangesTried++
				}
				minUnits := 0
				if !baselineKnown {
					minUnits = minChars
				}
				spans := mergeSubMinimumFragments(messages, splitChunks(messages, startIdx, endIdx, budget, minUnits, countText), minChars, coveredIdx)
				if len(spans) == 0 {
					continue
				}
				current := spans[0]
				_, idxToRef := refMaps(messages, d.Session.State)
				startRef, startRefOK := idxToRef[current.start]
				endRef, endRefOK := idxToRef[current.end]
				if !startRefOK || !endRefOK {
					d.log("warn", fmt.Sprintf("[preflight] dropping span %d..%d of range %s: boundary message has no ref in the current state", current.start, current.end, skipKey))
					noteSkip(fmt.Sprintf("%s: span %d..%d boundary message has no ref", skipKey, current.start, current.end))
					continue
				}
				if refNum(startRef) > refNum(endRef) {
					d.log("warn", fmt.Sprintf("[preflight] normalized reversed range %s–%s → %s–%s (non-monotonic refs after client history rewrite, #1001)", startRef, endRef, endRef, startRef))
					startRef, endRef = endRef, startRef
				}
				preview := d.Core.ApplyCompression(ApplyCompressionInput{
					Messages: messages, State: d.Session.State, Config: activeConfig,
					Ranges: []ApplyCompressionRange{{StartRef: startRef, EndRef: endRef, Summary: strings.Repeat("x", int(math.Max(minSummaryChars, float64(minSummaryLength))))}},
				})
				previousBlockIDs := map[string]struct{}{}
				for _, block := range d.Session.State.Blocks {
					previousBlockIDs[block.BlockID] = struct{}{}
				}
				var planned *CompressionBlock
				for _, block := range preview.State.Blocks {
					if _, ok := previousBlockIDs[block.BlockID]; !ok {
						planned = block
						break
					}
				}
				if planned == nil {
					verdict := SafePrefix(strings.Join(append(append([]string{}, preview.Result.Errors...), preview.Result.Warnings...), "; "), 300)
					if verdict == "" {
						verdict = "the kernel created no block and reported no error"
					}
					d.log("warn", "[preflight] preview rejected range "+skipKey+": "+verdict)
					noteSkip(skipKey + ": preview rejected — " + verdict)
					continue
				}
				content, _, droppedParts := renderRange(planned, nil, false)
				if len(droppedParts) > 0 {
					d.log("debug", fmt.Sprintf("[preflight] range %s: %d part(s) rendered nothing (%s)", skipKey, len(droppedParts), strings.Join(droppedParts[:minInt(3, len(droppedParts))], "; ")))
				}
				if utf16Units(content) == 0 {
					reason := strings.Join(droppedParts[:minInt(5, len(droppedParts))], "; ")
					if reason == "" {
						reason = "all parts empty"
					}
					d.log("warn", "[preflight] planned block for range "+skipKey+" rendered no text: "+reason)
					noteSkip(skipKey + ": planned block rendered no text (" + SafePrefix(reason, 300) + ")")
					continue
				}
				spanUnits := planned.CompressedTokens
				if !baselineKnown {
					spanUnits = coveredMessageChars(messages, planned.EffectiveMessageIDs)
				}
				chunks := SplitSummaryContent(content, budget, countText)
				if summaryCalls+reservedCalls+len(chunks) > summaryBudget {
					break
				}
				reservedCalls += len(chunks)
				var perChunkBudget *int
				if maxSummaryLength > 0 {
					value := int(math.Floor(float64(maxSummaryLength-(len(chunks)-1)*summaryJoinGap) / float64(len(chunks))))
					perChunkBudget = &value
				}
				sections := CompressPromptSections(nil)
				if d.Surface != nil {
					sections = d.Surface.PromptSections
				}
				instructions := BuildCompressSystemPrompt(&d.Prompts, MessageTimestampSections(sections, "function")) +
					"\n\nTASK: The conversation segment below (messages " + startRef + "–" + endRef + ") must be compressed because the session context exceeds the current model's window. Write a tier-1 compression summary of the segment following every rule above. Output ONLY the summary text — no preamble, no closing remarks, no tool calls." +
					SummaryLengthBudgetClause(perChunkBudget, minSummaryChars)
				nominations = append(nominations, batchNomination{
					skipKey: skipKey, startRef: startRef, endRef: endRef, content: content, chunks: chunks,
					instructions: instructions, effectiveMessageIDs: append([]string{}, planned.EffectiveMessageIDs...),
					targetKey: foldTargetKey(planned, d.Session.State), spanUnits: spanUnits, offset: workTotal,
				})
				workTotal += len(chunks)
			}
			if len(nominations) >= 2 {
				summaryCalls += reservedCalls
				workItems := make([]SummaryWork, 0, workTotal)
				for _, nomination := range nominations {
					for _, chunk := range nomination.chunks {
						minCharsValue := minSummaryChars
						maxCharsValue := maxSummaryLength
						workItems = append(workItems, SummaryWork{
							Content: chunk, Instructions: nomination.instructions,
							MinSummaryChars: &minCharsValue, MaxSummaryChars: &maxCharsValue,
						})
					}
				}
				batch := d.ExternalSummary.Summarize(d.ctx(), workItems)
				assembled := make([]*string, len(nominations))
				for index, nomination := range nominations {
					if nomination.offset+len(nomination.chunks) > len(batch.Results) {
						continue
					}
					entries := batch.Results[nomination.offset : nomination.offset+len(nomination.chunks)]
					complete := true
					parts := make([]string, 0, len(entries))
					for _, entry := range entries {
						if entry.Status != "success" {
							complete = false
							break
						}
						parts = append(parts, entry.Summary)
					}
					if !complete {
						continue
					}
					candidate := strings.Join(parts, "\n\n")
					shrinkOK := func(text string) bool {
						return float64(countText(text)) <= float64(nomination.spanUnits)*NetShrinkTolerance
					}
					if maxSummaryLength <= 0 || utf16Units(candidate) <= maxSummaryLength {
						if shrinkOK(candidate) {
							value := candidate
							assembled[index] = &value
						}
						continue
					}
					if utf16Units(candidate) < utf16Units(nomination.content) {
						rescued, ok := truncateSummaryToLimit(candidate, maxSummaryLength, minSummaryLength)
						if ok && shrinkOK(rescued) {
							d.log("warn", fmt.Sprintf("[preflight] range %s: assembled summary %d chars exceeded maxSummaryLength (%d); truncated to %d chars", nomination.skipKey, utf16Units(candidate), maxSummaryLength, utf16Units(rescued)))
							value := rescued
							assembled[index] = &value
						}
					}
				}
				successful := 0
				for _, candidate := range assembled {
					if candidate != nil {
						successful++
					}
				}
				d.log("info", fmt.Sprintf("[external-summary] completed (preflight) %d/%d range(s); calls=%d; %s", successful, len(nominations), len(workItems), DescribeExternalSummaryFailure(batch)))
				if batch.Status == "deadline" {
					allEmpty := true
					for _, entry := range batch.Results {
						if len(entry.Attempts) > 0 {
							allEmpty = false
							break
						}
					}
					if allEmpty {
						poolQueueDrop = true
						d.log("warn", "[external-summary] the whole batch died in the shared pool queue before a single candidate dispatched (deadline, 0 attempts) — pool congestion; stopping this fold instead of queueing further rounds, the next turn retries (#2657 × #2678 fusion)")
					}
				}
				for index, nomination := range nominations {
					candidate := assembled[index]
					if candidate == nil {
						continue
					}
					commitFold(nomination.skipKey, nomination.startRef, nomination.endRef, *candidate, nomination.effectiveMessageIDs, true, nomination.targetKey)
				}
			}
		}

		maxFoldsPerRound := 1
		if emergencyFold {
			maxFoldsPerRound = math.MaxInt32
		}
		for oi := 0; oi < len(ordered) && appliedThisRound < maxFoldsPerRound && !poolQueueDrop; oi++ {
			item := ordered[oi]
			if decisionTokens < textTarget {
				break
			}
			if d.aborted() {
				failure = abortedFailure()
				break
			}
			if budgetHit {
				break
			}
			skipKey := item.StartRef + ":" + item.EndRef
			if _, skipped := skipSet[skipKey]; skipped {
				continue
			}
			if probeGated && probeDead && canarySpent {
				noteSkip(skipKey + ": summary probe path dead for " + probeKey + " — no further probes this turn (#2832)")
				failure = &PreflightFailure{Kind: PreflightFailureExhausted, Detail: stickyFailureDetail}
				break
			}
			refToIdx, _ := refMaps(messages, d.Session.State)
			if baselineKnown && !emergencyFold {
				remaining := 0
				for index := oi; index < len(ordered); index++ {
					candidate := ordered[index]
					if _, skipped := skipSet[candidate.StartRef+":"+candidate.EndRef]; skipped {
						continue
					}
					start, startOK := refToIdx[candidate.StartRef]
					end, endOK := refToIdx[candidate.EndRef]
					if startOK && endOK && start <= end {
						remaining += candidate.Tokens
					}
				}
				deficit := result.PayloadEstimate + viewDeltaCorrection - float64(limit)
				remainingRanges := make([]CompressibleRange, 0)
				for index := oi; index < len(ordered); index++ {
					candidate := ordered[index]
					if _, skipped := skipSet[candidate.StartRef+":"+candidate.EndRef]; !skipped {
						remainingRanges = append(remainingRanges, candidate)
					}
				}
				if remaining > 0 && deficit > 0 && imageSavingBound(remainingRanges, turn.Messages) == 0 && calibrateFoldMass(float64(remaining))*futilitySlack < deficit {
					futileBail = true
					bailRemaining = calibrateFoldMass(float64(remaining))
					bailDeficit = deficit
					d.log("warn", fmt.Sprintf("[preflight] remaining foldable mass (~%d tok) cannot close the ~%d-tok gap; stopping further summarization calls (#1841)", int(bailRemaining), int(deficit)))
					break
				}
			}
			startIdx, startOK := refToIdx[item.StartRef]
			endIdx, endOK := refToIdx[item.EndRef]
			if !startOK || !endOK || startIdx > endIdx {
				skipSet[skipKey] = struct{}{}
				why := ""
				if !startOK {
					why = "start ref " + item.StartRef + " is absent from the current messages"
				} else if !endOK {
					why = "end ref " + item.EndRef + " is absent from the current messages"
				} else {
					why = fmt.Sprintf("position resolution inverted the range (%d > %d)", startIdx, endIdx)
				}
				d.log("warn", "[preflight] skipping range "+skipKey+": "+why)
				noteSkip(skipKey + ": " + why)
				continue
			}
			if _, tried := triedKeys[skipKey]; !tried {
				triedKeys[skipKey] = struct{}{}
				rangesTried++
			}
			minUnits := 0
			if !baselineKnown {
				minUnits = minChars
			}
			chunkSpans := mergeSubMinimumFragments(messages, splitChunks(messages, startIdx, endIdx, budget, minUnits, countText), minChars, coveredIdx)
			spans := make([]span, 0, len(chunkSpans))
			for index := len(chunkSpans) - 1; index >= 0; index-- {
				spans = append(spans, chunkSpans[index])
			}
			for len(spans) > 0 {
				if decisionTokens < textTarget {
					break
				}
				if d.aborted() {
					failure = abortedFailure()
					break
				}
				if budgetHit {
					break
				}
				if probeGated && probeDead && canarySpent {
					noteSkip(skipKey + ": summary probe path dead for " + probeKey + " — remaining sub-span(s) not probed (#2832)")
					skipSet[skipKey] = struct{}{}
					break
				}
				current := spans[len(spans)-1]
				spans = spans[:len(spans)-1]
				_, idxToRef := refMaps(messages, d.Session.State)
				bStart, bEnd, boundsOK := snapToUsableBounds(idxToRef, current.start, current.end)
				if !boundsOK {
					d.log("warn", fmt.Sprintf("[preflight] dropping span %d..%d of range %s: no message carries a usable ref (protected or unreferenced)", current.start, current.end, skipKey))
					noteSkip(fmt.Sprintf("%s: span %d..%d has no usable ref boundary", skipKey, current.start, current.end))
					continue
				}
				startRef, startRefOK := idxToRef[bStart]
				endRef, endRefOK := idxToRef[bEnd]
				if !startRefOK || !endRefOK {
					continue
				}
				cs, ce := bStart, bEnd
				if refNum(startRef) > refNum(endRef) {
					d.log("warn", fmt.Sprintf("[preflight] normalized reversed range %s–%s → %s–%s (non-monotonic refs after client history rewrite, #1001)", startRef, endRef, endRef, startRef))
					startRef, endRef = endRef, startRef
				}
				preview := d.Core.ApplyCompression(ApplyCompressionInput{
					Messages: messages, State: d.Session.State, Config: activeConfig,
					Ranges: []ApplyCompressionRange{{StartRef: startRef, EndRef: endRef, Summary: strings.Repeat("x", int(math.Max(minSummaryChars, float64(minSummaryLength))))}},
				})
				previousBlockIDs := map[string]struct{}{}
				for _, block := range d.Session.State.Blocks {
					previousBlockIDs[block.BlockID] = struct{}{}
				}
				var planned *CompressionBlock
				for _, block := range preview.State.Blocks {
					if _, ok := previousBlockIDs[block.BlockID]; !ok {
						planned = block
						break
					}
				}
				if planned == nil {
					verdict := SafePrefix(strings.Join(append(append([]string{}, preview.Result.Errors...), preview.Result.Warnings...), "; "), 300)
					if verdict == "" {
						verdict = "the kernel created no block and reported no error"
					}
					d.log("warn", "[preflight] preview rejected range "+skipKey+": "+verdict)
					noteSkip(skipKey + ": preview rejected — " + verdict)
					named, structural := ParseStructuralEmptyVerdict(strings.Join(append(append([]string{}, preview.Result.Errors...), preview.Result.Warnings...), "\n"))
					if structural {
						skipSet[skipKey] = struct{}{}
						RecordDeadRange(d.Session, startRef, endRef, named)
					}
					continue
				}
				targetKey := foldTargetKey(planned, d.Session.State)
				content, entries, droppedParts := renderRange(planned, idxToRef, emergencyFold)
				if len(droppedParts) > 0 {
					d.log("debug", fmt.Sprintf("[preflight] range %s: %d part(s) rendered nothing (%s)", skipKey, len(droppedParts), strings.Join(droppedParts[:minInt(3, len(droppedParts))], "; ")))
				}
				if utf16Units(content) == 0 {
					reason := strings.Join(droppedParts[:minInt(5, len(droppedParts))], "; ")
					if reason == "" {
						reason = "all parts empty"
					}
					d.log("warn", "[preflight] planned block for range "+skipKey+" rendered no text: "+reason)
					noteSkip(skipKey + ": planned block rendered no text (" + SafePrefix(reason, 300) + ")")
					continue
				}
				var summary *string
				var outcome *SummaryOutcome
				halved := false
				externalFold := false
				spanUnits := planned.CompressedTokens
				if !baselineKnown {
					spanUnits = coveredMessageChars(messages, planned.EffectiveMessageIDs)
				}
				if emergencyFold {
					shrinkBound := maxInt(minSummaryLength, int(math.Floor(float64(spanUnits)/NetShrinkTolerance)))
					var maxSummary *int
					if maxSummaryLength > 0 {
						maxSummary = &maxSummaryLength
					}
					value := DeterministicDigest(entries, startRef, endRef, DeterministicDigestOptions{
						MaxSummary: maxSummary, MinSummaryLength: minSummaryLength,
						ShrinkBound: shrinkBound, CountText: countText,
					})
					summary = &value
					d.log("info", fmt.Sprintf("[preflight] range %s: deterministic digest fold of %d part(s) -> %d chars, no summarization call (#2383)", skipKey, len(entries), utf16Units(value)))
				} else {
					func() {
						defer func() {
							if recovered := recover(); recovered != nil {
								d.log("warn", "[preflight] summarization failed unexpectedly")
							}
						}()
						parts := make([]string, 0, 4)
						chunks := SplitSummaryContent(content, budget, countText)
						var perChunkBudget *int
						if maxSummaryLength > 0 {
							value := int(math.Floor(float64(maxSummaryLength-(len(chunks)-1)*summaryJoinGap) / float64(len(chunks))))
							perChunkBudget = &value
						}
						for _, chunk := range chunks {
							if summaryCalls >= summaryBudget {
								budgetHit = true
								break
							}
							summaryCalls++
							if probeGated && probeDead {
								canarySpent = true
							}
							part, err := summarizeRange(d, chunk, startRef, endRef, perChunkBudget, nil)
							transientTries := 0
							for err == nil && !part.OK() && part.Transient && transientTries < transientEmptySummaryRetries &&
								transientRetryBudget > 0 && summaryCalls < summaryBudget && !d.aborted() {
								transientTries++
								transientRetryBudget--
								delay := d.backoffMS(transientTries)
								d.log("warn", fmt.Sprintf("[preflight] transient empty summary on %s:%s (%s); retrying same span in %dms (%d/%d)", startRef, endRef, SafePrefix(part.Unusable, 160), delay, transientTries, transientEmptySummaryRetries))
								d.sleep(delay)
								summaryCalls++
								part, err = summarizeRange(d, chunk, startRef, endRef, perChunkBudget, nil)
							}
							if err != nil {
								halved = handleSummaryError(d, err, &failure, &lastUnusableDetail, messages, cs, ce, spanUnits, countText, baselineKnown, minChars, &spans, idxToRef, startRef, endRef)
								if failure != nil || halved {
									break
								}
								continue
							}
							if !part.OK() && part.Deterministic {
								recordDeterministicEmpty()
							}
							if !part.OK() {
								outcome = &part
								break
							}
							if part.External {
								externalFold = true
							} else {
								clearDeterministicProbe()
							}
							parts = append(parts, part.Summary)
						}
						if !budgetHit && outcome == nil && len(parts) == len(chunks) {
							candidate := strings.Join(parts, "\n\n")
							shrinkOK := func(text string) bool {
								return float64(countText(text)) <= float64(spanUnits)*NetShrinkTolerance
							}
							if maxSummaryLength <= 0 || utf16Units(candidate) <= maxSummaryLength {
								if shrinkOK(candidate) {
									summary = &candidate
								} else {
									unusable := fmt.Sprintf("assembled summary (~%d units) does not shrink its range (~%d units) — suspected regurgitation", countText(candidate), spanUnits)
									outcome = &SummaryOutcome{Unusable: unusable}
								}
							} else if utf16Units(candidate) < utf16Units(content) {
								rescued, ok := truncateSummaryToLimit(candidate, maxSummaryLength, minSummaryLength)
								if ok && shrinkOK(rescued) {
									d.log("warn", fmt.Sprintf("[preflight] range %s: assembled summary %d chars exceeded maxSummaryLength (%d); truncated to %d chars", skipKey, utf16Units(candidate), maxSummaryLength, utf16Units(rescued)))
									summary = &rescued
								} else if ok {
									unusable := fmt.Sprintf("assembled summary (~%d units after truncation) does not shrink its range (~%d units) — suspected regurgitation", countText(rescued), spanUnits)
									outcome = &SummaryOutcome{Unusable: unusable}
								} else {
									unusable := fmt.Sprintf("assembled summary (%d chars) exceeds maxSummaryLength (%d) and cannot be truncated to a usable length", utf16Units(candidate), maxSummaryLength)
									outcome = &SummaryOutcome{Unusable: unusable}
								}
							} else {
								unusable := fmt.Sprintf("assembled summary (%d chars) exceeds maxSummaryLength (%d) and is not shorter than the folded content (%d chars)", utf16Units(candidate), maxSummaryLength, utf16Units(content))
								outcome = &SummaryOutcome{Unusable: unusable}
							}
						}
					}()
				}
				if halved {
					continue
				}
				if summary == nil {
					unusableDetail := "unknown"
					if outcome != nil && !outcome.OK() {
						unusableDetail = outcome.Unusable
					}
					if outcome != nil {
						lastUnusableDetail = &unusableDetail
					}
					deterministicUnusable := outcome != nil && outcome.Deterministic
					if deterministicUnusable {
						d.log("warn", fmt.Sprintf("[preflight] range %s got a deterministic empty summary (%s); skipping without halving — a normal stop with zero text is not size-driven (#2832)", skipKey, unusableDetail))
						noteSkip(skipKey + ": deterministic empty summary (" + unusableDetail + ")")
						skipSet[skipKey] = struct{}{}
						break
					}
					floorUnits := 2 * minChars
					if baselineKnown {
						floorUnits = 2 * minChunkTokens
					}
					if ce > cs && spanUnitsOf(messages, cs, ce, countText) >= floorUnits {
						d.log("warn", fmt.Sprintf("[preflight] chunk %s:%s produced no usable summary (%s); retrying with smaller chunks", startRef, endRef, unusableDetail))
						pushSpanHalves(idxToRef, &spans, cs, ce)
						continue
					}
					d.log("warn", fmt.Sprintf("[preflight] range %s produced no usable summary even at minimum size (%s); skipping it", skipKey, unusableDetail))
					noteSkip(skipKey + ": no usable summary even at minimum size (" + unusableDetail + ")")
					skipSet[skipKey] = struct{}{}
					break
				}
				commitFold(skipKey, startRef, endRef, *summary, planned.EffectiveMessageIDs, externalFold, targetKey)
				break
			}
			if appliedThisRound >= maxFoldsPerRound {
				break
			}
			if failure != nil || budgetHit {
				break
			}
		}
		if appliedThisRound == 0 {
			if futileBail && !budgetHit && (relaxed || result.PayloadEstimate+viewDeltaCorrection < float64(limit)) {
				zoneNote := ""
				if relaxed {
					zoneNote = ", including the relaxed recent zone"
				}
				skipNote := ""
				if len(skipReasons) > 0 {
					skipNote = " Skipped: " + strings.Join(skipReasons[:minInt(3, len(skipReasons))], " | ") + "."
				}
				if eligibleForTierRecovery() {
					d.log("info", fmt.Sprintf("[preflight] remaining raw-fold pool (~%d tok%s) below deficit (~%d tok); deferring to bounded tier-distillation recovery (#2952)", int(bailRemaining), zoneNote, int(bailDeficit)))
					break
				}
				deterministic := lastUnusableDetail == nil && !poolQueueDrop
				failure = &PreflightFailure{
					Kind: PreflightFailureExhausted, Deterministic: boolPtrOf(deterministic),
					Detail: fmt.Sprintf("futile round: after the folds so far, the remaining foldable content (~%d tokens%s) cannot close the ~%d-token gap to the target even if every remaining range folded successfully.%s Raise the model context window or restart the session.", int(bailRemaining), zoneNote, int(bailDeficit), skipNote),
				}
				break
			}
			if failure == nil && !budgetHit && !relaxed && result.PayloadEstimate+viewDeltaCorrection >= float64(limit) {
				activeConfig = relaxedConfig(d.Config)
				relaxed = true
				summaryCalls = 0
				budgetHit = false
				transientRetryBudget = transientEmptyRetryBudget
				d.log("warn", "[preflight] no usable ranges outside the protected recent zone; relaxing soft protection (preserveRecentMessages/Tokens -> 0) and retrying")
				continue
			}
			break
		}
	}
	if currentTokens >= float64(limit) && failure == nil {
		if !tierRecoveryAttempted && eligibleForTierRecovery() {
			tierRecoveryAttempted = true
			recovery := attemptTierRecovery()
			status := "not recovered"
			if recovery.recovered {
				status = "recovered"
			}
			d.log("info", fmt.Sprintf("[preflight] tier-distillation recovery finished: %s; %d summary call(s), net ~%d tok saved (#2952)", status, recovery.callsUsed, int(recovery.netSaved)))
			if !recovery.recovered {
				failure = &PreflightFailure{Kind: PreflightFailureExhausted, Detail: recovery.honestDetail}
			}
		}
		if currentTokens >= float64(limit) && failure == nil {
			unusableNote := ""
			if lastUnusableDetail != nil {
				unusableNote = " Last unusable summary: " + SafePrefix(*lastUnusableDetail, 300) + "."
			}
			skipNote := ""
			if len(skipReasons) > 0 {
				skipNote = " Skipped: " + strings.Join(skipReasons[:minInt(3, len(skipReasons))], " | ") + "."
			}
			if budgetHit {
				failure = &PreflightFailure{Kind: PreflightFailureExhausted, Detail: fmt.Sprintf("the preflight summarization budget (%d calls per protection regime) was exhausted before the payload fit the window%s%s", summaryBudget, unusableNote, skipNote)}
			} else if relaxed && result.CompressedRanges > 0 {
				failure = &PreflightFailure{Kind: PreflightFailureExhausted, Deterministic: boolPtrOf(lastUnusableDetail == nil && !poolQueueDrop), Detail: relaxedExhaustedDetail + skipNote}
			} else if result.CompressedRanges == 0 {
				cause := "each was below minCompressRange, had an unusable summary, or failed to apply"
				if poolQueueDrop {
					cause = "the shared summary pool was saturated and no summary call was ever dispatched (scheduler congestion, not a chain failure; auto-fold retries next turn)"
				} else if len(skipReasons) > 0 {
					cause = strings.Join(skipReasons[:minInt(3, len(skipReasons))], " | ")
				}
				deterministic := rangesTried == 0 && !poolQueueDrop && lastUnusableDetail == nil
				if rangesTried == 0 {
					failure = &PreflightFailure{Kind: PreflightFailureExhausted, Deterministic: boolPtrOf(deterministic), Detail: "no viable range could be compressed: " + cause + unusableNote}
				} else {
					failure = &PreflightFailure{Kind: PreflightFailureExhausted, Deterministic: boolPtrOf(deterministic), Detail: fmt.Sprintf("no range could be compressed across %d viable range%s: %s%s", rangesTried, pluralS(rangesTried), cause, unusableNote)}
				}
			} else {
				failure = &PreflightFailure{Kind: PreflightFailureExhausted, Detail: fmt.Sprintf("the compress budget was exhausted after %d rounds%s%s", effectiveRoundCap, unusableNote, skipNote)}
			}
		}
	}
	result.RangesRemaining = rangesRemaining
	saved := startTokens - currentTokens
	if startTokens < 0 {
		saved = 0
	}
	result.SavedTokens = math.Max(0, saved)
	if d.aborted() {
		failure = abortedFailure()
	}
	if (currentTokens >= float64(limit) && !fitExitForward) || (failure != nil && failure.Kind == PreflightFailureAborted) {
		result.Failure = failure
	}
	result.FitsWindow = result.PayloadEstimate+viewDeltaCorrection < float64(limit)
	if d.ExternalSummary != nil {
		stats := d.ExternalSummary.Stats()
		result.ExternalDispatch = &ExternalDispatch{Calls: stats.Calls, Attempts: stats.Attempts}
	}
	return result
}

// handleSummaryError ports the multi-arm catch around summarizeRange in the
// serial walk. It installs a failure, or pushes halved spans for a size-driven
// 400/413 rejection.
func handleSummaryError(d *PreflightDeps, err error, failure **PreflightFailure, lastUnusableDetail **string, messages []CoreMessage, cs int, ce int, spanUnits int, countText func(string) int, baselineKnown bool, minChars int, spans *[]span, idxToRef map[int]string, startRef string, endRef string) bool {
	var httpError *UpstreamHTTPError
	if errors.As(err, &httpError) {
		transient := IsTransientUpstreamError(httpError.Status, httpError.Body)
		shapeRejection := IsCredentialShapeRejection(httpError.Status, httpError.Body)
		bodySnippet := SafePrefix(strings.TrimSpace(httpError.Body), 200)
		detail := fmt.Sprintf("the summarization call was rejected by the upstream (HTTP %d)", httpError.Status)
		if httpError.Status == 429 {
			detail = "the summarization call was rate-limited by the upstream (HTTP 429)"
			if shapeRejection {
				detail = `the summarization call was rejected with HTTP 429 (rate_limit_error "Error") — suspected credential-shape rejection rather than a rate limit (the upstream requires a request attribute missing from the summary call, e.g. the client's billing-attribution system block; #2189)`
			}
		} else if bodySnippet != "" {
			detail += ": " + bodySnippet
		}
		retryable := transient
		if shapeRejection {
			retryable = false
		}
		*failure = &PreflightFailure{Kind: PreflightFailureUpstream, Status: intPtrOf(httpError.Status), Retryable: boolPtrOf(retryable), Detail: detail}
		d.log("warn", fmt.Sprintf("[preflight] summarization failed: HTTP %d after %d attempt(s)", httpError.Status, httpError.Attempts))
		floorUnits := 2 * minChars
		if baselineKnown {
			floorUnits = 2 * minChunkTokens
		}
		if (httpError.Status == 400 || httpError.Status == 413) && !transient && ce > cs && spanUnitsOf(messages, cs, ce, countText) >= floorUnits {
			value := fmt.Sprintf("HTTP %d: %s", httpError.Status, bodySnippet)
			*lastUnusableDetail = &value
			d.log("warn", fmt.Sprintf("[preflight] chunk %s:%s rejected with HTTP %d; retrying with smaller chunks", startRef, endRef, httpError.Status))
			pushSpanHalves(idxToRef, spans, cs, ce)
			*failure = nil
			return true
		}
		return false
	}
	if d.aborted() {
		*failure = abortedFailure()
		d.log("warn", "[preflight] summarization aborted: client disconnected")
		return false
	}
	var transport *SummaryTransportError
	if errors.As(err, &transport) {
		caNote := ""
		if IsTLSTrustCode(transport.Code) {
			caNote = " — " + TLSTrustRemediation()
		}
		item := &PreflightFailure{Kind: PreflightFailureUpstream, Detail: "the summarization call failed: " + transport.Message + caNote}
		if !transport.Aborted {
			item.Retryable = boolPtrOf(true)
		}
		*failure = item
		d.log("warn", "[preflight] summarization failed: "+transport.Message)
		return false
	}
	*failure = &PreflightFailure{Kind: PreflightFailureUpstream, Detail: "the summarization call failed unexpectedly"}
	d.log("warn", "[preflight] summarization failed unexpectedly")
	return false
}

func abortedFailure() *PreflightFailure {
	return &PreflightFailure{Kind: PreflightFailureAborted, Detail: "the client disconnected during preflight compression"}
}

func recentZoneBoundaryRef(d *PreflightDeps, messages []CoreMessage, tokenCount int) int {
	probe := d.Core.ProcessTurn(ProcessTurnInput{
		Messages: messages, State: d.Session.State,
		Config:     noEmergencyTruncate(CcrLoopConfig(d.Session, d.Config)),
		TokenCount: tokenCount, RenderTags: RenderStrategyTextOnly,
		ContentStore: ContentStoreOf(d.Session),
	})
	boundary := -1
	if probe.Nudge != nil {
		for _, item := range probe.Nudge.CompressibleRanges {
			if number := refNum(item.EndRef); number > boundary {
				boundary = number
			}
		}
	}
	return boundary
}

func toolNameOr(name *string) string {
	if name == nil {
		return "?"
	}
	return *name
}

func maxInt(a int, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a int, b int) int {
	if a < b {
		return a
	}
	return b
}

// formatThousands mirrors toLocaleString("en-US") for the source-budget line.
func formatThousands(value int) string {
	digits := fmt.Sprintf("%d", value)
	var builder strings.Builder
	first := len(digits) % 3
	if first > 0 {
		builder.WriteString(digits[:first])
	}
	for index := first; index < len(digits); index += 3 {
		if builder.Len() > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(digits[index : index+3])
	}
	return builder.String()
}
