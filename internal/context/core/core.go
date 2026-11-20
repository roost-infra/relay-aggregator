package core

import (
	"fmt"
	"strings"
)

func firstUserIndex(messages []Message) int {
	for i := range messages {
		if strings.EqualFold(strings.TrimSpace(messages[i].Role), "user") {
			return i
		}
	}
	return -1
}

// ProcessTurn runs the canonical per-request pipeline:
//
//	assign-refs -> sync-blocks -> merge-blocks -> prune -> filter ->
//	hide-context-tools -> recompute ranges -> nudge -> emergency-truncate ->
//	render-refs
//
// It is pure with respect to the caller's values: the input state and message
// slice are never mutated, and every returned value is a fresh copy.
func (k *Kernel) ProcessTurn(messages []Message, state State, cfg Config, tokenCount int64) (result ProcessResult) {
	originalState := state
	originalMessages := messages
	defer func() {
		if recovered := recover(); recovered != nil {
			result = ProcessResult{
				Messages: cloneMessages(originalMessages),
				State:    originalState,
				Nudge:    nil,
			}
		}
	}()

	state = cloneState(state)
	ensureState(&state)
	work := cloneMessages(messages)
	if tokenCount < 0 {
		tokenCount = 0
	}

	if idx := firstUserIndex(work); idx >= 0 {
		work[idx].Pinned = true
	}
	assignRefs(work, &state)

	if !cfg.Enabled {
		// A disabled kernel is a true no-op: no refs, no rendering, no prune.
		// The engine normally skips the call entirely; this keeps direct users
		// byte-identical to the uncompressed path.
		return ProcessResult{Messages: cloneMessages(messages), State: cloneState(state)}
	}

	syncBlocks(work, &state, cfg)
	mergeBlocks(&state, cfg)

	pruned, dropped := pruneMessages(work, state)
	visible := filterMessages(pruned)
	visible = hideContextToolCalls(visible)
	visible = stripOrphanedToolResults(visible)
	visible = stripOrphanedToolCalls(visible)
	visible = stripOrphanedReasoning(visible)

	protection := computeProtection(visible, state, cfg)
	ranges := buildCompressibleRanges(visible, state, cfg, protection)
	// Trigger bookkeeping (idle/cooldown windows) runs once per prepared turn,
	// before the decision, mirroring evaluateSelfHealRound's per-request
	// evaluation in billion-context.
	advanceTriggerTurn(&state, cfg)
	decision := k.DecideNudge(state, tokenCount, cfg, ranges)
	stampNudgeState(&state, decision, tokenCount)

	visible, _ = emergencyTruncate(visible, &state, cfg, tokenCount)
	dropped = dedupeStrings(dropped)

	// The nudge decision describes the pre-emergency view (it was computed
	// before the last-resort cut), while Status must describe the view that is
	// actually being returned. Recompute only the snapshot.
	finalProtection := computeProtection(visible, state, cfg)
	finalRanges := buildCompressibleRanges(visible, state, cfg, finalProtection)

	rendered := renderRefs(visible, state)
	state.LastComposition = compositionOf(rendered)
	state.LastRanges = append([]RangeStat(nil), finalRanges...)
	ensureState(&state)
	return ProcessResult{
		Messages: rendered,
		State:    state,
		Nudge:    &decision,
		Dropped:  dropped,
	}
}

// Decompress returns a copy of the block and the references of every original
// message it covers. It does not mutate state: restoring a block to the wire is
// a host decision.
func (k *Kernel) Decompress(blockID string, state State) (*Block, []string, error) {
	id := strings.TrimSpace(strings.ToLower(blockID))
	if strings.HasPrefix(id, summaryIDPrefix) {
		id = strings.TrimPrefix(id, summaryIDPrefix)
	}
	if id != "" && id[0] != 'b' {
		if n, err := parsePositiveInt(id); err == nil {
			id = fmt.Sprintf("b%d", n)
		}
	}
	block, ok := blockByID(state, id)
	if !ok {
		return nil, nil, fmt.Errorf("core: block %q not found", blockID)
	}
	copied := cloneBlock(*block)
	refs := make([]string, 0, len(copied.EffectiveMessageIDs))
	seen := make(map[string]bool)
	for _, key := range copied.EffectiveMessageIDs {
		ref := refOfKey(key, state)
		if ref == "" {
			ref = key
		}
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return &copied, refs, nil
}

func parsePositiveInt(s string) (int, error) {
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil || n <= 0 {
		return 0, fmt.Errorf("not a positive integer")
	}
	return n, nil
}
