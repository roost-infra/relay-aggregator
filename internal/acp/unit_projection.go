package acp

import (
	"sort"
	"strconv"
	"strings"
)

// This file ports kernel/src/unit-projection.ts: the one definition of "can
// this range fold" shared by apply and recommend (#3236).

// UnitProjectionInput mirrors UnitProjectionInput.
type UnitProjectionInput struct {
	Messages              []CoreMessage
	State                 *CompressionState
	Config                Config
	StartRef              string
	EndRef                string
	PreExistingCoverage   map[string]struct{}
	ProtectedMessageIDs   map[string]struct{} // REF ids (mNNNNN)
	Warnings              *[]string
	Shared                *ProjectionShared
	ExcludeNestedBlockIDs map[string]struct{}
}

// UnitProjectionFatal mirrors UnitProjectionFatal: Kind is "zone" or "split".
type UnitProjectionFatal struct {
	Kind string
	Err  error
}

// UnitProjection mirrors UnitProjection.
type UnitProjection struct {
	Fatal               *UnitProjectionFatal
	RangeMessageIDs     []string
	SkippedCarrierIDs   []string
	NestedBlockIDs      []string
	ConsumedBlockIDs    []string
	EffectiveMessageIDs *orderedSet
	DirectMessageIDs    []string
	FilteredIDs         []string
	WithdrawnIDs        *orderedSet
	SplitTurnCount      int
	SplitPairCount      int
	TargetTier          int
	OutputTier          int
	IsBlockBoundary     bool
}

// ProjectionShared mirrors ProjectionShared (#5337 option A).
type ProjectionShared struct {
	ByID                  map[string]int
	LiveCarrierIDs        map[string]struct{}
	FailedCompressCallIDs map[string]struct{}
	LatestProtected       LatestProtected
	AgedCompressCallIDs   map[string]struct{}
	BaseProtectedCallIDs  map[string]struct{}
	PairByCallID          map[string][2]string
	ToolPairExtremes      map[string][2]int
	AnchorMessage         *CoreMessage
	IntegrityPre          *IntegrityPre
}

