package acp

import "strings"

// This file ports kernel/src/rebuild.ts: fork-recovery, reconstructing
// compression state by replaying historical `compress` tool-call messages.
// Message refs (mNNNNN) are assigned by message order, so they are
// fork-stable — a ref in a historical compress input points to the same
// logical message after a fork regenerates IDs. The rebuilt state is an
// approximation: only raw model summaries are replayed (no protected-content
// enrichments). Arguments are parsed with the lenient ParseCompressArgs, so
// truncated or stringified historical inputs are salvaged instead of silently
// dropped.

// RebuildResult mirrors RebuildResult.
type RebuildResult struct {
	State         *CompressionState `json:"state"`
	BlocksRebuilt int               `json:"blocksRebuilt"`
}

// RebuildPorts mirrors RebuildPorts. Now is a Go-only addition (like
// Ports.Now): nil reads the wall clock, and fixtures pass a pinned value so
// replayed block createdAt values are comparable.
type RebuildPorts struct {
	CountTokens TokenCountFn
	Now         func() int64
}

// RebuildCompressionState mirrors rebuildCompressionState.
func RebuildCompressionState(state *CompressionState, messages []CoreMessage, config Config, ports RebuildPorts) RebuildResult {
	countTokens := ports.CountTokens
	if countTokens == nil {
		countTokens = DefaultCountTokens
	}
	core := CreateCore(Ports{CountTokens: countTokens, Now: ports.Now})
	refResult, err := AssignRefs(messages, AssignRefsOptions{
		Existing:  state.MessageRefs,
		NextIndex: HighestUsedIndex(state.MessageRefs) + 1,
		ShouldSkip: func(message CoreMessage) bool {
			return strings.HasPrefix(message.ID, RetrievedIDPrefix)
		},
	})
	if err != nil {
		// assignRefs only rejects a missing message id; upstream would throw.
		// Fail open with the state as-is rather than corrupting refs.
		return RebuildResult{State: state}
	}
	working := *state
	working.MessageRefs = refResult.Map

	invocations := collectCompressInvocations(messages)
	blocksRebuilt := 0
	for _, invocation := range invocations {
		parsed := ParseCompressArgs(invocation.raw, invocation.callID)
		if len(parsed.Ranges) == 0 {
			continue
		}
		result := core.ApplyCompression(ApplyCompressionInput{
			Ranges:   toApplyCompressionRanges(parsed.Ranges),
			Messages: messages,
			State:    &working,
			Config:   config,
		})
		working = *result.State
		blocksRebuilt += result.Result.BlocksCreated
	}
	return RebuildResult{State: &working, BlocksRebuilt: blocksRebuilt}
}

type compressInvocation struct {
	callID *string
	raw    string
}

func collectCompressInvocations(messages []CoreMessage) []compressInvocation {
	invocations := make([]compressInvocation, 0)
	for _, message := range messages {
		if message.ToolName == nil || *message.ToolName != "compress" || message.ContentType != ContentTypeToolCall {
			continue
		}
		raw := ""
		if message.Text != nil {
			raw = *message.Text
		}
		var callID *string
		if message.ToolCallID != nil {
			value := *message.ToolCallID
			callID = &value
		}
		invocations = append(invocations, compressInvocation{callID: callID, raw: raw})
	}
	return invocations
}

func toApplyCompressionRanges(ranges []CompressRangeSpec) []ApplyCompressionRange {
	out := make([]ApplyCompressionRange, 0, len(ranges))
	for _, spec := range ranges {
		out = append(out, ApplyCompressionRange{
			StartRef:        spec.StartRef,
			EndRef:          spec.EndRef,
			Summary:         spec.Summary,
			Topic:           spec.Topic,
			CompressCallID:  spec.CompressCallID,
			SummaryMaxChars: spec.SummaryMaxChars,
		})
	}
	return out
}
