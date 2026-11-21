package acp

import (
	"math"
	"sort"
	"strconv"
	"strings"
)

// This file ports the process-turn pipeline nodes and the nudge decision from
// kernel/src/compress.ts.

// ProcessTurn mirrors processTurn.
func (c *core) ProcessTurn(input ProcessTurnInput) ProcessTurnResult {
	_ = ValidateConfig(input.Config)
	contentStore := input.ContentStore
	if contentStore == nil {
		contentStore = CreateContentStore()
	}
	ctx := &PipelineContext{
		Config:           &input.Config,
		TokenCount:       input.TokenCount,
		TokenCountSource: input.TokenCountSource,
		CountTokens:      c.countTokens,
		ContentStore:     contentStore,
	}
	effects := make(map[string]any)
	if input.ApplyView != nil {
		effects["applyView"] = input.ApplyView
	}
	initial := &NodeIO{Messages: input.Messages, State: input.State, Effects: effects}
	strategy := input.RenderTags
	if strategy == "" {
		strategy = RenderStrategyAll
	}
	nodes := c.buildNodes(strategy)
	inboundIDs := make([]string, len(input.Messages))
	for i, message := range input.Messages {
		inboundIDs[i] = message.ID
	}
	result := runPipeline(nodes, initial, ctx)
	deadRefs := result.State.DeadRefs
	if len(deadRefs) > 0 {
		inboundSet := make(map[string]struct{}, len(inboundIDs))
		for _, id := range inboundIDs {
			inboundSet[id] = struct{}{}
		}
		kept := make([]string, 0, len(deadRefs))
		for _, ref := range deadRefs {
			rawID, ok := result.State.MessageRefs.ByRef[ref]
			if ok {
				if _, inbound := inboundSet[rawID]; inbound {
					continue
				}
			}
			kept = append(kept, ref)
		}
		deadRefs = kept
	}
	nextState := *result.State
	nextState.LastPassIDs = inboundIDs
	nextState.DeadRefs = deadRefs

	output := ProcessTurnResult{
		Messages: result.Messages,
		State:    &nextState,
	}
	if nudge, ok := result.Effects["nudge"].(*NudgeDecision); ok {
		output.Nudge = nudge
	}
	if terminal, ok := result.Effects["terminalEscape"].(*TerminalEscapeSignal); ok {
		output.TerminalEscape = terminal
	}
	if skipped, ok := result.Effects["truncationSkipped"].(string); ok {
		output.TruncationSkipped = skipped
	}
	if ccr, ok := result.Effects["ccr"].(*CcrEffect); ok && ccr.Store != nil {
		output.ContentStore = ccr.Store
	} else {
		output.ContentStore = contentStore
	}
	return output
}

// Retrieve mirrors core.retrieve.
func (c *core) Retrieve(input ApplyRetrieveInput) ApplyRetrieveResult {
	return ApplyRetrieve(input)
}

// Decompress mirrors core.decompress.
func (c *core) Decompress(blockID string, state *CompressionState) *CompressionBlock {
	return BlockByID(state, blockID)
}

// Search mirrors core.search.
func (c *core) Search(query string, state *CompressionState) []*CompressionBlock {
	terms := splitJSWhitespace(strings.ToLower(query))
	if len(terms) == 0 {
		return []*CompressionBlock{}
	}
	type scored struct {
		block *CompressionBlock
		score float64
	}
	entries := make([]scored, 0)
	for _, block := range ActiveBlocks(state) {
		score := scoreRelevance(block, terms)
		if score > 0 {
			entries = append(entries, scored{block: block, score: score})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].score > entries[j].score })
	out := make([]*CompressionBlock, len(entries))
	for i, entry := range entries {
		out[i] = entry.block
	}
	return out
}

// Status mirrors core.status.
func (c *core) Status(state *CompressionState, tokenCount int, config Config) StatusReport {
	active := ActiveBlocks(state)
	usage := 0.0
	if config.ModelContextLimit > 0 {
		usage = float64(tokenCount) / float64(config.ModelContextLimit)
	}
	return StatusReport{
		ContextUsage:      usage,
		TokenCount:        tokenCount,
		ModelContextLimit: config.ModelContextLimit,
		ActiveBlocks:      len(active),
		TotalBlocks:       len(state.Blocks),
		TokensCompressed:  state.Stats.TokensCompressed,
		Breakdown: map[string]int{
			"active":         len(active),
			"total":          len(state.Blocks),
			"storedMessages": state.Stats.StoredCount,
			"retrievals":     state.Stats.RetrievalCount,
		},
	}
}

// DefaultNodes mirrors core.defaultNodes.
func (c *core) DefaultNodes() []*PipelineNode {
	return c.buildNodes(RenderStrategyAll)
}

func (c *core) buildNodes(strategy RenderStrategy) []*PipelineNode {
	base := []*PipelineNode{
		reconcileLiveIDsNode,
		createStampTimestampsNode(c.timestampsOn, c.now),
		assignRefsNode,
		syncBlocksNode,
		pruneNode,
		PreTransformSnapshotNode,
		CcrStoreNode,
		absorbHideNode,
		crushNode,
		absorbPromptNode,
		filterNode,
		hideCompressCallsNode,
		ViewLatchNode,
		recommendNode,
		nudgeNode,
		emergencyTruncateNode,
	}
	if strategy == RenderStrategyNone {
		return base
	}
	return append(base, CreateRenderRefsNode(strategy, c.timestampsOn))
}

func runPipeline(nodes []*PipelineNode, initial *NodeIO, ctx *PipelineContext) *NodeIO {
	io := initial
	for _, node := range nodes {
		if node == nil {
			continue
		}
		if node.Enabled != nil && !node.Enabled(io, ctx) {
			continue
		}
		io = node.Run(io, ctx)
	}
	return io
}

var reconcileLiveIDsNode = &PipelineNode{
	Name: "reconcile-live-ids",
	Run: func(io *NodeIO, _ *PipelineContext) *NodeIO {
		next := *io
		next.Messages = RemintCoveredLiveIDs(io.Messages, io.State)
		return &next
	},
}