// ProjectUnit mirrors projectUnit. It returns an error only for the boundary
// resolution throw (upstream throws BoundaryNotFoundError there); every other
// apply-level failure is carried in Fatal as a prebuilt error so the apply lane
// can throw it verbatim and the recommend lane can demote it.
func ProjectUnit(input UnitProjectionInput) (UnitProjection, error) {
	warnings := input.Warnings
	ownWarnings := false
	if warnings == nil {
		list := make([]string, 0)
		warnings = &list
		ownWarnings = true
	}
	_ = ownWarnings
	pushWarning := func(text string) {
		*warnings = append(*warnings, text)
	}

	withdrawnIDs := newOrderedSet()
	splitTurnCount := 0
	splitPairCount := 0

	shared := input.Shared
	msgByID := func(id string) *CoreMessage {
		if shared == nil {
			for i := range input.Messages {
				if input.Messages[i].ID == id {
					return &input.Messages[i]
				}
			}
			return nil
		}
		index, ok := shared.ByID[id]
		if !ok || index < 0 || index >= len(input.Messages) {
			return nil
		}
		return &input.Messages[index]
	}

	resolved, err := ResolveBoundaries(ResolveBoundariesInput{
		StartRef:         input.StartRef,
		EndRef:           input.EndRef,
		Messages:         input.Messages,
		State:            input.State,
		IndexByMessageID: sharedIndexByID(shared),
	})
	if err != nil {
		return UnitProjection{}, err
	}

	plainRange := resolved.BoundaryKind != "block"
	var liveCarrierIDs map[string]struct{}
	if plainRange {
		if shared != nil {
			liveCarrierIDs = shared.LiveCarrierIDs
		} else {
			liveCarrierIDs = make(map[string]struct{})
			for _, message := range input.Messages {
				if IsLiveCheckpointCarrier(message.SummaryOfBlockID, input.State) {
					liveCarrierIDs[message.ID] = struct{}{}
				}
			}
		}
	} else {
		liveCarrierIDs = map[string]struct{}{}
	}
	adjustedIDs := applyPairBoundaryAdjustments(resolved, input.Messages, shared)
	skippedCarrierIDs := make([]string, 0)
	for _, id := range adjustedIDs {
		if _, ok := liveCarrierIDs[id]; ok {
			skippedCarrierIDs = append(skippedCarrierIDs, id)
		}
	}
	if len(skippedCarrierIDs) > 0 {
		pushWarning("Excluded " + strconv.Itoa(len(skippedCarrierIDs)) + " checkpoint message(s) " +
			strings.Join(skippedCarrierIDs, ", ") +
			" from the compression range — they carry the visible summary of still-active block(s), which a plain message-ref range does not supersede. The checkpoints stay visible; to fold them, reference the block ids (bN..bM) instead.")
	}
	rangeMessageIDs := make([]string, 0, len(adjustedIDs))
	for _, id := range adjustedIDs {
		if IsSummaryMessageID(id) {
			continue
		}
		if _, ok := liveCarrierIDs[id]; ok {
			continue
		}
		rangeMessageIDs = append(rangeMessageIDs, id)
	}

	nestedBlockIDs := append([]string(nil), resolved.NestedBlockIDs...)
	if len(rangeMessageIDs) > len(resolved.MessageIDs) {
		indexByMessageID := sharedIndexByID(shared)
		adjustedStart := resolved.StartIndex
		if len(rangeMessageIDs) > 0 {
			if index, ok := indexByMessageID[rangeMessageIDs[0]]; ok {
				adjustedStart = index
			}
		}
		adjustedEnd := resolved.EndIndex
		if len(rangeMessageIDs) > 0 {
			if index, ok := indexByMessageID[rangeMessageIDs[len(rangeMessageIDs)-1]]; ok {
				adjustedEnd = index
			}
		}
		nestedSeen := make(map[string]struct{}, len(resolved.NestedBlockIDs))
		for _, id := range resolved.NestedBlockIDs {
			nestedSeen[id] = struct{}{}
		}
		for _, block := range ActiveBlocks(input.State) {
			if _, seen := nestedSeen[block.BlockID]; seen {
				continue
			}
			if BlockVisibleInRange(block, indexByMessageID, adjustedStart, adjustedEnd) {
				nestedSeen[block.BlockID] = struct{}{}
				nestedBlockIDs = append(nestedBlockIDs, block.BlockID)
			}
		}
	}

	isBlockBoundary := resolved.BoundaryKind == "block"
	targetTier := resolveTargetTier(input.State, nestedBlockIDs, isBlockBoundary)
	outputTier := 1
	if isBlockBoundary {
		outputTier = min(3, targetTier+1)
	}

	excludedNestedBlockIDs := make([]string, 0)
	if input.ExcludeNestedBlockIDs != nil {
		for _, id := range nestedBlockIDs {
			if _, excluded := input.ExcludeNestedBlockIDs[id]; excluded {
				excludedNestedBlockIDs = append(excludedNestedBlockIDs, id)
			}
		}
	}
	consumedBlockIDs := make([]string, 0)
	for _, id := range nestedBlockIDs {
		if input.ExcludeNestedBlockIDs != nil {
			if _, excluded := input.ExcludeNestedBlockIDs[id]; excluded {
				continue
			}
		}
		block := BlockByID(input.State, id)
		if block != nil && block.Active && block.Tier == targetTier {
			consumedBlockIDs = append(consumedBlockIDs, id)
		}
	}

	effectiveMessageIDs := newOrderedSet()
	for _, id := range rangeMessageIDs {
		effectiveMessageIDs.Add(id)
	}
	for _, consumedID := range consumedBlockIDs {
		consumed := BlockByID(input.State, consumedID)
		if consumed == nil {
			continue
		}
		for _, id := range consumed.EffectiveMessageIDs {
			effectiveMessageIDs.Add(id)
		}
	}

	directMessageIDs := make([]string, 0, effectiveMessageIDs.Len())
	for _, id := range effectiveMessageIDs.Slice() {
		if _, covered := input.PreExistingCoverage[id]; covered {
			continue
		}
		directMessageIDs = append(directMessageIDs, id)
	}

	filteredIDs := filterProtectedToolMessages(directMessageIDs, input.Messages, input.Config, shared)
	if len(filteredIDs) < len(directMessageIDs) {
		kept := make(map[string]struct{}, len(filteredIDs))
		for _, id := range filteredIDs {
			kept[id] = struct{}{}
		}
		for _, id := range directMessageIDs {
			if _, ok := kept[id]; !ok {
				effectiveMessageIDs.Delete(id)
			}
		}
	}

	mediaExcluded := make([]string, 0)
	for _, id := range directMessageIDs {
		if message := msgByID(id); message != nil && HasUnrecoverableMediaPayload(*message) {
			mediaExcluded = append(mediaExcluded, id)
		}
	}
	if len(mediaExcluded) > 0 {
		pushWarning("Excluded " + strconv.Itoa(len(mediaExcluded)) +
			" message(s) carrying unrecoverable media (no stored bytes and no re-access handle in the message) from compression range — folding would destroy them permanently (billion-context#1188/#2609). Ref-based media (remote URL / file id) folds normally since #5620 with its handle recorded in the summary; inline images fold normally too and stay restorable via decompress({ imageRef }).")
	}

	protectedRefs := input.ProtectedMessageIDs
	hitProtectedRaw := make([]string, 0)
	if protectedRefs != nil {
		for _, id := range filteredIDs {
			ref, ok := input.State.MessageRefs.ByRaw[id]
			if !ok {
				continue
			}
			if _, protected := protectedRefs[ref]; protected {
				hitProtectedRaw = append(hitProtectedRaw, id)
			}
		}
	}
	if len(hitProtectedRaw) > 0 {
		protectedSet := make(map[string]struct{}, len(hitProtectedRaw))
		for _, id := range hitProtectedRaw {
			protectedSet[id] = struct{}{}
		}
		firstProtectedIdx := -1
		for i, id := range filteredIDs {
			if _, ok := protectedSet[id]; ok {
				firstProtectedIdx = i
				break
			}
		}
		truncatedAfter := 0
		if firstProtectedIdx >= 0 {
			truncatable := len(filteredIDs) - firstProtectedIdx - len(hitProtectedRaw)
			pairByCallID := pairMapFor(shared, input.Messages)
			keptIDs := filteredIDs[:firstProtectedIdx]
			droppedIDs := filteredIDs[firstProtectedIdx:]
			droppedSet := make(map[string]struct{}, len(droppedIDs))
			for _, id := range droppedIDs {
				droppedSet[id] = struct{}{}
			}
			strandsPair := false
			for _, id := range keptIDs {
				message := msgByID(id)
				if message == nil || (message.ContentType != ContentTypeToolCall && message.ContentType != ContentTypeToolResult) {
					continue
				}
				key := message.ID
				if message.ToolCallID != nil {
					key = *message.ToolCallID
				}
				pair, ok := pairByCallID[key]
				if !ok {
					continue
				}
				for _, half := range pair {
					if half != "" && half != id {
						if _, dropped := droppedSet[half]; dropped {
							strandsPair = true
						}
					}
				}
			}
			if truncatable > 0 && firstProtectedIdx > 0 && !strandsPair {
				truncatedAfter = truncatable
				filteredIDs = keptIDs
				for _, id := range droppedIDs {
					effectiveMessageIDs.Delete(id)
				}
			}
		}
		keptFiltered := make([]string, 0, len(filteredIDs))
		for _, id := range filteredIDs {
			if _, protected := protectedSet[id]; protected {
				continue
			}
			keptFiltered = append(keptFiltered, id)
		}
		filteredIDs = keptFiltered
		for _, id := range hitProtectedRaw {
			effectiveMessageIDs.Delete(id)
		}

		hitRefs := make([]string, 0, len(hitProtectedRaw))
		for _, id := range hitProtectedRaw {
			if ref, ok := input.State.MessageRefs.ByRaw[id]; ok {
				hitRefs = append(hitRefs, ref)
			}
		}

		finish := func(fatal *UnitProjectionFatal) (UnitProjection, error) {
			return UnitProjection{
				Fatal:               fatal,
				RangeMessageIDs:     rangeMessageIDs,
				SkippedCarrierIDs:   skippedCarrierIDs,
				NestedBlockIDs:      append([]string(nil), nestedBlockIDs...),
				ConsumedBlockIDs:    consumedBlockIDs,
				EffectiveMessageIDs: effectiveMessageIDs,
				DirectMessageIDs:    directMessageIDs,
				FilteredIDs:         filteredIDs,
				WithdrawnIDs:        withdrawnIDs,
				SplitTurnCount:      splitTurnCount,
				SplitPairCount:      splitPairCount,
				TargetTier:          targetTier,
				OutputTier:          outputTier,
				IsBlockBoundary:     isBlockBoundary,
			}, nil
		}

		if len(filteredIDs) == 0 && len(consumedBlockIDs) == 0 {
			recentN := input.Config.PreserveRecentMessages
			var excludedFatal error
			if len(excludedNestedBlockIDs) > 0 {
				excludedFatal = &ProjectionError{"Merging " + strings.Join(nestedBlockIDs, ", ") +
					" cannot proceed: excluding " + strings.Join(excludedNestedBlockIDs, ", ") +
					" (their coverage would strand a live turn-integrity conflict) leaves nothing left to fold in " +
					input.StartRef + ".." + input.EndRef +
					". Fold the stranded visible partner(s) first with a plain message-range compress so the turn closes, or retry once those block(s) can fold whole."}
			}
			if excludedFatal != nil {
				return finish(&UnitProjectionFatal{Kind: "split", Err: excludedFatal})
			}
			return finish(&UnitProjectionFatal{Kind: "zone", Err: &ProjectionError{"Range is entirely within the protected zone (the last " +
				strconv.Itoa(recentN) + " messages and/or the most recent user message): " +
				strings.Join(hitRefs, ", ") + ". Adjust startId/endId to older messages."}})
		}
		var anchorMessage *CoreMessage
		if shared != nil {
			anchorMessage = shared.AnchorMessage
		} else {
			anchorMessage = LastUserAnchor(input.Messages, CoveredMessageIDs(input.State), input.Config)
		}
		anchorRef := ""
		hasAnchorRef := false
		if anchorMessage != nil {
			anchorRef, hasAnchorRef = input.State.MessageRefs.ByRaw[anchorMessage.ID]
		}
		anchorNote := ""
		if hasAnchorRef && anchorRef != BlockedRef {
			text := ""
			if anchorMessage.Text != nil {
				text = *anchorMessage.Text
			}
			anchorNote = " Last-user anchor (historical quote, NOT a new user message): " + anchorRef + " \"" +
				sliceUTF16(replaceJSSpaceRuns(text), 40) + "\"."
		}
		truncNote := ""
		if truncatedAfter > 0 {
			truncNote = " Range truncated at that boundary — " + strconv.Itoa(truncatedAfter) +
				" later message(s) (including replies to the protected message) stay visible too, so no summary can land above the question it answers (#3953)."
		}
		pushWarning("Excluded " + strconv.Itoa(len(hitProtectedRaw)) + " protected message(s) " +
			strings.Join(hitRefs, ", ") +
			" from compression range (recent/last-user zone) — they stay visible outside the new block; do not target them in another compress call." +
			anchorNote + truncNote)
	}

	// TURN-INTEGRITY GATE (#684).
	finish := func(fatal *UnitProjectionFatal) (UnitProjection, error) {
		return UnitProjection{
			Fatal:               fatal,
			RangeMessageIDs:     rangeMessageIDs,
			SkippedCarrierIDs:   skippedCarrierIDs,
			NestedBlockIDs:      append([]string(nil), nestedBlockIDs...),
			ConsumedBlockIDs:    consumedBlockIDs,
			EffectiveMessageIDs: effectiveMessageIDs,
			DirectMessageIDs:    directMessageIDs,
			FilteredIDs:         filteredIDs,
			WithdrawnIDs:        withdrawnIDs,
			SplitTurnCount:      splitTurnCount,
			SplitPairCount:      splitPairCount,
			TargetTier:          targetTier,
			OutputTier:          outputTier,
			IsBlockBoundary:     isBlockBoundary,
		}, nil
	}
	{
		isMerge := len(consumedBlockIDs) > 0
		consumedCoverage := newOrderedSet()
		survivingCoverage := newOrderedSet()
		if isMerge {
			consumedSet := make(map[string]struct{}, len(consumedBlockIDs))
			for _, id := range consumedBlockIDs {
				consumedSet[id] = struct{}{}
			}
			for _, block := range ActiveBlocks(input.State) {
				target := survivingCoverage
				if _, ok := consumedSet[block.BlockID]; ok {
					target = consumedCoverage
				}
				for _, id := range block.EffectiveMessageIDs {
					target.Add(id)
				}
			}
		}
		foldedRef := effectiveMessageIDs
		if isMerge {
			foldedRef = effectiveMessageIDs.Clone()
			for _, id := range survivingCoverage.Slice() {
				foldedRef.Add(id)
			}
		}
		var invisible map[string]struct{}
		if !isMerge {
			invisible = input.PreExistingCoverage
		}
		initial := ComputeIntegrityWithdrawals(input.Messages, foldedRef.ToMap(), sharedIntegrityPre(shared), invisible)
		splitTurnCount = initial.SplitTurnCount
		splitPairCount = initial.SplitPairCount
		if initial.Withdrawn.Len() > 0 {
			parts := make([]string, 0, 2)
			if splitTurnCount > 0 {
				parts = append(parts, strconv.Itoa(splitTurnCount)+" turn(s)")
			}
			if splitPairCount > 0 {
				parts = append(parts, strconv.Itoa(splitPairCount)+" tool call/result pair(s)")
			}
			splitDesc := strings.Join(parts, " and ")
			if !isMerge {
				withdrawnIDs = initial.Withdrawn
				for _, id := range initial.Withdrawn.Slice() {
					effectiveMessageIDs.Delete(id)
				}
				beforeWithdraw := len(filteredIDs)
				kept := make([]string, 0, len(filteredIDs))
				for _, id := range filteredIDs {
					if initial.Withdrawn.Has(id) {
						continue
					}
					kept = append(kept, id)
				}
				filteredIDs = kept
				if len(filteredIDs) == 0 && len(consumedBlockIDs) == 0 {
					return finish(&UnitProjectionFatal{Kind: "split", Err: &ProjectionError{
						"Range would split " + splitDesc + " at the protected-zone boundary: a visible tool-call must keep its reasoning run and its results (strict providers reject a rebuilt request that lost either). Shrink the range to end before the turn starts, or wait until the whole turn ages out of the protected zone.",
					}})
				}
				pushWarning("Withdrawn " + strconv.Itoa(beforeWithdraw-len(filteredIDs)) +
					" message(s) from compression range to keep " + splitDesc +
					" intact (visible tool-call would lose its reasoning run or its results).")
			} else {
				unfoldable := newOrderedSet()
				for _, id := range effectiveMessageIDs.Slice() {
					if !consumedCoverage.Has(id) {
						unfoldable.Add(id)
					}
				}
				unfolded := newOrderedSet()
				current := initial.Withdrawn
				guard := unfoldable.Len() + 2
				stuck := false
				for current.Len() > 0 && guard > 0 {
					guard--
					progress := false
					for _, id := range current.Slice() {
						if unfoldable.Has(id) && !unfolded.Has(id) {
							unfolded.Add(id)
							progress = true
						}
					}
					if !progress {
						stuck = true
						break
					}
					recheck := effectiveMessageIDs.Clone()
					for _, id := range unfolded.Slice() {
						recheck.Delete(id)
					}
					for _, id := range survivingCoverage.Slice() {
						recheck.Add(id)
					}
					current = ComputeIntegrityWithdrawals(input.Messages, recheck.ToMap(), sharedIntegrityPre(shared), nil).Withdrawn
				}
				if stuck || current.Len() > 0 {
					mergeOwned := newOrderedSet()
					for _, id := range filteredIDs {
						mergeOwned.Add(id)
					}
					for _, id := range consumedCoverage.Slice() {
						mergeOwned.Add(id)
					}
					relevantUnresolved := make([]string, 0)
					for _, id := range current.Slice() {
						if mergeOwned.Has(id) {
							relevantUnresolved = append(relevantUnresolved, id)
						}
					}
					if len(relevantUnresolved) == 0 {
						sample := current.Slice()
						if len(sample) > 6 {
							sample = sample[:6]
						}
						refs := make([]string, 0, len(sample))
						for _, id := range sample {
							refs = append(refs, refOf(input.State, id))
						}
						pushWarning("Inherited a pre-existing turn-integrity conflict this merge does not touch (" +
							strings.Join(refs, ", ") +
							"): the partner(s) are already covered by other blocks or still visible. Left as-is — fold the visible partner(s) into coverage to clear it.")
					} else {
						refOf5919 := func(id string) string { return refOf(input.State, id) }
						isNeverFoldable5919 := func(id string) bool {
							ref := refOf5919(id)
							message := msgByID(id)
							if ref == BlockedRef || message == nil {
								return true
							}
							if input.ProtectedMessageIDs != nil {
								if _, protected := input.ProtectedMessageIDs[ref]; protected {
									return true
								}
							}
							if len(filterProtectedToolMessages([]string{id}, input.Messages, input.Config, shared)) == 0 {
								return true
							}
							return HasUnrecoverableMediaPayload(*message)
						}
						isContentFreeBlocked5919 := func(id string) bool {
							ref := refOf5919(id)
							if ref != BlockedRef {
								return false
							}
							if input.ProtectedMessageIDs != nil {
								if _, protected := input.ProtectedMessageIDs[ref]; protected {
									return false
								}
							}
							if len(filterProtectedToolMessages([]string{id}, input.Messages, input.Config, shared)) == 0 {
								return false
							}
							message := msgByID(id)
							if message != nil && HasUnrecoverableMediaPayload(*message) {
								return false
							}
							return true
						}
						visibleStranded := make([]string, 0)
						for _, id := range current.Slice() {
							if survivingCoverage.Has(id) || consumedCoverage.Has(id) {
								continue
							}
							visibleStranded = append(visibleStranded, id)
						}
						doomedStranded := make([]string, 0)
						foldablePartners := make([]string, 0)
						for _, id := range visibleStranded {
							if isNeverFoldable5919(id) && !isContentFreeBlocked5919(id) {
								doomedStranded = append(doomedStranded, id)
							} else if !isNeverFoldable5919(id) {
								foldablePartners = append(foldablePartners, id)
							}
						}
						if len(doomedStranded) > 0 {
							doomedRefs := make([]string, len(doomedStranded))
							for i, id := range doomedStranded {
								doomedRefs[i] = refOf5919(id)
							}
							isOrAre := "are"
							if len(doomedStranded) == 1 {
								isOrAre = "is"
							}
							message := "Merge of " + strings.Join(consumedBlockIDs, ", ") +
								" skipped — its turn cannot be closed now: " + strings.Join(doomedRefs, ", ") + " " +
								isOrAre + " protected (never foldable) while the rest of their turn is covered by block(s). Do not retry this merge."
							if len(foldablePartners) > 0 {
								partnerRefs := make([]string, len(foldablePartners))
								for i, id := range foldablePartners {
									partnerRefs[i] = refOf5919(id)
								}
								message += " The foldable partner(s) " + strings.Join(partnerRefs, ", ") +
									" can only close their turn together with the protected member(s) — they stay visible until the protection lifts."
							}
							pushWarning(message)
							consumedBlockIDs = []string{}
							filteredIDs = []string{}
							return finish(nil)
						}
						extended5919 := false
						tryExtend5919 := func() bool {
							if extended5919 || len(visibleStranded) == 0 || len(visibleStranded) > 16 {
								return false
							}
							extended := effectiveMessageIDs.Clone()
							for _, id := range unfolded.Slice() {
								extended.Delete(id)
							}
							for _, id := range visibleStranded {
								extended.Add(id)
							}
							checkBase := extended.Clone()
							for _, id := range survivingCoverage.Slice() {
								checkBase.Add(id)
							}
							clean := false
							check := checkBase
							for guard := 0; guard < 8; guard++ {
								w := ComputeIntegrityWithdrawals(input.Messages, check.ToMap(), sharedIntegrityPre(shared), nil).Withdrawn
								if w.Len() == 0 {
									clean = true
									break
								}
								touchesFold := false
								for _, id := range w.Slice() {
									if extended.Has(id) {
										touchesFold = true
										break
									}
								}
								if touchesFold {
									break
								}
								next := check.Clone()
								for _, id := range w.Slice() {
									next.Delete(id)
								}
								if next.Len() == check.Len() {
									break
								}
								check = next
							}
							if !clean {
								return false
							}
							for _, id := range visibleStranded {
								if containsString(skippedCarrierIDs, id) {
									continue
								}
								effectiveMessageIDs.Add(id)
								if !containsString(directMessageIDs, id) {
									directMessageIDs = append(directMessageIDs, id)
								}
								if !containsString(filteredIDs, id) {
									filteredIDs = append(filteredIDs, id)
								}
							}
							partnerRefs := make([]string, len(visibleStranded))
							for i, id := range visibleStranded {
								partnerRefs[i] = refOf5919(id)
							}
							pushWarning("Extended this merge to fold stranded partner(s) " +
								strings.Join(partnerRefs, ", ") +
								" so the turn closes (billion-context#5919) — the new block's coverage includes them.")
							extended5919 = true
							return true
						}
						var retried *UnitProjection
						exclusionCount := 0
						if input.ExcludeNestedBlockIDs != nil {
							exclusionCount = len(input.ExcludeNestedBlockIDs)
						}
						if exclusionCount < 64 {
							ownerByMessageID := make(map[string]string)
							for _, bid := range consumedBlockIDs {
								block := BlockByID(input.State, bid)
								if block == nil {
									continue
								}
								for _, id := range block.EffectiveMessageIDs {
									ownerByMessageID[id] = bid
								}
							}
							offendingSet := make(map[string]struct{})
							for _, id := range relevantUnresolved {
								if survivingCoverage.Has(id) {
									continue
								}
								if bid, ok := ownerByMessageID[id]; ok {
									offendingSet[bid] = struct{}{}
								}
							}
							offending := make([]string, 0, len(offendingSet))
							for bid := range offendingSet {
								offending = append(offending, bid)
							}
							sort.Strings(offending)
							if len(offending) > 0 {
								nextExclude := make(map[string]struct{}, exclusionCount+len(offending))
								for id := range input.ExcludeNestedBlockIDs {
									nextExclude[id] = struct{}{}
								}
								for _, id := range offending {
									nextExclude[id] = struct{}{}
								}
								nextInput := input
								nextInput.ExcludeNestedBlockIDs = nextExclude
								nextInput.Warnings = warnings
								retriedResult, retryErr := ProjectUnit(nextInput)
								if retryErr != nil {
									return retriedResult, retryErr
								}
								retried = &retriedResult
								retriedFoldedNothing := retried.Fatal == nil && len(retried.FilteredIDs) == 0 && len(retried.ConsumedBlockIDs) == 0
								if retried.Fatal == nil && !retriedFoldedNothing {
									pushWarning("Excluded " + strings.Join(offending, ", ") +
										" from this merge — their coverage cuts through a turn group whose partner(s) are still visible outside the span, and unfolding them would drop their only coverage. They stay ACTIVE (coverage intact); the merge proceeded around them.")
									return *retried, nil
								}
								tryExtend5919()
							} else {
								tryExtend5919()
							}
						} else {
							tryExtend5919()
						}
						if !extended5919 {
							if retried != nil && retried.Fatal == nil {
								return *retried, nil
							}
							return finish(&UnitProjectionFatal{Kind: "split", Err: &ProjectionError{
								actionableSplitError(consumedBlockIDs, current, input),
							}})
						}
					}
				}
				withdrawnIDs = unfolded
				for _, id := range unfolded.Slice() {
					effectiveMessageIDs.Delete(id)
				}
				beforeWithdraw := len(filteredIDs)
				kept := make([]string, 0, len(filteredIDs))
				for _, id := range filteredIDs {
					if unfolded.Has(id) {
						continue
					}
					kept = append(kept, id)
				}
				filteredIDs = kept
				if beforeWithdraw != len(filteredIDs) {
					pushWarning("Withdrew " + strconv.Itoa(beforeWithdraw-len(filteredIDs)) +
						" newly-folded message(s) from the merge to keep " + splitDesc +
						" intact while preserving the existing coverage of " + strings.Join(consumedBlockIDs, ", ") + ".")
				}
			}
		}
	}

	return finish(nil)
}

