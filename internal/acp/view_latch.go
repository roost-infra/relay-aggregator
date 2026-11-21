package acp

import (
	"encoding/json"
	"strconv"
	"strings"
)

// This file ports kernel/src/view-latch.ts: the fold-gated view latch (#3939
// ⑤) and its pre-transform snapshot node.

// PreTransformSnapshotNode mirrors preTransformSnapshotNode.
var PreTransformSnapshotNode = &PipelineNode{
	Name: "pre-transform-snapshot",
	Run: func(io *NodeIO, _ *PipelineContext) *NodeIO {
		next := *io
		effects := make(map[string]any, len(io.Effects)+1)
		for key, value := range io.Effects {
			effects[key] = value
		}
		effects["preTransformMessages"] = io.Messages
		next.Effects = effects
		return &next
	},
}

// ViewLatchNode mirrors viewLatchNode.
var ViewLatchNode = &PipelineNode{
	Name: "view-latch",
	Run: func(io *NodeIO, ctx *PipelineContext) *NodeIO {
		return ApplyViewLatch(io, ctx)
	},
}

func latchKeyEqual(a, b map[string]ViewLatchEntry) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if len(a) != len(b) {
		return false
	}
	for key, left := range a {
		right, ok := b[key]
		if !ok || !optionalStringEqual(left.Text, right.Text) || !optionalBoolEqual(left.Hidden, right.Hidden) {
			return false
		}
	}
	return true
}

func optionalStringEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func optionalBoolEqual(left, right *bool) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// ViewLatchConfigDigest mirrors viewLatchConfigDigest.
func ViewLatchConfigDigest(ctx *PipelineContext) string {
	if ctx == nil {
		return ""
	}
	absorb := ResolveAbsorbConfig(*ctx.Config)
	crush := ResolveCrushConfig(*ctx.Config)
	ccr := ResolveCcrConfig(*ctx.Config)
	var builder strings.Builder
	builder.WriteString(`{"absorb":{`)
	builder.WriteString(`"enabled":` + strconv.FormatBool(absorb.Enabled))
	builder.WriteString(`,"toolName":` + jsonString(absorb.ToolName))
	builder.WriteString(`,"minToolTokens":` + strconv.Itoa(absorb.MinToolTokens))
	builder.WriteString(`,"contextThresholdPct":` + jsonNumber(absorb.ContextThresholdPct))
	builder.WriteString(`,"excludeTools":` + jsonStringArray(absorb.ExcludeTools))
	if absorb.MediaOnly != nil {
		builder.WriteString(`,"mediaOnly":` + strconv.FormatBool(*absorb.MediaOnly))
	}
	builder.WriteString(`},"crush":{`)
	builder.WriteString(`"enabled":` + strconv.FormatBool(crush.Enabled))
	builder.WriteString(`,"minReduction":` + jsonNumber(crush.MinReduction))
	if crush.Strategies != nil {
		builder.WriteString(`,"strategies":{`)
		ids := sortedCrushStrategyIDs(crush.Strategies)
		for i, id := range ids {
			if i > 0 {
				builder.WriteString(",")
			}
			override := crush.Strategies[id]
			builder.WriteString(jsonString(id) + `:{`)
			if override.Enabled != nil {
				builder.WriteString(`"enabled":` + strconv.FormatBool(*override.Enabled))
				if override.ExcludeTools != nil {
					builder.WriteString(",")
				}
			}
			if override.ExcludeTools != nil {
				builder.WriteString(`"excludeTools":` + jsonStringArray(override.ExcludeTools))
			}
			builder.WriteString("}")
		}
		builder.WriteString("}")
	}
	builder.WriteString(`},"ccr":{`)
	builder.WriteString(`"enabled":` + strconv.FormatBool(ccr.Enabled))
	builder.WriteString(`,"toolName":` + jsonString(ccr.ToolName))
	builder.WriteString(`,"minToolTokens":` + strconv.Itoa(ccr.MinToolTokens))
	builder.WriteString(`,"excludeTools":` + jsonStringArray(ccr.ExcludeTools))
	builder.WriteString(`,"maxHeadChars":` + strconv.Itoa(ccr.MaxHeadChars))
	if ccr.RetrieveInlineTokens != nil {
		builder.WriteString(`,"retrieveInlineTokens":` + strconv.Itoa(*ccr.RetrieveInlineTokens))
	}
	builder.WriteString(`},"filters":{`)
	filtersEnabled := false
	var filters map[string]MessageFilterConfig
	if ctx.Config.MessageFilters != nil {
		filtersEnabled = ctx.Config.MessageFilters.Enabled
		filters = ctx.Config.MessageFilters.Filters
	}
	builder.WriteString(`"enabled":` + strconv.FormatBool(filtersEnabled))
	builder.WriteString(`,"filters":`)
	if filters == nil {
		builder.WriteString("null")
	} else {
		keys := make([]string, 0, len(filters))
		for key := range filters {
			keys = append(keys, key)
		}
		sortStrings(keys)
		builder.WriteString("{")
		for i, key := range keys {
			if i > 0 {
				builder.WriteString(",")
			}
			builder.WriteString(jsonString(key) + `:{"enabled":` + strconv.FormatBool(filters[key].Enabled) + "}")
		}
		builder.WriteString("}")
	}
	builder.WriteString("}}")
	return builder.String()
}