func createStampTimestampsNode(enabled bool, now func() int64) *PipelineNode {
	if !enabled {
		return &PipelineNode{Name: "stamp-timestamps", Run: func(io *NodeIO, _ *PipelineContext) *NodeIO { return io }}
	}
	return &PipelineNode{
		Name: "stamp-timestamps",
		Run: func(io *NodeIO, _ *PipelineContext) *NodeIO {
			stamps := make(map[string]int64)
			for key, value := range io.State.TSStamps {
				stamps[key] = value
			}
			knownIDs := io.State.MessageRefs.ByRaw
			changed := false
			hwmFresh := io.State.TimestampsHighWaterRefSeq == 0
			hwm := io.State.TimestampsHighWaterRefSeq
			if hwmFresh {
				hwm = HighestUsedIndex(io.State.MessageRefs)
			}
			suppressed := io.State.SuppressMintingOnce
			messages := make([]CoreMessage, len(io.Messages))
			for i, message := range io.Messages {
				messages[i] = message
				if message.ID == "" || strings.HasPrefix(message.ID, RetrievedIDPrefix) {
					continue
				}
				if stamped, ok := stamps[message.ID]; ok {
					if message.TS != nil && *message.TS == stamped {
						continue
					}
					cur, known := knownIDs[message.ID]
					seq, okSeq := -1, false
					if known {
						seq, okSeq = RefToIndex(cur)
					}
					if !okSeq || seq <= hwm {
						continue
					}
					changed = true
					value := stamped
					messages[i].TS = &value
					continue
				}
				var carried *int64
				if message.TS != nil {
					value := *message.TS
					carried = &value
				}
				var ts *int64
				if carried != nil {
					ts = carried
				} else if !suppressed {
					if _, known := knownIDs[message.ID]; !known {
						value := now()
						ts = &value
					}
				}
				if ts == nil {
					continue
				}
				stamps[message.ID] = *ts
				changed = true
				messages[i].TS = ts
			}
			if !changed && !hwmFresh && !suppressed {
				return io
			}
			nextState := *io.State
			nextState.TSStamps = stamps
			nextState.TimestampsHighWaterRefSeq = hwm
			if suppressed {
				nextState.SuppressMintingOnce = false
			}
			next := *io
			next.Messages = messages
			next.State = &nextState
			return &next
		},
	}
}

var assignRefsNode = &PipelineNode{
	Name: "assign-refs",
	Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
		config := *ctx.Config
		hasProtection := len(config.ProtectedTools) > 0 || config.IsToolProtected != nil ||
			config.IsMessageProtected != nil || len(config.ProtectedLatestTools) > 0
		var latest *LatestProtected
		if hasProtection {
			value := CollectLatestProtected(io.Messages, config)
			latest = &value
		}
		hasPathPatterns := false
		for _, pattern := range config.ProtectedTools {
			if strings.Contains(pattern, "/") {
				hasPathPatterns = true
				break
			}
		}
		failedCompressCallIDs := collectFailedCompressCallIDs(io.Messages, config)
		var pathProtectedCallIDs map[string]struct{}
		if hasProtection && hasPathPatterns {
			pathProtectedCallIDs = collectProtectedToolCallIDs(io.Messages, config)
		}
		protectedFn := func(message CoreMessage) bool {
			if HasUnrecoverableMediaPayload(message) {
				return true
			}
			if !hasProtection {
				return false
			}
			if pathProtectedCallIDs != nil {
				if isMessageProtectedWithPairing(message, config, pathProtectedCallIDs, failedCompressCallIDs) {
					return true
				}
			} else if isMessageProtected(message, config, failedCompressCallIDs) {
				return true
			}
			if latest != nil && IsMessageLatestProtected(message, *latest) {
				return true
			}
			return false
		}
		refResult, err := AssignRefs(io.Messages, AssignRefsOptions{
			Existing:    io.State.MessageRefs,
			NextIndex:   HighestUsedIndex(io.State.MessageRefs) + 1,
			IsProtected: protectedFn,
			ShouldSkip: func(message CoreMessage) bool {
				return strings.HasPrefix(message.ID, RetrievedIDPrefix)
			},
		})
		if err != nil {
			return io
		}
		migratedRefs := make([]string, 0)
		for _, id := range refResult.MigratedIDs {
			if ref, ok := refResult.Map.ByRaw[id]; ok && ref != BlockedRef {
				migratedRefs = append(migratedRefs, ref)
			}
		}
		nextState := *io.State
		nextState.MessageRefs = refResult.Map
		if len(migratedRefs) > 0 {
			merged := make([]string, 0)
			seen := make(map[string]struct{})
			for _, ref := range io.State.RenderDeferredRefs {
				if _, exists := seen[ref]; exists {
					continue
				}
				seen[ref] = struct{}{}
				merged = append(merged, ref)
			}
			for _, ref := range migratedRefs {
				if _, exists := seen[ref]; exists {
					continue
				}
				seen[ref] = struct{}{}
				merged = append(merged, ref)
			}
			nextState.RenderDeferredRefs = merged
		}
		next := *io
		next.State = &nextState
		return &next
	},
}

var syncBlocksNode = &PipelineNode{
	Name: "sync-blocks",
	Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
		synced := SyncBlocks(io.Messages, io.State)
		AdvanceSurvival(synced.State, ctx.Config.PromotionThreshold)
		next := *io
		next.State = synced.State
		return &next
	},
}

var pruneNode = &PipelineNode{
	Name: "prune",
	Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
		var isCompressTool func(string) bool
		if ctx.Config.IsCompressTool != nil {
			isCompressTool = ctx.Config.IsCompressTool
		}
		pruned := Prune(io.Messages, io.State, PruneOptions{IsCompressTool: isCompressTool})
		effects := make(map[string]any, len(io.Effects)+1)
		for key, value := range io.Effects {
			effects[key] = value
		}
		effects["originalMessages"] = io.Messages
		next := *io
		next.Messages = pruned
		next.Effects = effects
		return &next
	},
}

var absorbHideNode = &PipelineNode{
	Name:    "absorb-hide",
	Enabled: func(io *NodeIO, _ *PipelineContext) bool { return len(io.State.Absorbed) > 0 },
	Run: func(io *NodeIO, _ *PipelineContext) *NodeIO {
		next := *io
		next.Messages = HideAbsorbedMessages(io.Messages, io.State)
		return &next
	},
}