// ProjectionError is the prebuilt apply-level error carried in
// UnitProjection.Fatal. Error() returns the upstream message verbatim.
type ProjectionError struct {
	Message string
}

func (err *ProjectionError) Error() string { return err.Message }

func sharedIndexByID(shared *ProjectionShared) map[string]int {
	if shared == nil {
		return nil
	}
	return shared.ByID
}

func sharedIntegrityPre(shared *ProjectionShared) *IntegrityPre {
	if shared == nil {
		return nil
	}
	return shared.IntegrityPre
}

func pairMapFor(shared *ProjectionShared, messages []CoreMessage) map[string][2]string {
	if shared != nil {
		return shared.PairByCallID
	}
	return buildPairMap(messages)
}

func refOf(state *CompressionState, id string) string {
	if ref, ok := state.MessageRefs.ByRaw[id]; ok {
		return ref
	}
	return id
}

func buildPairMap(messages []CoreMessage) map[string][2]string {
	pairByCallID := make(map[string][2]string)
	for _, message := range messages {
		if message.ContentType != ContentTypeToolCall && message.ContentType != ContentTypeToolResult {
			continue
		}
		key := message.ID
		if message.ToolCallID != nil {
			key = *message.ToolCallID
		}
		pair := pairByCallID[key]
		if message.ContentType == ContentTypeToolCall {
			pair[0] = message.ID
		} else {
			pair[1] = message.ID
		}
		pairByCallID[key] = pair
	}
	return pairByCallID
}