func jsonString(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return `""`
	}
	return string(encoded)
}

func jsonStringArray(values []string) string {
	if values == nil {
		return "[]"
	}
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = jsonString(value)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func jsonNumber(value float64) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "0"
	}
	return string(encoded)
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// ApplyViewLatch mirrors applyViewLatch.
func ApplyViewLatch(io *NodeIO, ctx *PipelineContext) *NodeIO {
	pre, ok := io.Effects["preTransformMessages"].([]CoreMessage)
	if !ok {
		return io
	}
	digest := ""
	if ctx != nil {
		digest = ViewLatchConfigDigest(ctx)
	}
	configChanged := digest != "" && (io.State.ViewLatchConfigDigest == nil || digest != *io.State.ViewLatchConfigDigest)
	var prev map[string]ViewLatchEntry
	if !configChanged {
		prev = io.State.ViewLatches
	}
	post := make(map[string]CoreMessage, len(io.Messages))
	for _, message := range io.Messages {
		if message.ID != "" {
			post[message.ID] = message
		}
	}
	out := make([]CoreMessage, 0, len(pre))
	latches := make(map[string]ViewLatchEntry)
	latchedTransform := false

	for _, message := range pre {
		if message.ID == "" || strings.HasPrefix(message.ID, RetrievedIDPrefix) {
			if transformed, ok := post[message.ID]; ok {
				out = append(out, transformed)
			}
			continue
		}
		ref, ok := io.State.MessageRefs.ByRaw[message.ID]
		if !ok || ref == BlockedRef {
			if transformed, ok := post[message.ID]; ok {
				out = append(out, transformed)
			}
			continue
		}
		transformed, hasTransformed := post[message.ID]
		prevEntry, hasPrev := prev[ref]
		if hasPrev {
			if prevEntry.Hidden != nil && *prevEntry.Hidden {
				latches[ref] = prevEntry
				continue
			}
			if prevEntry.Text == nil {
				if hasTransformed {
					out = append(out, message)
				}
				latches[ref] = prevEntry
				continue
			}
			latchedTransform = true
			if hasTransformed && transformed.Text != nil && *transformed.Text == *prevEntry.Text {
				out = append(out, transformed)
			} else {
				copied := message
				copied.Text = stringPtr(*prevEntry.Text)
				out = append(out, copied)
			}
			latches[ref] = prevEntry
			continue
		}
		if !hasTransformed {
			hidden := true
			latches[ref] = ViewLatchEntry{Text: nil, Hidden: &hidden}
			continue
		}
		if !optionalStringEqual(transformed.Text, message.Text) {
			entry := ViewLatchEntry{Text: transformed.Text}
			latches[ref] = entry
			latchedTransform = true
			out = append(out, transformed)
		} else {
			latches[ref] = ViewLatchEntry{Text: nil}
			out = append(out, message)
		}
	}

	if !configChanged && digestIsSame(io.State.ViewLatchConfigDigest, digest) && latchKeyEqual(io.State.ViewLatches, latches) {
		next := *io
		next.Messages = out
		return &next
	}
	if prev == nil && !latchedTransform {
		return io
	}
	next := *io
	next.Messages = out
	nextState := *io.State
	nextState.ViewLatches = latches
	if digest != "" {
		value := digest
		nextState.ViewLatchConfigDigest = &value
	}
	next.State = &nextState
	return &next
}

func digestIsSame(stored *string, digest string) bool {
	if stored == nil {
		return digest == ""
	}
	return *stored == digest
}

// ResetViewLatches mirrors resetViewLatches.
func ResetViewLatches(state *CompressionState) *CompressionState {
	if state.ViewLatches == nil {
		return state
	}
	copied := *state
	copied.ViewLatches = nil
	return &copied
}