var crushNode = &PipelineNode{
	Name: "crush",
	Enabled: func(_ *NodeIO, ctx *PipelineContext) bool {
		return ctx.Config.Crush != nil && ctx.Config.Crush.Enabled &&
			ctx.Config.Absorb != nil && ctx.Config.Absorb.Enabled
	},
	Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
		applied := ApplyCrushToMessages(io.Messages, *ctx.Config, ctx.TokenCount, ctx.CountTokens)
		effects := make(map[string]any, len(io.Effects)+2)
		for key, value := range io.Effects {
			effects[key] = value
		}
		effects["crushCount"] = applied.CrushedCount
		effects["crushDistilledCount"] = applied.DistilledCount
		next := *io
		next.Messages = applied.Messages
		next.Effects = effects
		return &next
	},
}

var absorbPromptNode = &PipelineNode{
	Name: "absorb-prompt",
	Enabled: func(_ *NodeIO, ctx *PipelineContext) bool {
		return ctx.Config.Absorb != nil && ctx.Config.Absorb.Enabled
	},
	Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
		applied := AppendAbsorbPrompts(io.Messages, io.State, *ctx.Config, ctx.TokenCount, ctx.CountTokens)
		effects := make(map[string]any, len(io.Effects)+1)
		for key, value := range io.Effects {
			effects[key] = value
		}
		effects["absorbPromptedCount"] = applied.PromptedCount
		next := *io
		next.Messages = applied.Messages
		next.Effects = effects
		return &next
	},
}

var filterNode = &PipelineNode{
	Name: "filter",
	Enabled: func(_ *NodeIO, ctx *PipelineContext) bool {
		return ctx.Config.MessageFilters != nil && ctx.Config.MessageFilters.Enabled &&
			len(ListMessageFilters()) > 0
	},
	Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
		applied := ApplyMessageFilters(io.Messages, ctx.Config.MessageFilters)
		next := *io
		next.Messages = applied.Messages
		return &next
	},
}

var hideCompressCallsNode = &PipelineNode{
	Name: "hide-compress-calls",
	Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
		var isCompressTool func(string) bool
		if ctx.Config.IsCompressTool != nil {
			isCompressTool = ctx.Config.IsCompressTool
		}
		hidden := HideConsumedCompressCalls(io.State, io.Messages, isCompressTool)
		nextState := *io.State
		if hidden.HiddenOrphanRefs != nil {
			nextState.HiddenOrphanRefs = hidden.HiddenOrphanRefs
		} else {
			nextState.HiddenOrphanRefs = []string{}
		}
		nextState.PendingOrphanSweepMinRef = nil
		if len(hidden.NewlySweptCallIDs) > 0 {
			merged := make([]string, 0)
			seen := make(map[string]struct{})
			for _, id := range io.State.SweptOrphanCallIDs {
				if _, exists := seen[id]; exists {
					continue
				}
				seen[id] = struct{}{}
				merged = append(merged, id)
			}
			for _, id := range hidden.NewlySweptCallIDs {
				if _, exists := seen[id]; exists {
					continue
				}
				seen[id] = struct{}{}
				merged = append(merged, id)
			}
			nextState.SweptOrphanCallIDs = merged
		}
		next := *io
		next.Messages = hidden.Messages
		next.State = &nextState
		return &next
	},
}

var recommendNode = &PipelineNode{
	Name: "recommend",
	Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
		protectedRefs := ComputeProtectedRefs(io.Messages, io.State, *ctx.Config, ctx.CountTokens)
		screenArray := io.Messages
		if value, ok := io.Effects["applyView"].([]CoreMessage); ok && value != nil {
			screenArray = value
		} else if value, ok := io.Effects["originalMessages"].([]CoreMessage); ok && value != nil {
			screenArray = value
		}
		contextRanges := BuildCompressibleRanges(io.Messages, io.State, *ctx.Config, protectedRefs, ctx.CountTokens, screenArray)
		nothingToCompress := len(contextRanges.Compressible) == 0
		recommendedRanges := ScreenRecommendedUnits(
			MergeRangesToThreshold(contextRanges.Compressible, ctx.Config.Compress.MinCompressRange),
			screenArray,
			io.State,
			*ctx.Config,
			ComputeProtectedRefs(screenArray, io.State, *ctx.Config, ctx.CountTokens),
		)
		recommendation := &Recommendation{
			ContextRanges:     contextRanges,
			RecommendedRanges: recommendedRanges,
			NothingToCompress: nothingToCompress,
		}
		effects := make(map[string]any, len(io.Effects)+1)
		for key, value := range io.Effects {
			effects[key] = value
		}
		effects["recommendation"] = recommendation
		next := *io
		next.Effects = effects
		return &next
	},
}

var nudgeNode = &PipelineNode{
	Name: "nudge-inject",
	Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
		var recommendation *Recommendation
		if value, ok := io.Effects["recommendation"].(*Recommendation); ok {
			recommendation = value
		}
		nudge := decideNudge(nudgeInput{
			tokenCount:       ctx.TokenCount,
			tokenCountSource: ctx.TokenCountSource,
			config:           *ctx.Config,
			state:            io.State,
			messages:         io.Messages,
			recommendation:   recommendation,
			countTokens:      ctx.CountTokens,
		})

		stamped := io.State.Nudge
		if stamped.LastPerMessageNudgeTokens == 0 || float64(ctx.TokenCount) < stamped.LastPerMessageNudgeTokens {
			stamped.LastPerMessageNudgeTokens = float64(ctx.TokenCount)
		}
		if stamped.LastNudgeShownTokens > 0 && float64(ctx.TokenCount) < stamped.LastNudgeShownTokens {
			stamped.LastNudgeShownTokens = float64(ctx.TokenCount)
		}
		drifted := false
		for _, stamp := range stamped.LastShownByTier {
			if stamp > float64(ctx.TokenCount) {
				drifted = true
				break
			}
		}
		if drifted {
			lowered := make(map[int]float64, len(stamped.LastShownByTier))
			for tier, stamp := range stamped.LastShownByTier {
				value := math.Min(stamp, float64(ctx.TokenCount))
				lowered[tier] = value
			}
			stamped.LastShownByTier = lowered
		}
		if nudge.ShouldInject {
			stamped.LastNudgeShownTokens = float64(ctx.TokenCount)
			if nudge.Tier != nil {
				next := make(map[int]float64, len(stamped.LastShownByTier)+1)
				for tier, stamp := range stamped.LastShownByTier {
					next[tier] = stamp
				}
				next[*nudge.Tier] = float64(ctx.TokenCount)
				stamped.LastShownByTier = next
			}
			if nudge.Tier != nil && *nudge.Tier == 1 {
				value := nudge.Breakdown.PendingT1
				stamped.LastT1FirePending = &value
			}
		}
		nextState := *io.State
		nextState.Nudge = stamped
		effects := make(map[string]any, len(io.Effects)+1)
		for key, value := range io.Effects {
			effects[key] = value
		}
		effects["nudge"] = nudge
		next := *io
		next.State = &nextState
		next.Effects = effects
		return &next
	},
}