// BuildProjectionShared mirrors buildProjectionShared: one-pass derivations
// over ONE message array, shared by every unit screened in a pass.
func BuildProjectionShared(messages []CoreMessage, state *CompressionState, config Config) *ProjectionShared {
	liveCarrierIDs := make(map[string]struct{})
	for _, message := range messages {
		if IsLiveCheckpointCarrier(message.SummaryOfBlockID, state) {
			liveCarrierIDs[message.ID] = struct{}{}
		}
	}
	failed := collectFailedCompressCallIDs(messages, config)
	latest := CollectLatestProtected(messages, config)
	aged := CollectAgedCompressCallIDs(messages, config, CompressExchangeKeepRecent)
	baseProtected := make(map[string]struct{}, len(latest.CallIDs))
	for id := range latest.CallIDs {
		baseProtected[id] = struct{}{}
	}
	for _, message := range messages {
		if isMessageProtected(message, config, failed) && message.ToolCallID != nil && *message.ToolCallID != "" {
			if _, aged := aged[*message.ToolCallID]; !aged {
				baseProtected[*message.ToolCallID] = struct{}{}
			}
		}
	}
	anchor := LastUserAnchor(messages, CoveredMessageIDs(state), config)
	var anchorCopy *CoreMessage
	if anchor != nil {
		copied := *anchor
		anchorCopy = &copied
	}
	return &ProjectionShared{
		ByID:                  BuildIndexByMessageID(messages),
		LiveCarrierIDs:        liveCarrierIDs,
		FailedCompressCallIDs: failed,
		LatestProtected:       latest,
		AgedCompressCallIDs:   aged,
		BaseProtectedCallIDs:  baseProtected,
		PairByCallID:          buildPairMap(messages),
		ToolPairExtremes:      BuildToolPairExtremes(messages),
		AnchorMessage:         anchorCopy,
		IntegrityPre:          BuildIntegrityPre(messages),
	}
}

