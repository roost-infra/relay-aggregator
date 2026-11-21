package acp

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ParseBlockIDArg normalizes a user-supplied block ref to "bN". It accepts a
// "b"-prefixed ref (leading zeros dropped: "b005" -> "b5") or a bare number
// ("5" -> "b5", leading zeros kept: "005" -> "b005", matching upstream's two
// distinct branches). Returns nil for anything else.
func ParseBlockIDArg(arg string) *string {
	normalized := strings.ToLower(trimJSSpace(arg))
	if match := prefixedBlockIDPattern.FindStringSubmatch(normalized); match != nil {
		blockID := "b" + match[1]
		return &blockID
	}
	if match := numericBlockIDPattern.FindStringSubmatch(normalized); match != nil {
		blockID := "b" + match[1]
		return &blockID
	}
	return nil
}

var (
	prefixedBlockIDPattern = regexp.MustCompile(`^b0*(\d+)$`)
	numericBlockIDPattern  = regexp.MustCompile(`^(\d+)$`)
	blockNumericPart       = regexp.MustCompile(`^b(\d+)$`)
)

// FindBlocksOverlappingMessages returns the ACTIVE blocks whose effective ids
// intersect messageIDs, sorted by the numeric part of the block id. The returned
// pointers alias state.Blocks.
func FindBlocksOverlappingMessages(state *CompressionState, messageIDs map[string]struct{}) []*CompressionBlock {
	matched := make([]*CompressionBlock, 0)
	if len(messageIDs) == 0 {
		return matched
	}
	for _, block := range state.Blocks {
		if !block.Active {
			continue
		}
		for _, id := range block.EffectiveMessageIDs {
			if _, ok := messageIDs[id]; ok {
				matched = append(matched, block)
				break
			}
		}
	}
	sort.SliceStable(matched, func(left, right int) bool {
		return numericBlockPart(matched[left].BlockID) < numericBlockPart(matched[right].BlockID)
	})
	return matched
}

// numericBlockPart mirrors numericPart(): the numeric suffix of "bN", or 0 when
// the id does not have that shape. Upstream parses with Number (float64), so an
// over-long digit run saturates to +Inf rather than overflowing an int.
func numericBlockPart(blockID string) float64 {
	match := blockNumericPart.FindStringSubmatch(blockID)
	if match == nil {
		return 0
	}
	value, err := strconv.ParseFloat(match[1], 64)
	if err != nil && value == 0 {
		return 0
	}
	return value
}

// FindActiveAncestor walks a block's lineage (its directBlockIds, then theirs)
// breadth-first and returns the nearest ACTIVE ancestor block id, or nil.
func FindActiveAncestor(state *CompressionState, blockID string) *string {
	start := BlockByID(state, blockID)
	if start == nil {
		return nil
	}
	queue := append([]string{}, start.DirectBlockIDs...)
	visited := make(map[string]struct{})
	for len(queue) > 0 {
		currentID := queue[0]
		queue = queue[1:]
		if _, ok := visited[currentID]; ok {
			continue
		}
		visited[currentID] = struct{}{}
		current := BlockByID(state, currentID)
		if current == nil {
			continue
		}
		if current.Active {
			id := current.BlockID
			return &id
		}
		for _, ancestorID := range current.DirectBlockIDs {
			if _, ok := visited[ancestorID]; !ok {
				queue = append(queue, ancestorID)
			}
		}
	}
	return nil
}

// DeactivateOptions mirrors DeactivateOptions in kernel/src/decompress.ts.
type DeactivateOptions struct {
	// Deep also deactivates every nested descendant of the target blocks.
	Deep bool
}

// DeactivateBlock returns a new state whose target blocks are inactive
// (immutable; the input state is untouched), optionally cascading to nested
// descendants.
func DeactivateBlock(state *CompressionState, blockIDs []string, options DeactivateOptions) *CompressionState {
	targets := make(map[string]struct{}, len(blockIDs))
	for _, id := range blockIDs {
		targets[id] = struct{}{}
	}

	updated := make([]*CompressionBlock, 0, len(state.Blocks))
	for _, block := range state.Blocks {
		if _, ok := targets[block.BlockID]; !ok || !block.Active {
			updated = append(updated, block)
			continue
		}
		clone := *block
		clone.Active = false
		updated = append(updated, &clone)
	}

	final := updated
	if options.Deep {
		visited := make(map[string]struct{})
		queue := make([]string, 0)
		for _, id := range blockIDs {
			if block := findBlock(updated, id); block != nil {
				queue = append(queue, block.DirectBlockIDs...)
			}
		}
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			if _, ok := visited[id]; ok {
				continue
			}
			visited[id] = struct{}{}
			next := make([]*CompressionBlock, len(final))
			copy(next, final)
			for index, block := range final {
				if block.BlockID != id {
					continue
				}
				queue = append(queue, block.DirectBlockIDs...)
				if block.Active {
					clone := *block
					clone.Active = false
					next[index] = &clone
				}
			}
			final = next
		}
	}

	result := *state
	result.Blocks = final
	return &result
}