var emergencyTruncateNode = &PipelineNode{
	Name: "emergency-truncate",
	Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
		usage := 0.0
		if ctx.Config.ModelContextLimit > 0 {
			usage = float64(ctx.TokenCount) / float64(ctx.Config.ModelContextLimit)
		}
		prevStreak := 0
		if io.State.TerminalStreak != nil {
			prevStreak = *io.State.TerminalStreak
		}
		storedLatch := io.State.EmergencyTruncateLatch
		latch := make([]EmergencyTruncateLatchEntry, 0, len(storedLatch))
		for _, entry := range storedLatch {
			if entry.Ref == BlockedRef {
				continue
			}
			latch = append(latch, entry)
		}
		liveRefs := make(map[string]struct{})
		for _, message := range io.Messages {
			ref, ok := io.State.MessageRefs.ByRaw[message.ID]
			if ok && ref != BlockedRef {
				liveRefs[ref] = struct{}{}
			}
		}
		latchLive := make([]EmergencyTruncateLatchEntry, 0, len(latch))
		for _, entry := range latch {
			if _, live := liveRefs[entry.Ref]; live {
				latchLive = append(latchLive, entry)
			}
		}
		messages := io.Messages
		replaySaved := 0
		if len(latch) > 0 {
			byRef := make(map[string]string, len(latch))
			for _, entry := range latch {
				byRef[entry.Ref] = entry.Text
			}
			messages = make([]CoreMessage, len(io.Messages))
			for i, message := range io.Messages {
				messages[i] = message
				ref, ok := io.State.MessageRefs.ByRaw[message.ID]
				if !ok || ref == BlockedRef {
					continue
				}
				clipped, ok := byRef[ref]
				if !ok {
					continue
				}
				current := ""
				if message.Text != nil {
					current = *message.Text
				}
				if clipped == current {
					continue
				}
				saved := ctx.CountTokens(current) - ctx.CountTokens(clipped)
				if saved > 0 {
					replaySaved += saved
				}
				messages[i].Text = stringPtr(clipped)
			}
		}
		if usage < ctx.Config.Truncate.Threshold {
			if len(storedLatch) == 0 && prevStreak == 0 {
				return io
			}
			next := *io
			next.Messages = messages
			nextState := *io.State
			zero := 0
			nextState.TerminalStreak = &zero
			if len(latchLive) > 0 {
				nextState.EmergencyTruncateLatch = latchLive
			} else {
				nextState.EmergencyTruncateLatch = nil
			}
			next.State = &nextState
			return &next
		}
		remaining := ctx.TokenCount - replaySaved
		if remaining < 0 {
			remaining = 0
		}
		trunc := TruncateLargeToolOutputs(messages, remaining, *ctx.Config, ctx.CountTokens, TruncateOptions{
			ProtectRecentMessages: intPtr(ctx.Config.PreserveRecentMessages),
			IncludeTextMessages:   true,
		})
		nudge, hasNudge := io.Effects["nudge"].(*NudgeDecision)
		minBenefit := 0.0
		maxPending := 0.0
		if hasNudge {
			minBenefit = nudge.Breakdown.MinPressureBenefit
			maxPending = nudge.Breakdown.MaxPending
		}
		noViable := hasNudge && func() bool {
			if minBenefit > 0 {
				return maxPending < minBenefit
			}
			return maxPending <= 0
		}()
		stuck := noViable && trunc.SavedTokens <= 0
		streak := 0
		if stuck {
			streak = prevStreak + 1
		}
		escapeAfter := 3
		if ctx.Config.Truncate.TerminalEscapeAfter != nil {
			escapeAfter = *ctx.Config.Truncate.TerminalEscapeAfter
		}
		triggered := stuck && escapeAfter > 0 && streak >= escapeAfter

		effects := make(map[string]any, len(io.Effects)+1)
		for key, value := range io.Effects {
			effects[key] = value
		}
		effects["truncatedCount"] = trunc.TruncatedCount
		percent := int(math.Floor(usage*100 + 0.5))
		if trunc.SavedTokens <= 0 {
			if trunc.CandidatesFound == 0 {
				effects["truncationSkipped"] = "emergency-truncate ran at " + strconv.Itoa(percent) +
					"% usage but found no truncatable content (no oversized tool-result or text message outside the last " +
					strconv.Itoa(ctx.Config.PreserveRecentMessages) + " messages)"
			} else {
				effects["truncationSkipped"] = "emergency-truncate found " + strconv.Itoa(trunc.CandidatesFound) +
					" candidate(s) at " + strconv.Itoa(percent) + "% usage but none were large enough to save tokens"
			}
		}
		if triggered {
			effects["terminalEscape"] = &TerminalEscapeSignal{
				Message: "Usage at " + strconv.Itoa(percent) + "% (" + strconv.Itoa(ctx.TokenCount) + "/" +
					strconv.Itoa(ctx.Config.ModelContextLimit) +
					" tokens) persists with nothing compressible above the benefit floor and no truncatable content: compression cannot reduce this context below the limit. Start a new session or use native compaction.",
				Usage:             usage,
				TokenCount:        ctx.TokenCount,
				ModelContextLimit: ctx.Config.ModelContextLimit,
				StuckEvents:       streak,
			}
		}
		clips := make([]EmergencyTruncateLatchEntry, 0)
		for _, id := range trunc.TruncatedIDs {
			ref, ok := io.State.MessageRefs.ByRaw[id]
			if !ok || ref == BlockedRef {
				continue
			}
			var clippedText *string
			for _, message := range trunc.Messages {
				if message.ID == id {
					clippedText = message.Text
					break
				}
			}
			if clippedText != nil {
				clips = append(clips, EmergencyTruncateLatchEntry{Ref: ref, Text: *clippedText})
			}
		}
		clipRefs := make(map[string]struct{}, len(clips))
		for _, clip := range clips {
			clipRefs[clip.Ref] = struct{}{}
		}
		nextLatch := make([]EmergencyTruncateLatchEntry, 0, len(latchLive)+len(clips))
		for _, entry := range latchLive {
			if _, replaced := clipRefs[entry.Ref]; replaced {
				continue
			}
			nextLatch = append(nextLatch, entry)
		}
		nextLatch = append(nextLatch, clips...)
		if len(nextLatch) > maxTruncateLatch {
			nextLatch = nextLatch[len(nextLatch)-maxTruncateLatch:]
		}
		next := *io
		next.Messages = trunc.Messages
		nextState := *io.State
		nextState.TerminalStreak = &streak
		if len(nextLatch) > 0 {
			nextState.EmergencyTruncateLatch = nextLatch
		} else {
			nextState.EmergencyTruncateLatch = nil
		}
		next.State = &nextState
		next.Effects = effects
		return &next
	},
}

