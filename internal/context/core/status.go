package core

import (
	"sort"
	"strings"
	"unicode/utf8"
)

func compositionOf(messages []Message) map[string]int64 {
	comp := map[string]int64{
		"system":  0,
		"tool":    0,
		"summary": 0,
		"code":    0,
		"text":    0,
	}
	for _, m := range messages {
		tokens := CountMessageTokens(m)
		switch {
		case isRenderedSummary(m):
			comp["summary"] += tokens
		case strings.EqualFold(m.Role, "system"):
			comp["system"] += tokens
		case strings.EqualFold(m.ContentType, "tool-call") || strings.EqualFold(m.ContentType, "tool-result"):
			comp["tool"] += tokens
		case hasCodeFence(m.Text):
			comp["code"] += tokens
		default:
			comp["text"] += tokens
		}
	}
	return comp
}

func hasCodeFence(text string) bool { return strings.Count(text, "```") >= 2 }

func emptyComposition() map[string]int64 {
	return map[string]int64{
		"system":  0,
		"tool":    0,
		"summary": 0,
		"code":    0,
		"text":    0,
	}
}

// Status reports the last observed composition, active blocks, and the
// compressible ranges from the most recent ProcessTurn. When no snapshot is
// available it falls back to block summaries plus the unaccounted remainder.
func (k *Kernel) Status(state State, tokenCount int64, cfg Config) StatusReport {
	report := StatusReport{
		TokenCount:   tokenCount,
		Composition:  emptyComposition(),
		ActiveBlocks: activeBlocks(state),
	}
	_ = cfg
	if state.LastComposition != nil {
		for _, key := range []string{"system", "tool", "summary", "code", "text"} {
			report.Composition[key] = state.LastComposition[key]
		}
	} else {
		var summary int64
		for _, b := range state.Blocks {
			if !b.Active {
				continue
			}
			summary += EstimateTokens(b.Summary)
		}
		report.Composition["summary"] = summary
		remaining := tokenCount - summary
		if remaining > 0 {
			report.Composition["text"] = remaining
		}
	}
	var accounted int64
	for _, v := range report.Composition {
		accounted += v
	}
	if tokenCount > accounted {
		// Tokens outside the message array (system prompt, tool definitions)
		// are reported as system overhead.
		report.Composition["system"] += tokenCount - accounted
	}
	if len(state.LastRanges) > 0 {
		report.CompressibleRanges = append([]RangeStat(nil), state.LastRanges...)
	} else {
		// No per-turn snapshot: expose active blocks as distillation targets so
		// a caller inspecting a persisted state still sees actionable ranges.
		for _, b := range state.Blocks {
			if !b.Active || len(b.EffectiveMessageIDs) == 0 {
				continue
			}
			start := ""
			for _, key := range b.EffectiveMessageIDs {
				if ref := refOfKey(key, state); ref != "" {
					start = ref
					break
				}
			}
			end := ""
			for i := len(b.EffectiveMessageIDs) - 1; i >= 0; i-- {
				if ref := refOfKey(b.EffectiveMessageIDs[i], state); ref != "" {
					end = ref
					break
				}
			}
			if start == "" || end == "" {
				continue
			}
			report.CompressibleRanges = append(report.CompressibleRanges, RangeStat{
				StartRef: start,
				EndRef:   end,
				Tokens:   EstimateTokens(b.Summary),
				Chars:    int64(utf8.RuneCountInString(b.Summary)),
				Messages: len(b.EffectiveMessageIDs),
			})
		}
	}
	if report.ActiveBlocks == nil {
		report.ActiveBlocks = []Block{}
	}
	return report
}

// Search ranks block summaries and recent messages against a keyword query.
func (k *Kernel) Search(query string, state State, messages []Message) []SearchHit {
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(terms) == 0 {
		return nil
	}
	var hits []SearchHit
	covered := coveredMessageKeys(state)

	for _, b := range state.Blocks {
		text := strings.TrimSpace(b.Topic + "\n" + b.Summary)
		score := scoreText(text, terms)
		if score <= 0 {
			continue
		}
		if b.Active {
			score += 0.5
		}
		ref := b.BlockID
		for _, key := range b.EffectiveMessageIDs {
			if r := refOfKey(key, state); r != "" {
				ref = r
				break
			}
		}
		hits = append(hits, SearchHit{
			BlockID: b.BlockID,
			Ref:     ref,
			Snippet: snippetAround(text, terms, 200),
			Score:   score,
		})
	}

	start := 0
	if len(messages) > 50 {
		start = len(messages) - 50
	}
	for i := start; i < len(messages); i++ {
		m := messages[i]
		if isRenderedSummary(m) {
			continue
		}
		score := scoreText(m.Text, terms)
		if score <= 0 {
			continue
		}
		score *= 0.6
		if strings.EqualFold(m.Role, "user") {
			score *= 1.25
		}
		ref := refForMessage(m, state)
		if ref == "" {
			ref = messageKey(m)
		}
		hit := SearchHit{
			Ref:     ref,
			Snippet: snippetAround(m.Text, terms, 200),
			Score:   score,
		}
		if blockID, ok := covered[messageKey(m)]; ok {
			hit.BlockID = blockID
		}
		hits = append(hits, hit)
	}

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		if hits[i].Ref != hits[j].Ref {
			return hits[i].Ref < hits[j].Ref
		}
		return hits[i].BlockID < hits[j].BlockID
	})
	const limit = 10
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

func scoreText(text string, terms []string) float64 {
	if text == "" {
		return 0
	}
	lower := strings.ToLower(text)
	var score float64
	for _, term := range terms {
		if term == "" {
			continue
		}
		score += float64(strings.Count(lower, term))
	}
	phrase := strings.ToLower(strings.Join(terms, " "))
	if len(terms) > 1 && strings.Contains(lower, phrase) {
		score += 2
	}
	return score
}