func findBlock(blocks []*CompressionBlock, blockID string) *CompressionBlock {
	for _, block := range blocks {
		if block.BlockID == blockID {
			return block
		}
	}
	return nil
}

// RestoredPreviewResult mirrors RestoredPreviewResult in
// kernel/src/decompress.ts.
type RestoredPreviewResult struct {
	Preview       string `json:"preview"`
	RestoredCount int    `json:"restoredCount"`
}

// BuildRestoredContentPreview renders a short preview of the messages that were
// covered before an operation and are no longer covered by any active block.
func BuildRestoredContentPreview(messages []CoreMessage, beforeActiveMessageIDs map[string]struct{}, state *CompressionState) RestoredPreviewResult {
	restored := make([]CoreMessage, 0)
	for index := range messages {
		message := &messages[index]
		if _, ok := beforeActiveMessageIDs[message.ID]; !ok {
			continue
		}
		stillCovered := false
		for _, block := range state.Blocks {
			if !block.Active {
				continue
			}
			for _, id := range block.EffectiveMessageIDs {
				if id == message.ID {
					stillCovered = true
					break
				}
			}
			if stillCovered {
				break
			}
		}
		if !stillCovered {
			restored = append(restored, *message)
		}
	}
	if len(restored) == 0 {
		return RestoredPreviewResult{Preview: "", RestoredCount: 0}
	}

	const maxPreview = 2000
	const maxPerMessage = 200
	lines := make([]string, 0, len(restored))
	totalLength := 0
	for index := range restored {
		if totalLength >= maxPreview {
			break
		}
		message := &restored[index]
		text := ""
		if message.Text != nil {
			text = *message.Text
		}
		truncated := text
		if utf16Units(text) > maxPerMessage {
			truncated = ClampPrefix(text, maxPerMessage) + "..."
		}
		label := "[" + string(message.Role) + "] " + truncated
		if message.ToolName != nil && *message.ToolName != "" && message.ContentType != ContentTypeText {
			label = *message.ToolName + ": " + truncated
		}
		lines = append(lines, label)
		totalLength += utf16Units(label) + 1
	}
	return RestoredPreviewResult{
		Preview:       strings.Join(lines, "\n"),
		RestoredCount: len(restored),
	}
}

// CollectedContentResult mirrors CollectedContentResult in
// kernel/src/decompress.ts.
type CollectedContentResult struct {
	// Text is the rendered, human-readable content (empty when Count is 0).
	Text string `json:"text"`
	// Count is the number of items rendered: direct messages plus nested
	// summaries (full=false) or all messages (full=true).
	Count int `json:"count"`
}

// CollectContentOptions mirrors CollectContentOptions in kernel/src/decompress.ts.
type CollectContentOptions struct {
	// Full recurses through all nested tiers to original messages. Default
	// (false) is one tier up: nested ACTIVE children stay folded and their
	// summaries are rendered in place of their messages.
	Full bool
}

