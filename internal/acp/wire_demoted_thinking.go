package acp

import "strings"

// This file ports kernel/src/wire/demoted-thinking.ts.

// DemotedSplit is the result of splitting inline demoted reasoning off a
// content string.
type DemotedSplit struct {
	Reasoning string
	Text      string
}

// DelimitedThinkingForm is one inline tag form a host emits.
type DelimitedThinkingForm struct {
	Open  string
	Close string
}

// DemotedThinkingForms mirrors FORMS: the three inline tag forms hosts
// actually emit (glm/deepseek/kimi/qwen3/hermes, anthropic/minimax/xml,
// gemini). Extend here, never fork a second copy.
var DemotedThinkingForms = []DelimitedThinkingForm{
	{Open: "<think>\n", Close: "\n</think>"},
	{Open: "<thinking>\n", Close: "\n</thinking>"},
	{Open: "```thinking\n", Close: "\n```"},
}

// SplitDemotedThinking mirrors splitDemotedThinking: if content starts with one
// or more inline demoted-thinking blocks, split them out. nil means no tag
// opens the content (the common case), so callers keep the content as-is.
// Malformed (unterminated) or empty blocks do not match; the content is then
// treated as plain text, never dropped.
func SplitDemotedThinking(content string) *DemotedSplit {
	rest := content
	parts := make([]string, 0, 1)
	for {
		matched := false
		for _, form := range DemotedThinkingForms {
			if !strings.HasPrefix(rest, form.Open) {
				continue
			}
			body := rest[len(form.Open):]
			end := strings.Index(body, form.Close)
			if end < 0 {
				continue
			}
			inner := body[:end]
			if len(inner) == 0 {
				continue
			}
			parts = append(parts, inner)
			rest = body[end+len(form.Close):]
			// Glue the demotion renderer inserts between a demoted block and
			// the block that follows it.
			if strings.HasPrefix(rest, "\n") {
				rest = rest[1:]
			}
			matched = true
			break
		}
		if !matched {
			break
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return &DemotedSplit{Reasoning: strings.Join(parts, "\n"), Text: rest}
}
