package acp

import (
	"regexp"
	"strconv"
)

// This file ports kernel/src/rules.ts: persistent rules ("acp_rule") — durable
// reminders recorded for future turns. Hosts hold live CompressionState
// objects and discard returned states, so these helpers mutate `state` in
// place and return only an ok/error result. The rules slice is replaced (never
// spliced) so hosts that captured ListRules output keep a stable snapshot.

// RuleToolName mirrors RULE_TOOL_NAME.
const RuleToolName = "acp_rule"

// RuleLimits mirrors RuleLimits.
type RuleLimits struct {
	MaxRules     int
	MaxRuleChars int
}

// DefaultRuleLimits mirrors DEFAULT_RULE_LIMITS.
var DefaultRuleLimits = RuleLimits{MaxRules: 50, MaxRuleChars: 300}

// RulesUsagePrompt mirrors RULES_USAGE_PROMPT.
const RulesUsagePrompt = "Use the acp_rule tool to record short, principle-level reminders that must survive context compression:\n" +
	"- behavioral corrections the user has had to repeat more than once,\n" +
	"- project invariants the user explicitly asked you to remember,\n" +
	"- pitfalls you ran into once and must not run into again.\n" +
	"Rules are re-injected into the system prompt every turn. Omit the text argument to list recorded rules."

// ListRules mirrors listRules. A nil state.rules reads as the empty list.
func ListRules(state *CompressionState) []RuleRecord {
	if state.Rules == nil {
		return []RuleRecord{}
	}
	return state.Rules
}

// ResolveRuleLimits mirrors resolveRuleLimits: `config.rules` overrides on top
// of the defaults. A nil config or nil config.Rules keeps the defaults, and a
// nil override field (Go zero) falls back to the default too.
func ResolveRuleLimits(config *Config) RuleLimits {
	resolved := DefaultRuleLimits
	if config == nil || config.Rules == nil {
		return resolved
	}
	if config.Rules.MaxRules != nil {
		resolved.MaxRules = *config.Rules.MaxRules
	}
	if config.Rules.MaxRuleChars != nil {
		resolved.MaxRuleChars = *config.Rules.MaxRuleChars
	}
	return resolved
}

var ruleIDPattern = regexp.MustCompile(`^rule(\d+)$`)

func highestRuleNumber(state *CompressionState) int {
	highest := 0
	for _, rule := range state.Rules {
		match := ruleIDPattern.FindStringSubmatch(rule.ID)
		if match == nil {
			continue
		}
		number, err := strconv.Atoi(match[1])
		if err == nil && number > highest {
			highest = number
		}
	}
	return highest
}

// AllocateRuleID mirrors allocateRuleId: the id the next AddRule call would
// issue, without touching state. Never re-issues an issued id: the counter is
// monotonic and the hand-crafted-state guard backfills it from the highest
// surviving id.
func AllocateRuleID(state *CompressionState) string {
	next := state.NextRuleID
	if next == 0 {
		next = 1
	}
	if candidate := highestRuleNumber(state) + 1; candidate > next {
		next = candidate
	}
	return "rule" + strconv.Itoa(next)
}

// AddRuleResult mirrors the AddRuleResult union. OK false carries Error; OK
// true carries Rule.
type AddRuleResult struct {
	OK    bool        `json:"ok"`
	Rule  *RuleRecord `json:"rule,omitempty"`
	Error string      `json:"error,omitempty"`
}

// RuleLimitOverrides mirrors Partial<RuleLimits>: each nil field keeps the
// default. Explicit zero is therefore expressible (unlike a plain RuleLimits).
type RuleLimitOverrides struct {
	MaxRules     *int
	MaxRuleChars *int
}

// Limits converts resolved limits into the override shape (both fields set).
func (limits RuleLimits) Overrides() RuleLimitOverrides {
	maxRules := limits.MaxRules
	maxRuleChars := limits.MaxRuleChars
	return RuleLimitOverrides{MaxRules: &maxRules, MaxRuleChars: &maxRuleChars}
}