// CollectBlockContent collects a block's content as a readable string WITHOUT
// modifying state — the cache-safe decompress primitive. The block stays
// compressed, its summary stays in place, and the full content is returned as
// text for the caller to surface.
//
// full=false (default): one tier up. Nested ACTIVE children stay folded; their
// summaries are rendered in place of their messages, and the block's own direct
// messages are rendered in full. full=true: recurse through all nested tiers;
// every effective message is rendered in full.
func CollectBlockContent(state *CompressionState, block *CompressionBlock, messages []CoreMessage, options CollectContentOptions) CollectedContentResult {
	targetIDs := make(map[string]struct{}, len(block.EffectiveMessageIDs))
	for _, id := range block.EffectiveMessageIDs {
		targetIDs[id] = struct{}{}
	}

	if options.Full {
		rendered := make([]string, 0)
		count := 0
		for index := range messages {
			message := &messages[index]
			if _, ok := targetIDs[message.ID]; !ok {
				continue
			}
			rendered = append(rendered, formatCollectedMessage(message))
			count++
		}
		if count == 0 {
			return CollectedContentResult{Text: "", Count: 0}
		}
		return CollectedContentResult{Text: strings.Join(rendered, "\n\n"), Count: count}
	}

	// One tier up: messages covered by nested ACTIVE children stay folded (their
	// summaries shown); the block's own direct messages shown in full.
	nestedChildren := make([]*CompressionBlock, 0)
	nestedCovered := make(map[string]struct{})
	for _, childID := range block.DirectBlockIDs {
		child := BlockByID(state, childID)
		if child == nil || !child.Active {
			continue
		}
		nestedChildren = append(nestedChildren, child)
		for _, id := range child.EffectiveMessageIDs {
			nestedCovered[id] = struct{}{}
		}
	}

	parts := make([]string, 0, len(nestedChildren)+len(block.DirectMessageIDs))
	for _, child := range nestedChildren {
		label := child.BlockID
		if child.Topic != nil && *child.Topic != "" {
			label = child.BlockID + ": " + *child.Topic
		}
		parts = append(parts, SummaryHeader+" — "+label+"\n"+child.Summary)
	}

	directCount := 0
	for index := range messages {
		message := &messages[index]
		if _, ok := targetIDs[message.ID]; !ok {
			continue
		}
		if _, covered := nestedCovered[message.ID]; covered {
			continue
		}
		parts = append(parts, formatCollectedMessage(message))
		directCount++
	}

	count := directCount + len(nestedChildren)
	if count == 0 {
		return CollectedContentResult{Text: "", Count: 0}
	}
	return CollectedContentResult{Text: strings.Join(parts, "\n\n"), Count: count}
}

func formatCollectedMessage(message *CoreMessage) string {
	text := ""
	if message.Text != nil {
		text = *message.Text
	}
	if message.ToolName != nil && *message.ToolName != "" && message.ContentType != ContentTypeText {
		return "[" + string(message.Role) + " • " + *message.ToolName + "]\n" + text
	}
	return "[" + string(message.Role) + "]\n" + text
}

// InlineRestoreResult mirrors InlineRestoreResult in kernel/src/decompress.ts.
type InlineRestoreResult struct {
	Restored bool   `json:"restored"`
	BlockID  string `json:"blockId"`
	// RestoredStartRef/RestoredEndRef are the m-refs of the block span's first
	// and last message; omitted when not derivable (e.g. a multi-segment
	// restore), in which case the adapter degrades to a generic re-fold hint.
	RestoredStartRef *string `json:"restoredStartRef,omitempty"`
	RestoredEndRef   *string `json:"restoredEndRef,omitempty"`
}

// MarkBlockRestoredInline mirrors markBlockRestoredInline(): the
// inline-decompress marker for refold-in-place (#398). The block stays ACTIVE
// and no refs or ids move — only the flag flips. Returns the input state pointer
// unchanged and a nil result when the block does not exist.
func MarkBlockRestoredInline(state *CompressionState, blockID string) (*CompressionState, *InlineRestoreResult) {
	existing := BlockByID(state, blockID)
	if existing == nil {
		return state, nil
	}
	blocks := make([]*CompressionBlock, 0, len(state.Blocks))
	for _, block := range state.Blocks {
		if block.BlockID != blockID {
			blocks = append(blocks, block)
			continue
		}
		clone := *block
		restored := true
		clone.RestoredInline = &restored
		blocks = append(blocks, &clone)
	}
	span := ResolveBlockSpan(existing, state.MessageRefs.ByRaw)
	result := &InlineRestoreResult{Restored: true, BlockID: blockID}
	if span != nil {
		startRef := span.StartRef
		endRef := span.EndRef
		result.RestoredStartRef = &startRef
		result.RestoredEndRef = &endRef
	}
	updated := *state
	updated.Blocks = blocks
	return &updated, result
}

// ActiveAncestorIDs returns all ACTIVE ancestors of a block (#398), nearest
// generation first: a block P is an ancestor when its directBlockIds reach
// blockID; the walk keeps climbing through inactive intermediates up to live
// parents.
func ActiveAncestorIDs(state *CompressionState, blockID string) []string {
	out := make([]string, 0)
	visited := map[string]struct{}{blockID: {}}
	frontier := []string{blockID}
	for len(frontier) > 0 {
		next := make([]string, 0)
		for _, block := range state.Blocks {
			if _, ok := visited[block.BlockID]; ok {
				continue
			}
			reaches := false
			for _, id := range block.DirectBlockIDs {
				for _, candidate := range frontier {
					if id == candidate {
						reaches = true
						break
					}
				}
				if reaches {
					break
				}
			}
			if !reaches {
				continue
			}
			visited[block.BlockID] = struct{}{}
			if block.Active {
				out = append(out, block.BlockID)
			}
			next = append(next, block.BlockID)
		}
		frontier = next
	}
	return out
}