// CollectCoverage mirrors collectCoverage.
func CollectCoverage(state *CompressionState) map[string]struct{} {
	coverage := make(map[string]struct{})
	for _, block := range ActiveBlocks(state) {
		for _, id := range block.EffectiveMessageIDs {
			coverage[id] = struct{}{}
		}
	}
	return coverage
}

func applyPairBoundaryAdjustments(resolved ResolvedRange, messages []CoreMessage, shared *ProjectionShared) []string {
	if resolved.BoundaryKind == "block" {
		return resolved.MessageIDs
	}
	startIndex := resolved.StartIndex
	endIndex := resolved.EndIndex
	var toolExtremes map[string][2]int
	if shared != nil {
		toolExtremes = shared.ToolPairExtremes
	}
	for pass := 0; pass < 2; pass++ {
		reasoningStart, reasoningEnd := AdjustBoundariesForReasoningPairs(startIndex, endIndex, messages)
		toolStart, toolEnd := AdjustBoundariesForToolPairs(reasoningStart, reasoningEnd, messages, toolExtremes)
		changed := toolStart != startIndex || toolEnd != endIndex
		startIndex, endIndex = toolStart, toolEnd
		if !changed {
			break
		}
	}
	if startIndex == resolved.StartIndex && endIndex == resolved.EndIndex {
		return resolved.MessageIDs
	}
	ids := make([]string, 0, endIndex-startIndex+1)
	for i := startIndex; i <= endIndex; i++ {
		if i < 0 || i >= len(messages) {
			continue
		}
		ids = append(ids, messages[i].ID)
	}
	return ids
}

