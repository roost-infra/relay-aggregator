package core

import (
	"fmt"
	"strings"
)

// syncBlocks reconciles block activity against the message array supplied this
// turn. A block stays active while any of its effective messages or its
// rendered summary is present. No block is ever garbage collected: blocks are
// only deactivated by consumption.
func syncBlocks(messages []Message, state *State, cfg Config) []string {
	present := make(map[string]bool, len(messages))
	summaryPresent := make(map[string]bool)
	for i := range messages {
		key := messageKey(messages[i])
		present[key] = true
		if isRenderedSummary(messages[i]) {
			summaryPresent[key] = true
		}
	}

	consumed := make(map[string]bool)
	for _, b := range state.Blocks {
		for _, child := range b.DirectBlockIDs {
			consumed[child] = true
		}
	}

	var deactivated []string
	for i := range state.Blocks {
		b := &state.Blocks[i]
		if consumed[b.BlockID] {
			b.Active = false
			deactivated = append(deactivated, b.BlockID)
			continue
		}
		stillPresent := summaryPresent[SummaryMessageID(b.BlockID)]
		if !stillPresent {
			for _, key := range b.EffectiveMessageIDs {
				if present[key] {
					stillPresent = true
					break
				}
			}
		}
		if !stillPresent && len(b.EffectiveMessageIDs) > 0 {
			b.Active = false
			deactivated = append(deactivated, b.BlockID)
			continue
		}
		b.Active = true
	}
	advanceSurvival(state, cfg.PromotionThreshold)
	return dedupeStrings(deactivated)
}

// mergeBlocks implements the hierarchical distillation tier. It is purely
// deterministic: when enough tier-1 mass accumulates, the core folds those
// summaries into a tier-2 block (and tier-2 into tier-3) without asking a
// model. The children remain recoverable through DirectBlockIDs.
func mergeBlocks(state *State, cfg Config) []string {
	if cfg.Tier2TriggerTokens <= 0 && cfg.Tier3TriggerTokens <= 0 {
		return nil
	}
	var merged []string
	if cfg.Tier2TriggerTokens > 0 {
		if created := mergeTier(state, cfg, 1, 2, cfg.Tier2TriggerTokens); created != "" {
			merged = append(merged, created)
		}
	}
	if cfg.Tier3TriggerTokens > 0 {
		if created := mergeTier(state, cfg, 2, 3, cfg.Tier3TriggerTokens); created != "" {
			merged = append(merged, created)
		}
	}
	return merged
}

func mergeTier(state *State, cfg Config, fromTier, toTier int, threshold int64) string {
	var children []Block
	for _, b := range state.Blocks {
		if b.Active && b.Tier == fromTier {
			children = append(children, cloneBlock(b))
		}
	}
	if len(children) < 2 {
		return ""
	}
	sortBlocksByID(children)
	var total int64
	for _, b := range children {
		total += EstimateTokens(b.Summary)
	}
	if total < threshold {
		return ""
	}
	effective := make([]string, 0)
	directBlocks := make([]string, 0, len(children))
	topicParts := make([]string, 0, len(children))
	seen := make(map[string]bool)
	for _, child := range children {
		directBlocks = append(directBlocks, child.BlockID)
		if t := strings.TrimSpace(child.Topic); t != "" {
			topicParts = append(topicParts, t)
		}
		for _, key := range child.EffectiveMessageIDs {
			if !seen[key] {
				seen[key] = true
				effective = append(effective, key)
			}
		}
	}
	if len(effective) == 0 {
		return ""
	}
	maxTokens := cfg.MaxSummaryTokens
	if maxTokens <= 0 {
		maxTokens = 2000
	}
	summary := buildMergedSummary(children, toTier, maxTokens)
	topic := fmt.Sprintf("Distilled %s", strings.Join(directBlocks, "+"))
	if len(topicParts) > 0 {
		topic = fmt.Sprintf("Distilled %s — %s", strings.Join(directBlocks, "+"), clampTextRunes(strings.Join(topicParts, "; "), 80))
	}
	block := Block{
		BlockID:             allocateBlockID(state),
		RunID:               allocateRunID(state),
		Tier:                toTier,
		Topic:               topic,
		Summary:             summary,
		EffectiveMessageIDs: effective,
		DirectBlockIDs:      directBlocks,
		CreatedAt:           nowUnix(),
		SurvivedCount:       0,
		Generation:          "young",
		Active:              true,
	}
	state.Blocks = append(state.Blocks, block)
	for i := range state.Blocks {
		for _, childID := range directBlocks {
			if state.Blocks[i].BlockID == childID {
				state.Blocks[i].Active = false
			}
		}
	}
	return block.BlockID
}

func buildMergedSummary(children []Block, tier int, maxTokens int64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Tier-%d distilled context] %d source sections.\n", tier, len(children))
	for _, child := range children {
		topic := strings.TrimSpace(child.Topic)
		if topic == "" {
			topic = child.BlockID
		}
		fmt.Fprintf(&b, "\nSource %s — %s:\n", child.BlockID, clampTextRunes(topic, 120))
		body := strings.TrimSpace(child.Summary)
		if body == "" {
			body = "(empty summary)"
		}
		b.WriteString(body)
		b.WriteString("\n")
	}
	text := strings.TrimSpace(b.String())
	limit := int(maxTokens * 4)
	if limit < 200 {
		limit = 200
	}
	if EstimateTokens(text) > maxTokens {
		text = clampTextRunes(text, limit)
		text += "\n[…distilled summary truncated…]"
	}
	return text
}