func scoreRelevance(block *CompressionBlock, terms []string) float64 {
	topic := ""
	if block.Topic != nil {
		topic = strings.ToLower(*block.Topic)
	}
	summary := strings.ToLower(block.Summary)
	score := 0.0
	for _, term := range terms {
		topicHits := countOccurrences(topic, term)
		if topicHits > 0 {
			score += math.Min(float64(topicHits)*0.15, 0.45)
		}
		summaryHits := countOccurrences(summary, term)
		if summaryHits > 0 {
			score += math.Min(float64(summaryHits)*0.04, 0.2)
		}
	}
	return math.Min(score, 1)
}

func countOccurrences(haystack, needle string) int {
	if haystack == "" || needle == "" {
		return 0
	}
	count := 0
	position := 0
	for {
		index := strings.Index(haystack[position:], needle)
		if index == -1 {
			return count
		}
		count++
		position += index + len(needle)
	}
}

// --- nudge -----------------------------------------------------------------

type nudgeInput struct {
	tokenCount       int
	tokenCountSource string
	config           Config
	state            *CompressionState
	messages         []CoreMessage
	recommendation   *Recommendation
	countTokens      TokenCountFn
}

type tierPending struct {
	Pending      int
	TargetBlocks []*CompressionBlock
}

func resolveAdaptiveGrowth(modelContextLimit int, nudge NudgeConfig) int {
	if modelContextLimit <= 0 {
		return int(nudge.GrowthFloor)
	}
	return int(math.Min(
		nudge.GrowthCap,
		math.Max(nudge.GrowthFloor, math.Round(float64(modelContextLimit)*nudge.GrowthRatio)),
	))
}

func resolveMinPressureBenefit(modelContextLimit int, nudge NudgeConfig) int {
	if nudge.MinPressureBenefitTokens != nil {
		return int(*nudge.MinPressureBenefitTokens)
	}
	return int(math.Max(5000, math.Round(float64(modelContextLimit)*0.01)))
}

func pendingByTier(state *CompressionState, recommendation *Recommendation, countTokens TokenCountFn, minCompressRange int) map[int]tierPending {
	out := make(map[int]tierPending)
	merged := []CompressibleRange{}
	if recommendation != nil {
		merged = recommendation.RecommendedRanges
	}
	effective := merged
	if minCompressRange > 0 {
		filtered := make([]CompressibleRange, 0, len(merged))
		for _, r := range merged {
			if rangeChars(r) >= minCompressRange {
				filtered = append(filtered, r)
			}
		}
		effective = filtered
	}
	pendingT1 := 0
	for _, r := range effective {
		pendingT1 += r.Tokens
	}
	out[1] = tierPending{Pending: pendingT1, TargetBlocks: []*CompressionBlock{}}
	active := make([]*CompressionBlock, 0)
	for _, block := range ActiveBlocks(state) {
		if block.Retired != nil && *block.Retired {
			continue
		}
		active = append(active, block)
	}
	t1 := make([]*CompressionBlock, 0)
	t2 := make([]*CompressionBlock, 0)
	for _, block := range active {
		if block.Tier == 1 {
			t1 = append(t1, block)
		}
		if block.Tier == 2 {
			t2 = append(t2, block)
		}
	}
	pendingT2 := 0
	for _, block := range t1 {
		pendingT2 += countTokens(block.Summary)
	}
	out[2] = tierPending{Pending: pendingT2, TargetBlocks: t1}
	pendingT3 := 0
	for _, block := range t2 {
		pendingT3 += countTokens(block.Summary)
	}
	out[3] = tierPending{Pending: pendingT3, TargetBlocks: t2}
	return out
}

