package acp

import (
	"sort"
	"strconv"
	"strings"
)

// This file ports kernel/src/truncate-tools.ts: the emergency last-resort
// truncation of oversized tool outputs (and, optionally, text).

const truncationMarker = "[truncated for context space]"

// TruncateOptions mirrors TruncateOptions. Pointer fields distinguish absent
// from zero; nil selects the upstream default.
type TruncateOptions struct {
	MinOutputTokens       *int
	KeepPrefixChars       *int
	KeepSuffixChars       *int
	ProtectRecentMessages *int
	IncludeTextMessages   bool
}

// TruncateResult mirrors TruncateResult.
type TruncateResult struct {
	Messages        []CoreMessage
	TruncatedCount  int
	SavedTokens     int
	CandidatesFound int
	TruncatedIDs    []string
}

// TruncateLargeToolOutputs mirrors truncateLargeToolOutputs.
func TruncateLargeToolOutputs(messages []CoreMessage, tokenCount int, config Config, countTokens TokenCountFn, options TruncateOptions) TruncateResult {
	minOutputTokens := 1000
	if options.MinOutputTokens != nil {
		minOutputTokens = *options.MinOutputTokens
	}
	keepPrefixChars := 2000
	if options.KeepPrefixChars != nil {
		keepPrefixChars = *options.KeepPrefixChars
	}
	keepSuffixChars := 2000
	if options.KeepSuffixChars != nil {
		keepSuffixChars = *options.KeepSuffixChars
	}
	protectRecentMessages := 3
	if options.ProtectRecentMessages != nil {
		protectRecentMessages = *options.ProtectRecentMessages
	}
	if countTokens == nil {
		countTokens = DefaultCountTokens
	}
	limit := config.ModelContextLimit
	if limit <= 0 || float64(tokenCount) < config.Truncate.Threshold*float64(limit) {
		return TruncateResult{Messages: messages, TruncatedIDs: []string{}}
	}

	protectedIndex := len(messages) - protectRecentMessages

	findCandidates := func(predicate func(CoreMessage) bool) []CoreMessage {
		found := make([]CoreMessage, 0)
		for i := 0; i < protectedIndex && i < len(messages); i++ {
			message := messages[i]
			if !predicate(message) {
				continue
			}
			text := ""
			if message.Text != nil {
				text = *message.Text
			}
			if text == "" || strings.Contains(text, truncationMarker) {
				continue
			}
			if countTokens(text) < minOutputTokens {
				continue
			}
			found = append(found, message)
		}
		sort.SliceStable(found, func(i, j int) bool {
			left, right := "", ""
			if found[i].Text != nil {
				left = *found[i].Text
			}
			if found[j].Text != nil {
				right = *found[j].Text
			}
			return countTokens(right) < countTokens(left)
		})
		return found
	}

	toolResults := findCandidates(func(message CoreMessage) bool {
		return message.ContentType == ContentTypeToolResult
	})
	var textMessages []CoreMessage
	if options.IncludeTextMessages {
		textMessages = findCandidates(func(message CoreMessage) bool {
			if message.ContentType != ContentTypeText {
				return false
			}
			if message.Role != RoleUser && message.Role != RoleAssistant {
				return false
			}
			if IsRenderedSummaryMessage(message) || IsRetrievedMessage(message) {
				return false
			}
			return !(message.Text != nil && strings.HasPrefix(*message.Text, SummaryHeader))
		})
	}
	candidatesFound := len(toolResults) + len(textMessages)

	truncatedCount := 0
	savedTokens := 0
	remaining := tokenCount
	targetTokens := config.Truncate.Threshold * float64(limit) * 0.9
	replacements := make(map[string]string)
	truncatedIDs := make([]string, 0)

	applyTo := func(candidates []CoreMessage) {
		for _, candidate := range candidates {
			if float64(remaining) <= targetTokens {
				break
			}
			original := ""
			if candidate.Text != nil {
				original = *candidate.Text
			}
			tokens := countTokens(original)
			originalUnits := utf16Units(original)
			if originalUnits <= keepPrefixChars+keepSuffixChars {
				continue
			}
			marker := "\n\n..." + truncationMarker + " — original ~" + strconv.Itoa(tokens) + " tokens]...\n\n"
			maxKeep := originalUnits - utf16Units(marker) - 4
			if maxKeep < 64 {
				continue
			}
			keep := keepPrefixChars + keepSuffixChars
			if maxKeep < keep {
				keep = maxKeep
			}
			prefixKeep := keep / 2
			suffixKeep := keep - prefixKeep
			prefix := ClampPrefix(original, prefixKeep)
			suffix := ClampWindow(original, originalUnits-suffixKeep, originalUnits)
			replacement := prefix + marker + suffix
			if utf16Units(replacement) >= originalUnits {
				continue
			}
			replacements[candidate.ID] = replacement
			truncatedIDs = append(truncatedIDs, candidate.ID)
			truncatedCount++
			remaining -= tokens - countTokens(replacement)
			savedTokens += tokens - countTokens(replacement)
		}
	}

	applyTo(toolResults)
	applyTo(textMessages)

	if len(replacements) == 0 {
		return TruncateResult{Messages: messages, CandidatesFound: candidatesFound, TruncatedIDs: []string{}}
	}
	out := make([]CoreMessage, len(messages))
	for i, message := range messages {
		if replacement, ok := replacements[message.ID]; ok {
			copied := message
			copied.Text = stringPtr(replacement)
			out[i] = copied
			continue
		}
		out[i] = message
	}
	return TruncateResult{
		Messages:        out,
		TruncatedCount:  truncatedCount,
		SavedTokens:     savedTokens,
		CandidatesFound: candidatesFound,
		TruncatedIDs:    truncatedIDs,
	}
}