func filterProtectedToolMessages(directMessageIDs []string, messages []CoreMessage, config Config, shared *ProjectionShared) []string {
	var failed map[string]struct{}
	if shared != nil {
		failed = shared.FailedCompressCallIDs
	} else {
		failed = collectFailedCompressCallIDs(messages, config)
	}
	protectedCallIDs := make(map[string]struct{})
	if shared != nil {
		for id := range shared.BaseProtectedCallIDs {
			protectedCallIDs[id] = struct{}{}
		}
	}
	removedIDs := make(map[string]struct{})
	var latest LatestProtected
	if shared != nil {
		latest = shared.LatestProtected
	} else {
		latest = CollectLatestProtected(messages, config)
	}
	var aged map[string]struct{}
	if shared != nil {
		aged = shared.AgedCompressCallIDs
	} else {
		aged = CollectAgedCompressCallIDs(messages, config, CompressExchangeKeepRecent)
	}
	isExemptFold := func(message CoreMessage) bool {
		if message.ToolCallID == nil || *message.ToolCallID == "" {
			return false
		}
		_, ok := aged[*message.ToolCallID]
		return ok
	}
	if shared == nil {
		for id := range latest.CallIDs {
			protectedCallIDs[id] = struct{}{}
		}
		for _, message := range messages {
			if isMessageProtected(message, config, failed) && message.ToolCallID != nil && *message.ToolCallID != "" && !isExemptFold(message) {
				protectedCallIDs[*message.ToolCallID] = struct{}{}
			}
		}
	}
	var byID map[string]int
	if shared != nil {
		byID = shared.ByID
	}
	lookup := func(id string) *CoreMessage {
		if byID == nil {
			for i := range messages {
				if messages[i].ID == id {
					return &messages[i]
				}
			}
			return nil
		}
		index, ok := byID[id]
		if !ok || index < 0 || index >= len(messages) {
			return nil
		}
		return &messages[index]
	}
	for _, id := range directMessageIDs {
		message := lookup(id)
		if message == nil {
			continue
		}
		if HasUnrecoverableMediaPayload(*message) ||
			(isMessageProtected(*message, config, failed) && !isExemptFold(*message)) ||
			IsMessageLatestProtected(*message, latest) {
			removedIDs[id] = struct{}{}
			if message.ToolCallID != nil {
				protectedCallIDs[*message.ToolCallID] = struct{}{}
			}
		}
	}
	for _, id := range directMessageIDs {
		if _, removed := removedIDs[id]; removed {
			continue
		}
		message := lookup(id)
		if message == nil {
			continue
		}
		if message.ContentType == ContentTypeToolResult && message.ToolCallID != nil {
			if _, protected := protectedCallIDs[*message.ToolCallID]; protected {
				removedIDs[id] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(directMessageIDs))
	for _, id := range directMessageIDs {
		if _, removed := removedIDs[id]; removed {
			continue
		}
		out = append(out, id)
	}
	return out
}

func resolveTargetTier(state *CompressionState, nestedBlockIDs []string, isBlockBoundary bool) int {
	if !isBlockBoundary {
		return 1
	}
	if len(nestedBlockIDs) == 0 {
		return 1
	}
	minTier := 3
	for _, id := range nestedBlockIDs {
		block := BlockByID(state, id)
		if block != nil && block.Tier < minTier {
			minTier = block.Tier
		}
	}
	return minTier
}

func actionableSplitError(consumedBlockIDs []string, unresolved *orderedSet, input UnitProjectionInput) string {
	consumedOwners := make(map[string]string)
	survivingOwners := make(map[string]string)
	consumedSet := make(map[string]struct{}, len(consumedBlockIDs))
	for _, id := range consumedBlockIDs {
		consumedSet[id] = struct{}{}
	}
	for _, block := range ActiveBlocks(input.State) {
		target := survivingOwners
		if _, consumed := consumedSet[block.BlockID]; consumed {
			target = consumedOwners
		}
		for _, id := range block.EffectiveMessageIDs {
			target[id] = block.BlockID
		}
	}
	items := unresolved.Slice()
	detailParts := make([]string, 0, len(items))
	limit := len(items)
	if limit > 6 {
		limit = 6
	}
	for _, id := range items[:limit] {
		ref := refOf(input.State, id)
		owner, consumedOwner := consumedOwners[id]
		if !consumedOwner {
			owner, consumedOwner = survivingOwners[id]
		}
		if consumedOwner {
			detailParts = append(detailParts, ref+" (covered by "+owner+")")
		} else {
			detailParts = append(detailParts, ref+" (visible)")
		}
	}
	detail := strings.Join(detailParts, ", ")
	offendingSet := make(map[string]struct{})
	for _, id := range items {
		if owner, ok := survivingOwners[id]; ok {
			offendingSet[owner] = struct{}{}
		}
	}
	survivingOffenders := make([]string, 0, len(offendingSet))
	for owner := range offendingSet {
		survivingOffenders = append(survivingOffenders, owner)
	}
	visibleRefs := make([]string, 0)
	for _, id := range items {
		if _, ok := consumedOwners[id]; ok {
			continue
		}
		if _, ok := survivingOwners[id]; ok {
			continue
		}
		visibleRefs = append(visibleRefs, refOf(input.State, id))
	}
	sort.SliceStable(visibleRefs, func(i, j int) bool {
		left, right := refNum5919(visibleRefs[i]), refNum5919(visibleRefs[j])
		if left != right {
			return left < right
		}
		return visibleRefs[i] < visibleRefs[j]
	})
	if len(visibleRefs) > 6 {
		visibleRefs = visibleRefs[:6]
	}
	unblockHint := " The exact unblock: fold the stranded partner(s) listed above into coverage with a plain message-range compress, then retry this merge."
	if len(visibleRefs) > 0 {
		unblockHint = " The exact unblock: one plain message-range compress over " + visibleRefs[0] + ".." +
			visibleRefs[len(visibleRefs)-1] +
			" (it may cover extra messages — that is fine), then retry this merge — the conflict clears once those partner(s) are covered."
	}
	tail := " Merge a sub-span that stops before or resumes after the offending block instead."
	if len(survivingOffenders) > 0 {
		tail = " Block(s) " + strings.Join(survivingOffenders, ", ") +
			" stay active with their current coverage; this merge will not touch them."
	}
	return "Merging " + strings.Join(consumedBlockIDs, ", ") +
		" cannot satisfy turn integrity without dropping existing coverage: folding would strand " +
		detail + ". Do not retry the same span — fold the stranded visible partner(s) first with a plain message-range compress so the turn closes." +
		unblockHint + tail
}

func refNum5919(ref string) int {
	if strings.HasPrefix(ref, "m") {
		if value, err := strconv.Atoi(ref[1:]); err == nil {
			return value
		}
	}
	return int(^uint(0) >> 1)
}

// replaceJSSpaceRuns mirrors text.replace(/\s+/g, " "): every JavaScript
// whitespace run becomes one space, with no edge trimming.
func replaceJSSpaceRuns(text string) string {
	var builder strings.Builder
	pending := false
	for _, r := range text {
		if isJSSpaceRune(r) {
			pending = true
			continue
		}
		if pending {
			builder.WriteByte(' ')
			pending = false
		}
		builder.WriteRune(r)
	}
	if pending {
		builder.WriteByte(' ')
	}
	return builder.String()
}