func decideNudge(input nudgeInput) *NudgeDecision {
	config := input.config
	state := input.state
	tokenCount := input.tokenCount
	recommendation := input.recommendation
	countTokens := input.countTokens
	limit := config.ModelContextLimit
	usage := 0.0
	if limit > 0 {
		usage = float64(tokenCount) / float64(limit)
	}
	nudgeGrowthTokens := resolveAdaptiveGrowth(limit, config.Nudge)
	minPressureBenefit := resolveMinPressureBenefit(limit, config.Nudge)

	overLimit := usage >= config.Nudge.MaxContextLimitPct
	emergencyOverride := usage >= config.Nudge.EmergencyThresholdPct
	pressure := overLimit || emergencyOverride

	estimateHoldStreak := 0
	if input.tokenCountSource == "estimate" {
		if state.Nudge.EstimateHoldStreak != nil {
			estimateHoldStreak = *state.Nudge.EstimateHoldStreak
		}
		estimateHoldStreak++
	}
	if estimateHoldStreak > 0 {
		state.Nudge.EstimateHoldStreak = &estimateHoldStreak
	} else {
		state.Nudge.EstimateHoldStreak = nil
	}
	maxEstimateHoldRounds := 2
	if config.Nudge.MaxEstimateHoldRounds != nil {
		maxEstimateHoldRounds = int(math.Floor(float64(*config.Nudge.MaxEstimateHoldRounds)))
	}
	if maxEstimateHoldRounds < 0 {
		maxEstimateHoldRounds = 0
	}
	requireUsage := true
	if config.Nudge.RequireUsageSampleForPressure != nil {
		requireUsage = *config.Nudge.RequireUsageSampleForPressure
	}
	pressureDeferredNoSample := pressure && input.tokenCountSource == "estimate" &&
		requireUsage && estimateHoldStreak <= maxEstimateHoldRounds

	baseline := state.Nudge.LastPerMessageNudgeTokens
	hadPendingNudge := state.Nudge.LastNudgeShownTokens > 0
	hasPendingNudge := hadPendingNudge
	effectiveThreshold := float64(nudgeGrowthTokens)
	if hasPendingNudge {
		effectiveThreshold = math.Floor(float64(nudgeGrowthTokens) / 2)
	}
	growthReference := float64(tokenCount)
	if state.Nudge.LastNudgeShownTokens > 0 {
		growthReference = state.Nudge.LastNudgeShownTokens
	} else if baseline > 0 {
		growthReference = baseline
	}
	growthFloor := math.Max(config.Nudge.MinGrowthFloor, config.Nudge.MinGrowthRatio*float64(nudgeGrowthTokens))
	growthSinceReference := float64(tokenCount) - growthReference

	tiers := pendingByTier(state, recommendation, countTokens, config.Compress.MinCompressRange)

	tier2Threshold := int(math.Floor(float64(nudgeGrowthTokens)*config.Nudge.Tier2GrowthMultiplier + 0.5))
	if config.Nudge.Tier2GrowthMultiplier == 0 {
		tier2Threshold = int(math.Floor(float64(nudgeGrowthTokens)*1.5 + 0.5))
	}
	tierThresholds := map[int]int{
		1: nudgeGrowthTokens,
		2: tier2Threshold,
		3: tier2Threshold,
	}
	if config.Nudge.TierGrowthTokens != nil {
		if config.Nudge.TierGrowthTokens.T1 != nil {
			tierThresholds[1] = int(*config.Nudge.TierGrowthTokens.T1)
		}
		if config.Nudge.TierGrowthTokens.T2 != nil {
			tierThresholds[2] = int(*config.Nudge.TierGrowthTokens.T2)
		}
		if config.Nudge.TierGrowthTokens.T3 != nil {
			tierThresholds[3] = int(*config.Nudge.TierGrowthTokens.T3)
		}
	}

	var injectedTier *int
	injectedReason := ""
	bestPending := 0.0
	t1Eff := float64(tiers[1].Pending)
	t2Pen := float64(tiers[2].Pending)
	t3Pen := float64(tiers[3].Pending)
	maxPending := math.Max(0, math.Max(t1Eff, math.Max(t2Pen, t3Pen)))
	t1HarvestStall := config.Tiers.Enabled && state.Nudge.T1HarvestStall != nil && *state.Nudge.T1HarvestStall
	stallEscalated := false
	firstSightMassReady := state.Nudge.LastNudgeShownTokens == 0 && baseline == 0 &&
		usage >= config.Nudge.MinContextLimitPct &&
		math.Max(t1Eff, math.Max(t2Pen, t3Pen)) >= float64(nudgeGrowthTokens)

	absorbedDebt := 0.0
	if state.Nudge.AbsorbedDebt != nil {
		absorbedDebt = *state.Nudge.AbsorbedDebt
	}
	absorbCount := 0
	if state.Nudge.AbsorbCount != nil {
		absorbCount = *state.Nudge.AbsorbCount
	}
	repeatAbsorbs := absorbCount >= 2
	payableDebt := 0.0
	if repeatAbsorbs {
		payableDebt = absorbedDebt
	}
	backlogDrainReady := repeatAbsorbs && absorbedDebt > 0 &&
		state.Nudge.LastNudgeShownTokens == 0 &&
		math.Max(t1Eff, math.Max(t2Pen, t3Pen)) >= 2*float64(tierThresholds[1]) &&
		usage >= config.Nudge.MinContextLimitPct
	growthReady := firstSightMassReady || backlogDrainReady ||
		growthSinceReference+payableDebt >= growthFloor
	t2Count := len(tiers[2].TargetBlocks)
	t3Count := len(tiers[3].TargetBlocks)
	t2CountReady := t2Count >= config.Tiers.Tier2Trigger
	t3CountReady := t3Count >= config.Tiers.Tier3Trigger

	if pressure {
		candidates := make([]int, 0, 3)
		if !(t1HarvestStall && math.Max(t2Pen, t3Pen) >= float64(minPressureBenefit)) {
			candidates = append(candidates, 1)
		}
		if config.Tiers.Enabled {
			candidates = append(candidates, 2, 3)
		}
		var best *int
		for _, tier := range candidates {
			pending := float64(tiers[tier].Pending)
			if pending > bestPending {
				bestPending = pending
				value := tier
				best = &value
			}
		}
		if best != nil && bestPending >= float64(minPressureBenefit) && !pressureDeferredNoSample {
			injectedTier = best
			stallEscalated = t1HarvestStall && *best != 1
			label := "OVER-LIMIT"
			if emergencyOverride {
				label = "EMERGENCY"
			}
			if *best == 1 {
				injectedReason = label + " T1: max effective pending " + strconv.Itoa(int(bestPending)) +
					", usage " + strconv.Itoa(int(math.Floor(usage*100+0.5))) + "%"
			} else {
				injectedReason = label + " T" + strconv.Itoa(*best) + " distill: max pending " + strconv.Itoa(int(bestPending)) +
					" (T1 effective " + strconv.Itoa(int(t1Eff)) + ", T2 " + strconv.Itoa(int(t2Pen)) +
					", T3 " + strconv.Itoa(int(t3Pen)) + "), usage " + strconv.Itoa(int(math.Floor(usage*100+0.5))) + "%"
			}
		}
	} else if growthReady {
		if t1HarvestStall && t3Pen >= float64(tierThresholds[3]) && t3Pen > t2Pen {
			lastShown := state.Nudge.LastShownByTier[3]
			cadenceMet := lastShown == 0 || float64(tokenCount)-lastShown >= growthFloor
			if cadenceMet {
				value := 3
				injectedTier = &value
				stallEscalated = true
				suffix := " (1.5x)"
				if config.Nudge.TierGrowthTokens != nil && config.Nudge.TierGrowthTokens.T3 != nil {
					suffix = ""
				}
				injectedReason = "T3 condense ready: " + strconv.Itoa(len(tiers[3].TargetBlocks)) +
					" tier-2 blocks (" + strconv.Itoa(int(t3Pen)) + " tokens) >= " + strconv.Itoa(tierThresholds[3]) +
					suffix + " and > T2 " + strconv.Itoa(int(t2Pen)) + ", usage " +
					strconv.Itoa(int(math.Floor(usage*100+0.5))) + "%"
			}
		}
		if injectedTier == nil && t1HarvestStall && t2Pen >= float64(tierThresholds[2]) {
			lastShown := state.Nudge.LastShownByTier[2]
			cadenceMet := lastShown == 0 || float64(tokenCount)-lastShown >= growthFloor
			if cadenceMet {
				value := 2
				injectedTier = &value
				stallEscalated = true
				suffix := " (1.5x)"
				if config.Nudge.TierGrowthTokens != nil && config.Nudge.TierGrowthTokens.T2 != nil {
					suffix = ""
				}
				injectedReason = "T2 distill ready: " + strconv.Itoa(len(tiers[2].TargetBlocks)) +
					" tier-1 blocks (" + strconv.Itoa(int(t2Pen)) + " tokens) >= " + strconv.Itoa(tierThresholds[2]) +
					suffix + ", usage " + strconv.Itoa(int(math.Floor(usage*100+0.5))) + "%"
			}
		}
		if injectedTier == nil && t1Eff >= float64(tierThresholds[1]) {
			value := 1
			injectedTier = &value
			injectedReason = "T1 effective " + strconv.Itoa(int(t1Eff)) + " >= " + strconv.Itoa(tierThresholds[1]) +
				", growth " + strconv.Itoa(int(growthSinceReference)) + ", usage " +
				strconv.Itoa(int(math.Floor(usage*100+0.5))) + "%"
		} else if injectedTier == nil && config.Tiers.Enabled &&
			(t2CountReady || (t2Pen >= float64(tierThresholds[2]) && t2Pen > t1Eff)) {
			lastShown := state.Nudge.LastShownByTier[2]
			cadenceMet := lastShown == 0 || float64(tokenCount)-lastShown >= growthFloor
			if cadenceMet {
				value := 2
				injectedTier = &value
				if t2CountReady {
					injectedReason = "T2 distill ready: " + strconv.Itoa(t2Count) + " tier-1 blocks >= tier2Trigger " +
						strconv.Itoa(config.Tiers.Tier2Trigger) + " (" + strconv.Itoa(int(t2Pen)) + " tokens), usage " +
						strconv.Itoa(int(math.Floor(usage*100+0.5))) + "%"
				} else {
					suffix := " (1.5x)"
					if config.Nudge.TierGrowthTokens != nil && config.Nudge.TierGrowthTokens.T2 != nil {
						suffix = ""
					}
					injectedReason = "T2 distill ready: " + strconv.Itoa(len(tiers[2].TargetBlocks)) +
						" tier-1 blocks (" + strconv.Itoa(int(t2Pen)) + " tokens) >= " + strconv.Itoa(tierThresholds[2]) +
						suffix + " and > T1 effective " + strconv.Itoa(int(t1Eff)) + ", usage " +
						strconv.Itoa(int(math.Floor(usage*100+0.5))) + "%"
				}
			}
		} else if injectedTier == nil && config.Tiers.Enabled &&
			(t3CountReady || (t3Pen >= float64(tierThresholds[3]) && t3Pen > t2Pen && t3Pen > t1Eff)) {
			lastShown := state.Nudge.LastShownByTier[3]
			cadenceMet := lastShown == 0 || float64(tokenCount)-lastShown >= growthFloor
			if cadenceMet {
				value := 3
				injectedTier = &value
				if t3CountReady {
					injectedReason = "T3 condense ready: " + strconv.Itoa(t3Count) + " tier-2 blocks >= tier3Trigger " +
						strconv.Itoa(config.Tiers.Tier3Trigger) + " (" + strconv.Itoa(int(t3Pen)) + " tokens), usage " +
						strconv.Itoa(int(math.Floor(usage*100+0.5))) + "%"
				} else {
					suffix := " (1.5x)"
					if config.Nudge.TierGrowthTokens != nil && config.Nudge.TierGrowthTokens.T3 != nil {
						suffix = ""
					}
					injectedReason = "T3 condense ready: " + strconv.Itoa(len(tiers[3].TargetBlocks)) +
						" tier-2 blocks (" + strconv.Itoa(int(t3Pen)) + " tokens) >= " + strconv.Itoa(tierThresholds[3]) +
						suffix + " and > T2 " + strconv.Itoa(int(t2Pen)) + " and > T1 effective " +
						strconv.Itoa(int(t1Eff)) + ", usage " + strconv.Itoa(int(math.Floor(usage*100+0.5))) + "%"
				}
			}
		}
	}

	shouldInject := injectedTier != nil
	if shouldInject && firstSightMassReady {
		injectedReason += " [first-sight mass]"
	}
	if shouldInject && stallEscalated {
		injectedReason += " [T1 harvest stall]"
	}

	reason := ""
	if injectedTier != nil {
		reason = injectedReason
	} else if pressure && pressureDeferredNoSample {
		label := "OVER-LIMIT"
		if emergencyOverride {
			label = "EMERGENCY"
		}
		reason = label + ": usage " + strconv.Itoa(int(math.Floor(usage*100+0.5))) +
			"% but the meter reading is estimate-grade (no billing sample landed this cycle, max pending " +
			strconv.Itoa(int(maxPending)) + ") — pressure injection held (estimate round " +
			strconv.Itoa(estimateHoldStreak) + " of " + strconv.Itoa(maxEstimateHoldRounds) +
			") until a usage-grade reading decides or the estimate-hold backstop elapses; hard-overflow backstop unaffected"
	} else if pressure {
		label := "OVER-LIMIT"
		if emergencyOverride {
			label = "EMERGENCY"
		}
		if bestPending == 0 {
			reason = label + ": usage " + strconv.Itoa(int(math.Floor(usage*100+0.5))) +
				"% but no tier has effective compressible content (T1 effective " + strconv.Itoa(int(t1Eff)) +
				", T2 " + strconv.Itoa(int(t2Pen)) + ", T3 " + strconv.Itoa(int(t3Pen)) +
				") — nudge suppressed to avoid offering ranges below minCompressRange"
		} else {
			reason = label + ": usage " + strconv.Itoa(int(math.Floor(usage*100+0.5))) +
				"% but max pending " + strconv.Itoa(int(bestPending)) + " < min benefit " + strconv.Itoa(minPressureBenefit) +
				" tokens (T1 effective " + strconv.Itoa(int(t1Eff)) + ", T2 " + strconv.Itoa(int(t2Pen)) +
				", T3 " + strconv.Itoa(int(t3Pen)) +
				") — suppressed: rewriting below the benefit floor reclaims almost nothing while usage stays high; truncate.threshold remains the safety valve"
		}
	} else {
		eligible := []int{1}
		if config.Tiers.Enabled {
			eligible = []int{1, 2, 3}
		}
		countReady := func(tier int) bool {
			if tier == 2 {
				return t2Count >= config.Tiers.Tier2Trigger
			}
			if tier == 3 {
				return t3Count >= config.Tiers.Tier3Trigger
			}
			return false
		}
		ready := make([]string, 0)
		readyCount := make([]string, 0)
		for _, tier := range eligible {
			pending := tiers[tier].Pending
			if pending >= tierThresholds[tier] {
				ready = append(ready, "T"+strconv.Itoa(tier)+" "+strconv.Itoa(pending))
			} else if countReady(tier) {
				value := t2Count
				if tier == 3 {
					value = t3Count
				}
				readyCount = append(readyCount, "T"+strconv.Itoa(tier)+" "+strconv.Itoa(value)+" blocks (count)")
			}
		}
		readyAll := append(ready, readyCount...)
		readyHint := ""
		if len(readyAll) > 0 {
			readyHint = ", ready: " + strings.Join(readyAll, ", ")
		}
		blocked := make([]string, 0)
		for _, tier := range eligible {
			pending := tiers[tier].Pending
			lastShown := state.Nudge.LastShownByTier[tier]
			if (pending >= tierThresholds[tier] || countReady(tier)) && lastShown > 0 &&
				float64(tokenCount)-lastShown < growthFloor {
				blocked = append(blocked, "T"+strconv.Itoa(tier)+" (cadence)")
			}
		}
		blockedHint := ""
		if len(blocked) > 0 {
			blockedHint = ", blocked: " + strings.Join(blocked, ", ")
		}
		minTierThreshold := tierThresholds[1]
		if tierThresholds[2] < minTierThreshold {
			minTierThreshold = tierThresholds[2]
		}
		if tierThresholds[3] < minTierThreshold {
			minTierThreshold = tierThresholds[3]
		}
		pendingShort := maxPending < float64(minTierThreshold)
		growthShort := growthSinceReference < growthFloor
		parts := make([]string, 0, 2)
		if pendingShort {
			parts = append(parts, "max compressible "+strconv.Itoa(int(maxPending))+" < threshold "+strconv.Itoa(minTierThreshold))
		}
		if growthShort {
			switch {
			case absorbedDebt > 0 && !repeatAbsorbs:
				parts = append(parts, "growth "+strconv.Itoa(int(growthSinceReference))+" + absorbed "+
					strconv.Itoa(int(absorbedDebt))+" held (single abort, #5293) < floor "+strconv.Itoa(int(growthFloor)))
			case payableDebt > 0:
				parts = append(parts, "growth "+strconv.Itoa(int(growthSinceReference))+" + absorbed "+
					strconv.Itoa(int(absorbedDebt))+" across "+strconv.Itoa(absorbCount)+" aborts < floor "+
					strconv.Itoa(int(growthFloor)))
			default:
				parts = append(parts, "growth "+strconv.Itoa(int(growthSinceReference))+" < floor "+strconv.Itoa(int(growthFloor)))
			}
		}
		if len(parts) == 0 {
			parts = append(parts, "max compressible "+strconv.Itoa(int(maxPending))+", growth "+
				strconv.Itoa(int(growthSinceReference)))
		}
		reason = strings.Join(parts, "; ") + readyHint + blockedHint
	}

	ctxBreakdown := computeContextBreakdown(input.messages, tokenCount, int(growthSinceReference), countTokens)

	compressibleRanges := []CompressibleRange{}
	protectedRanges := []ProtectedRange{}
	if recommendation != nil {
		compressibleRanges = recommendation.RecommendedRanges
		protectedRanges = recommendation.ContextRanges.Protected
	}
	tierTargetBlocks := []*CompressionBlock{}
	if injectedTier != nil {
		tierTargetBlocks = tiers[*injectedTier].TargetBlocks
	}
	return &NudgeDecision{
		ShouldInject:       shouldInject,
		Reason:             reason,
		CompressibleRanges: compressibleRanges,
		ProtectedRanges:    protectedRanges,
		ActiveBlockSpans:   ActiveBlockSpans(state),
		TierTargetBlocks:   tierTargetBlocks,
		ContextUsage:       usage,
		Tier:               injectedTier,
		Breakdown: NudgeBreakdown{
			Usage:                    usage,
			Growth:                   growthSinceReference,
			GrowthReference:          growthReference,
			EffectiveThreshold:       effectiveThreshold,
			NudgeGrowthTokens:        float64(nudgeGrowthTokens),
			GrowthFloor:              growthFloor,
			HasPendingNudge:          boolFloat(hasPendingNudge),
			OverLimit:                boolFloat(overLimit),
			EmergencyOverride:        boolFloat(emergencyOverride),
			PendingT1:                t1Eff,
			PendingT2:                t2Pen,
			PendingT3:                t3Pen,
			MaxPending:               maxPending,
			PressureDeferredNoSample: boolFloat(pressureDeferredNoSample),
			EstimateHoldStreak:       float64(estimateHoldStreak),
			MinPressureBenefit:       float64(minPressureBenefit),
		},
		ContextBreakdown: &ctxBreakdown,
	}
}

func boolFloat(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

func computeContextBreakdown(messages []CoreMessage, total, growth int, countTokens TokenCountFn) ContextBreakdown {
	if countTokens == nil {
		countTokens = func(text string) int { return (utf16Units(text) + 3) / 4 }
	}
	system, tool, summaries, code, text := 0, 0, 0, 0, 0
	for _, message := range messages {
		tokens := CountMessageTokens(message, countTokens)
		if message.Text != nil && strings.HasPrefix(*message.Text, SummaryHeader) {
			summaries += tokens
		} else if IsToolMessage(message) {
			tool += tokens
		} else if message.Role == RoleSystem {
			system += tokens
		} else if message.Text != nil && strings.Contains(*message.Text, "```") {
			code += tokens
		} else {
			text += tokens
		}
	}
	return ContextBreakdown{System: system, Tool: tool, Summaries: summaries, Code: code, Text: text, Total: total, Growth: growth}
}
