package acp

import (
	"regexp"
	"strconv"
	"strings"
)

// This file ports kernel/src/output-steering.ts: turn classification,
// verbosity levels, clamp-only effort routing, and steering placement.

// TurnKind mirrors TurnKind.
type TurnKind string

const (
	TurnKindNewUserAsk             TurnKind = "new_user_ask"
	TurnKindMechanicalContinuation TurnKind = "mechanical_continuation"
	TurnKindErrorContinuation      TurnKind = "error_continuation"
	TurnKindUnknown                TurnKind = "unknown"
)

// StructuralBlock mirrors StructuralBlock.
type StructuralBlock struct {
	Kind    string
	IsError *bool
}

// StructuralMessage mirrors StructuralMessage. Text nil means absent.
type StructuralMessage struct {
	Role   string
	Text   *string
	Blocks []StructuralBlock
}

// ClassifyTurn mirrors classifyTurn.
func ClassifyTurn(messages []StructuralMessage) TurnKind {
	if len(messages) == 0 {
		return TurnKindUnknown
	}
	last := messages[len(messages)-1]
	if last.Role != "user" {
		return TurnKindUnknown
	}
	if last.Text != nil {
		if trimJSSpace(*last.Text) != "" {
			return TurnKindNewUserAsk
		}
		return TurnKindUnknown
	}
	if len(last.Blocks) == 0 {
		return TurnKindUnknown
	}
	sawToolResult := false
	sawError := false
	for _, block := range last.Blocks {
		switch block.Kind {
		case "tool_result":
			sawToolResult = true
			if block.IsError != nil && *block.IsError {
				sawError = true
			}
		case "text", "image", "document":
			return TurnKindNewUserAsk
		default:
			return TurnKindUnknown
		}
	}
	if sawError {
		return TurnKindErrorContinuation
	}
	if sawToolResult {
		return TurnKindMechanicalContinuation
	}
	return TurnKindUnknown
}

// Verbosity levels.
const (
	MinVerbosityLevel     = 0
	MaxVerbosityLevel     = 4
	DefaultVerbosityLevel = 2
)

// VerbosityLevels mirrors VERBOSITY_LEVELS.
var VerbosityLevels = map[int]string{
	1: "Skip preamble and postamble. Do not announce what you are about to do or recap what you just did; start with the substance.",
	2: "Skip preamble and postamble; start with the substance. Never restate code, file contents, diffs, or tool output that already appear in this conversation — reference them by path and line instead. After a tool call succeeds, continue without narrating the result.",
	3: "Skip preamble and postamble. Never restate code, file contents, diffs, or tool output already in this conversation — cite the exact file path and line or symbol instead, always; a reference that omits the location is not a reference. Give conclusions only; omit rationale unless the user asks why. Prefer the smallest edit over rewriting whole files. Keep prose to the minimum needed to be unambiguous. Never drop anything the turn or task needs to be correct, including negations (not, never, no, only, except) — shorten how you say it, not what you say. Use full prose for destructive or irreversible actions, security warnings, and any multi-step sequence where brevity would create ambiguity.",
	4: "Minimum tokens. Fragments fine. No preamble, no postamble, no restating context, no rationale. Answer, smallest-possible edits, nothing else. Never drop anything the turn or task needs to be correct, including negations (not, never, no, only, except). Use full prose for destructive or irreversible actions, security warnings, and any multi-step sequence where brevity would create ambiguity.",
}

// VerbosityDirective mirrors verbosityDirective. The bool reports null.
func VerbosityDirective(level int) (string, bool) {
	text, ok := VerbosityLevels[level]
	return text, ok
}

// DefaultSteeringSentinel mirrors DEFAULT_STEERING_SENTINEL.
const DefaultSteeringSentinel = "<acp_output_steering>"

// RenderSteeringBlock mirrors renderSteeringBlock. The bool reports null.
func RenderSteeringBlock(level int, sentinel string) (string, bool) {
	if sentinel == "" {
		sentinel = DefaultSteeringSentinel
	}
	text, ok := VerbosityDirective(level)
	if !ok {
		return "", false
	}
	return sentinel + "\n" + text + "\n</" + sentinel[1:], true
}

// SteeringPlacement mirrors SteeringPlacement.
type SteeringPlacement struct {
	Updated string `json:"updated"`
	Changed bool   `json:"changed"`
}