// AddRule mirrors addRule. limits nil (or a nil field) keeps the defaults.
func AddRule(state *CompressionState, text string, limits *RuleLimitOverrides) AddRuleResult {
	maxRules := DefaultRuleLimits.MaxRules
	maxRuleChars := DefaultRuleLimits.MaxRuleChars
	if limits != nil {
		if limits.MaxRules != nil {
			maxRules = *limits.MaxRules
		}
		if limits.MaxRuleChars != nil {
			maxRuleChars = *limits.MaxRuleChars
		}
	}
	trimmed := trimJSSpace(text)
	if trimmed == "" {
		return AddRuleResult{Error: "rule text is empty — provide the reminder to record."}
	}
	if jsStringLength(trimmed) > maxRuleChars {
		return AddRuleResult{Error: strconv.Itoa(jsStringLength(trimmed)) + " chars exceeds the " +
			strconv.Itoa(maxRuleChars) + "-char limit — keep rules short and principle-level."}
	}
	rules := ListRules(state)
	for _, rule := range rules {
		if rule.Text == trimmed {
			return AddRuleResult{Error: "identical rule already exists (" + rule.ID + ") — no change."}
		}
	}
	if len(rules) >= maxRules {
		return AddRuleResult{Error: "rule limit reached (" + strconv.Itoa(maxRules) + ") — remove or clear outdated rules first."}
	}
	next := state.NextRuleID
	if next == 0 {
		next = 1
	}
	if candidate := highestRuleNumber(state) + 1; candidate > next {
		next = candidate
	}
	rule := RuleRecord{ID: "rule" + strconv.Itoa(next), Text: trimmed}
	nextRules := make([]RuleRecord, 0, len(rules)+1)
	nextRules = append(nextRules, rules...)
	nextRules = append(nextRules, rule)
	state.Rules = nextRules
	state.NextRuleID = next + 1
	return AddRuleResult{OK: true, Rule: &rule}
}

// RemoveRuleResult mirrors the RemoveRuleResult union.
type RemoveRuleResult struct {
	OK    bool        `json:"ok"`
	Rule  *RuleRecord `json:"rule,omitempty"`
	Error string      `json:"error,omitempty"`
}

// RemoveRule mirrors removeRule.
func RemoveRule(state *CompressionState, id string) RemoveRuleResult {
	rules := ListRules(state)
	trimmed := trimJSSpace(id)
	var target *RuleRecord
	for i := range rules {
		if rules[i].ID == trimmed {
			rule := rules[i]
			target = &rule
			break
		}
	}
	if target == nil {
		return RemoveRuleResult{Error: "no rule with id \"" + trimmed +
			"\" — list current rules first (omit the text argument)."}
	}
	nextRules := make([]RuleRecord, 0, len(rules))
	for _, rule := range rules {
		if rule.ID == target.ID {
			continue
		}
		nextRules = append(nextRules, rule)
	}
	state.Rules = nextRules
	return RemoveRuleResult{OK: true, Rule: target}
}

// ClearRulesResult mirrors ClearRulesResult.
type ClearRulesResult struct {
	OK    bool `json:"ok"`
	Count int  `json:"count"`
}

// ClearRules mirrors clearRules.
func ClearRules(state *CompressionState) ClearRulesResult {
	count := len(ListRules(state))
	state.Rules = []RuleRecord{}
	return ClearRulesResult{OK: true, Count: count}
}

// FormatRulesForPrompt mirrors formatRulesForPrompt: the system-prompt section
// for adapters with rules enabled. Returns "" when no rules exist so empty
// sessions pay zero tokens.
func FormatRulesForPrompt(state *CompressionState) string {
	rules := ListRules(state)
	if len(rules) == 0 {
		return ""
	}
	out := "# Persistent rules (recorded via acp_rule — kept across compression)"
	for _, rule := range rules {
		out += "\n- [" + rule.ID + "] " + rule.Text
	}
	return out
}

// FormatRulesList mirrors formatRulesList: plain numbered rendering for the
// acp_rule tool result.
func FormatRulesList(rules []RuleRecord) string {
	out := ""
	for i, rule := range rules {
		if i > 0 {
			out += "\n"
		}
		out += strconv.Itoa(i+1) + ". [" + rule.ID + "] " + rule.Text
	}
	return out
}