// ApplySteeringToPrompt mirrors applySteeringToPrompt.
func ApplySteeringToPrompt(existing, block, sentinel string) SteeringPlacement {
	if sentinel == "" {
		sentinel = DefaultSteeringSentinel
	}
	suffix := "</" + sentinel[1:]
	start := strings.Index(existing, sentinel)
	if start >= 0 {
		found := strings.Index(existing[start:], suffix)
		end := len(existing)
		if found >= 0 {
			end = start + found + len(suffix)
		}
		prefix := trailingWhitespacePattern.ReplaceAllString(existing[:start], "")
		tail := leadingNewlinesPattern.ReplaceAllString(existing[end:], "")
		parts := make([]string, 0, 3)
		for _, part := range []string{prefix, block, tail} {
			if len(part) > 0 {
				parts = append(parts, part)
			}
		}
		updated := strings.Join(parts, "\n\n")
		return SteeringPlacement{Updated: updated, Changed: updated != existing}
	}
	trimmed := trimJSSpace(existing)
	var updated string
	if len(trimmed) > 0 {
		updated = trailingWhitespacePattern.ReplaceAllString(existing, "") + "\n\n" + block
	} else {
		updated = block
	}
	return SteeringPlacement{Updated: updated, Changed: updated != existing}
}

var (
	trailingWhitespacePattern = regexp.MustCompile(`\s+$`)
	leadingNewlinesPattern    = regexp.MustCompile(`^\n+`)
)

// EffortLadder mirrors EFFORT_LADDER (ascending).
var EffortLadder = []string{"minimal", "low", "medium", "high", "xhigh"}

// ClampEffortToFloor mirrors clampEffortToFloor. current may be any value;
// the bool reports null.
func ClampEffortToFloor(current any, floor string) (string, bool) {
	currentText, ok := current.(string)
	if !ok {
		return "", false
	}
	ci := -1
	for i, value := range EffortLadder {
		if value == currentText {
			ci = i
			break
		}
	}
	if ci == -1 {
		return "", false
	}
	fi := -1
	for i, value := range EffortLadder {
		if value == floor {
			fi = i
			break
		}
	}
	if fi == -1 {
		fi = 1
	}
	if ci > fi {
		return floor, true
	}
	return "", false
}

// OutputSteeringConfig mirrors OutputSteeringConfig.
type OutputSteeringConfig struct {
	Enabled        bool `json:"enabled"`
	VerbosityLevel int  `json:"verbosityLevel"`
	EffortRouting  bool `json:"effortRouting"`
}

// DefaultOutputSteeringConfig mirrors DEFAULT_OUTPUT_STEERING_CONFIG.
var DefaultOutputSteeringConfig = OutputSteeringConfig{
	Enabled:        false,
	VerbosityLevel: DefaultVerbosityLevel,
	EffortRouting:  true,
}

// ResolveVerbosityLevel mirrors resolveVerbosityLevel. v nil means omitted.
func ResolveVerbosityLevel(v any) (int, *string) {
	level := 0
	isInteger := false
	switch number := v.(type) {
	case int:
		level, isInteger = number, true
	case float64:
		if number == float64(int(number)) {
			level, isInteger = int(number), true
		}
	}
	if isInteger && level >= MinVerbosityLevel && level <= MaxVerbosityLevel {
		return level, nil
	}
	fallback := DefaultOutputSteeringConfig.VerbosityLevel
	if v == nil {
		return fallback, nil
	}
	rendered := ""
	if text, ok := v.(string); ok {
		rendered = jsonString(text)
	} else {
		rendered = stringifyJSJSON(v)
	}
	warning := "[config] outputSteering.verbosityLevel must be an integer " +
		strconv.Itoa(MinVerbosityLevel) + "-" + strconv.Itoa(MaxVerbosityLevel) + "; got " +
		rendered + " — falling back to " + strconv.Itoa(fallback)
	return fallback, &warning
}

// ResolveOutputSteeringConfig mirrors resolveOutputSteeringConfig.
func ResolveOutputSteeringConfig(v any) (OutputSteeringConfig, []string) {
	if v == nil || !isPlainObject(v) {
		return DefaultOutputSteeringConfig, []string{}
	}
	level, warning := ResolveVerbosityLevel(objectValue(v, "verbosityLevel"))
	config := OutputSteeringConfig{
		Enabled:        objectValue(v, "enabled") == true,
		VerbosityLevel: level,
		EffortRouting:  objectValue(v, "effortRouting") != false,
	}
	warnings := make([]string, 0)
	if warning != nil {
		warnings = append(warnings, *warning)
	}
	return config, warnings
}

// OutputSteeringDecision mirrors OutputSteeringDecision.
type OutputSteeringDecision struct {
	TurnKind       TurnKind `json:"turnKind"`
	VerbosityLevel int      `json:"verbosityLevel"`
	LowerEffort    bool     `json:"lowerEffort"`
}

// DecideOutputSteering mirrors decideOutputSteering.
func DecideOutputSteering(messages []StructuralMessage, config OutputSteeringConfig) OutputSteeringDecision {
	turnKind := ClassifyTurn(messages)
	level := 0
	if config.Enabled {
		level = config.VerbosityLevel
	}
	return OutputSteeringDecision{
		TurnKind:       turnKind,
		VerbosityLevel: level,
		LowerEffort:    config.Enabled && config.EffortRouting && turnKind == TurnKindMechanicalContinuation,
	}
}
