package engine

// Tests for the stateless-history reconciliation + snapshot render port
// (billion-context #1921/#3756/#1195/#1001/#2432).
//
// Every test runs without network access: the upstream is simulated by
// Prepare + HandleUpstreamResponse + Settle, exactly as the gateway drives it.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
)

// captureObserver records the content-free events of one test run.
type captureObserver struct {
	mu     sync.Mutex
	events []Event
}

func (o *captureObserver) ObserveContextCompression(event Event) {
	o.mu.Lock()
	o.events = append(o.events, event)
	o.mu.Unlock()
}

func (o *captureObserver) last(result string) (Event, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := len(o.events) - 1; i >= 0; i-- {
		if o.events[i].Result == result {
			return o.events[i], true
		}
	}
	return Event{}, false
}

// lineageHarness drives one deterministic session through the engine.
type lineageHarness struct {
	t     *testing.T
	eng   *Engine
	store *recordingStore
	obs   *captureObserver
	key   string
	seq   int
}

func newLineageHarness(t *testing.T, mutate func(*ContextCompressionConfig)) *lineageHarness {
	t.Helper()
	cfg := testConfig()
	// Keep the transcript window large enough for these fixtures.
	cfg.SnapshotRender = SnapshotRenderLive
	cfg.ReconcileMode = string(core.ReconcileRepair)
	// These fixtures exercise the compression/render machinery, not the
	// cache-economics pre-flight gate, so the gate is disabled here.
	cacheAware := DefaultCacheAwareConfig()
	cacheAware.Enabled = false
	cfg.CacheAware = &cacheAware
	if mutate != nil {
		mutate(&cfg)
	}
	store := newRecordingStore()
	obs := &captureObserver{}
	eng, err := New(Deps{Config: cfg, Store: store, Observer: obs})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &lineageHarness{t: t, eng: eng, store: store, obs: obs, key: "lineage-session"}
}

func (h *lineageHarness) prepare(messages []map[string]any) *Prepared {
	h.t.Helper()
	body, err := json.Marshal(map[string]any{
		"model":      "claude-test",
		"max_tokens": 4096,
		"system":     "You are a helpful assistant.",
		"messages":   messages,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, h.key)
	h.seq++
	prepared, err := h.eng.Prepare(context.Background(), PrepareInput{
		Protocol:   core.ProtocolAnthropic,
		APIKeyHash: session.HashAPIKey("sk-test"),
		OrgID:      "org-1",
		RequestID:  fmt.Sprintf("req-%d", h.seq),
		Body:       body,
		Headers:    headers,
	})
	if err != nil {
		h.t.Fatalf("Prepare: %v", err)
	}
	if prepared == nil {
		h.t.Fatal("Prepare returned nil")
	}
	return prepared
}

// compress folds the span between the two messages containing markers and
// settles with the given upstream input tokens.
func (h *lineageHarness) compress(p *Prepared, startMarker, endMarker, summary string, inputTokens int64) *ToolTurn {
	h.t.Helper()
	startRef, endRef := "", ""
	for _, message := range p.WorkingMessages {
		switch {
		case strings.Contains(message.Text, startMarker):
			startRef = message.Ref
		case strings.Contains(message.Text, endMarker):
			endRef = message.Ref
		}
	}
	if startRef == "" || endRef == "" {
		h.t.Fatalf("refs not found for %q..%q", startMarker, endMarker)
	}
	args := fmt.Sprintf(`{"ranges":[{"startRef":%q,"endRef":%q,"summary":%q,"topic":"setup"}]}`, startRef, endRef, summary)
	response := map[string]any{
		"id":   "msg_tool",
		"type": "message",
		"role": "assistant",
		"content": []any{map[string]any{
			"type":  "tool_use",
			"id":    "toolu_1",
			"name":  "compress",
			"input": json.RawMessage(args),
		}},
		"usage": map[string]any{"input_tokens": inputTokens, "output_tokens": 100},
	}
	raw, err := json.Marshal(response)
	if err != nil {
		h.t.Fatal(err)
	}
	turn, err := h.eng.HandleUpstreamResponse(context.Background(), p, raw)
	if err != nil {
		h.t.Fatalf("HandleUpstreamResponse: %v", err)
	}
	if _, err := h.eng.Settle(context.Background(), p, Usage{Input: inputTokens, Output: 100}); err != nil {
		h.t.Fatalf("Settle: %v", err)
	}
	return turn
}

// renderedMessages decodes the outbound body's messages array.
func renderedMessages(t *testing.T, p *Prepared) []map[string]any {
	t.Helper()
	var fields struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(p.Body, &fields); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	return fields.Messages
}

// messageText flattens a rendered wire message's content into plain text.
func messageText(message map[string]any) string {
	switch content := message["content"].(type) {
	case string:
		return content
	case []any:
		var parts []string
		for _, entry := range content {
			block, ok := entry.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := block["text"].(string); ok {
				parts = append(parts, text)
			}
			if typ, _ := block["type"].(string); typ == "tool_use" || typ == "tool_result" {
				parts = append(parts, typ)
			}
		}
		return strings.Join(parts, "\n")
	default:
		return ""
	}
}

func hasSummary(messages []map[string]any) bool {
	for _, message := range messages {
		if strings.Contains(messageText(message), core.SummaryHeader) {
			return true
		}
	}
	return false
}

func containsText(messages []map[string]any, needle string) bool {
	for _, message := range messages {
		if strings.Contains(messageText(message), needle) {
			return true
		}
	}
	return false
}

// longAnthropicMessages builds a user/assistant transcript with distinct
// marker text per message.
func longAnthropicMessages(n int) []map[string]any {
	messages := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, map[string]any{
			"role":    role,
			"content": fmt.Sprintf("msg-%02d %s", i+1, strings.Repeat("context detail ", 12)),
		})
	}
	return messages
}

// TestStatelessResendKeepsCompressedPrefix is the core acceptance case: after a
// compression turn, the NEXT request (a stateless client resending the full
// original transcript) must still carry the compressed prefix, not the original
// history.
func TestStatelessResendKeepsCompressedPrefix(t *testing.T) {
	h := newLineageHarness(t, nil)
	messages := longAnthropicMessages(24)

	first := h.prepare(messages)
	if len(first.State.Blocks) != 0 {
		t.Fatalf("unexpected initial blocks: %+v", first.State.Blocks)
	}
	uncompressedTokens := first.ContextTokens
	turn := h.compress(first, "msg-03", "msg-15", "Early setup decisions are settled.", 4023)
	if turn.Done || first.Rounds != 1 || len(first.State.Blocks) != 1 {
		t.Fatalf("compression did not apply: turn=%+v blocks=%d", turn, len(first.State.Blocks))
	}
	if !strings.Contains(string(turn.FollowupBody), core.SummaryHeader) {
		t.Fatal("compressed follow-up lacks the summary")
	}
	blockID := first.State.Blocks[0].BlockID
	if first.State.Transcript == nil || first.State.Transcript.Rows == 0 {
		t.Fatal("transcript snapshot was not recorded")
	}

	// Turn 2: the stateless client resends the ORIGINAL transcript (none of the
	// relay's compressed follow-up) plus one new user message.
	secondMessages := append(append([]map[string]any{}, messages...), map[string]any{
		"role": "user", "content": "follow-up question after compression",
	})
	second := h.prepare(secondMessages)
	t.Logf("stateless resend: uncompressed view=%d tok, compressed prefix+tail=%d tok, client input (billable)=%d tok",
		uncompressedTokens, second.ContextTokens, second.BillableInputTokens)

	if len(second.State.Blocks) != 1 || second.State.Blocks[0].BlockID != blockID {
		t.Fatalf("block was duplicated or lost: %+v", second.State.Blocks)
	}
	if second.State.Stats.CompressionCount != 1 {
		t.Fatalf("compression count = %d, want 1 (no duplicate compression)", second.State.Stats.CompressionCount)
	}
	rendered := renderedMessages(t, second)
	if !hasSummary(rendered) {
		t.Fatalf("compressed summary missing from the next turn: %v", rendered)
	}
	if containsText(rendered, "msg-04") {
		t.Fatalf("covered message re-entered the wire unfolded: %v", rendered)
	}
	if !containsText(rendered, "follow-up question after compression") {
		t.Fatalf("new tail message missing: %v", rendered)
	}
	// The rendered view must be compressed + tail, never the original history:
	// one small tail message was appended to a transcript whose covered span is
	// now a summary, so the rendered view must be clearly smaller than both the
	// client's billable input and the pre-compression view.
	if second.ContextTokens >= second.BillableInputTokens {
		t.Fatalf("rendered context %d is not smaller than the client input %d", second.ContextTokens, second.BillableInputTokens)
	}
	if second.ContextTokens >= uncompressedTokens {
		t.Fatalf("rendered context %d is not smaller than the pre-compression view %d", second.ContextTokens, uncompressedTokens)
	}
	if second.ContextTokens > second.BillableInputTokens*3/4 {
		t.Fatalf("rendered context %d is not compressed+tail (client input %d)", second.ContextTokens, second.BillableInputTokens)
	}
}

// TestSnapshotPrefixIsByteStable pins the render contract: the same state and
// the same client input must produce a byte-identical prefix across turns.
func TestSnapshotPrefixIsByteStable(t *testing.T) {
	h := newLineageHarness(t, nil)
	messages := longAnthropicMessages(16)
	first := h.prepare(messages)
	h.compress(first, "msg-03", "msg-09", "Stable prefix summary.", 4023)

	secondMessages := append(append([]map[string]any{}, messages...), map[string]any{
		"role": "user", "content": "same tail question",
	})
	second := h.prepare(secondMessages)
	secondBody := string(second.Body)
	secondState := second.State

	// Replay the exact same request: the outbound body must be identical.
	third := h.prepare(secondMessages)
	if string(third.Body) != secondBody {
		t.Fatalf("same state + same input produced a different body\nsecond=%s\nthird=%s", secondBody, third.Body)
	}
	if third.State.Transcript == nil || secondState.Transcript == nil ||
		third.State.Transcript.Digest != secondState.Transcript.Digest {
		t.Fatalf("transcript digest drifted: %v vs %v", secondState.Transcript, third.State.Transcript)
	}
	if third.State.Stats.CompressionCount != 1 {
		t.Fatalf("compression count = %d", third.State.Stats.CompressionCount)
	}
}

// TestChurnedResendReanchorsCoverage covers a stateless client that
// re-serializes the covered prefix (formatting churn) before resending it: the
// fold must re-anchor onto the new ids instead of re-expanding.
func TestChurnedResendReanchorsCoverage(t *testing.T) {
	h := newLineageHarness(t, nil)
	messages := longAnthropicMessages(16)
	first := h.prepare(messages)
	h.compress(first, "msg-03", "msg-07", "Churn-resistant summary.", 4023)
	originalIDs := append([]string(nil), first.State.Blocks[0].EffectiveMessageIDs...)

	// Re-serialize the first twelve messages: extra spaces and trailing blanks
	// change every content hash.
	churned := make([]map[string]any, 0, len(messages)+1)
	for i, message := range messages {
		text := message["content"].(string)
		if i < 12 {
			text = strings.ReplaceAll(text, " ", "  ") + "   "
		}
		churned = append(churned, map[string]any{"role": message["role"], "content": text})
	}
	churned = append(churned, map[string]any{"role": "user", "content": "question after a churned resend"})

	second := h.prepare(churned)
	if len(second.State.Blocks) != 1 {
		t.Fatalf("blocks = %d, want 1", len(second.State.Blocks))
	}
	block := second.State.Blocks[0]
	if !block.Active {
		t.Fatal("block was deactivated by the churn instead of re-anchored")
	}
	if sameStrings(block.EffectiveMessageIDs, originalIDs) {
		t.Fatal("coverage ids were not re-anchored onto the churned bytes")
	}
	coverage := second.State.Lineage.Coverage[block.BlockID]
	if coverage.Present+coverage.Reanchored != coverage.Total || coverage.Total == 0 {
		t.Fatalf("coverage evidence = %+v", coverage)
	}
	if second.State.Lineage.LastReconcile == nil || second.State.Lineage.LastReconcile.Claims == 0 {
		t.Fatalf("reconcile summary = %+v", second.State.Lineage.LastReconcile)
	}
	rendered := renderedMessages(t, second)
	if !hasSummary(rendered) {
		t.Fatal("summary lost after a churned resend")
	}
	if second.ContextTokens >= second.BillableInputTokens {
		t.Fatalf("context %d >= client input %d", second.ContextTokens, second.BillableInputTokens)
	}
	if second.State.Stats.CompressionCount != 1 {
		t.Fatalf("compression count = %d", second.State.Stats.CompressionCount)
	}

	// The very same churned resend twice must render the same bytes: the
	// re-keyed transcript is now the canonical copy.
	third := h.prepare(churned)
	if string(third.Body) != string(second.Body) {
		t.Fatalf("churned prefix is not byte-stable across turns\nsecond=%s\nthird=%s", second.Body, third.Body)
	}
	if len(third.State.Blocks) != 1 || third.State.Blocks[0].BlockID != block.BlockID {
		t.Fatalf("block duplicated after the stable resend: %+v", third.State.Blocks)
	}
}

// TestCrossBuildIDChurnAdopted covers a client/host that re-mints EVERY id while
// resending identical content: reconciliation explains the ratio collapse, so no
// destructive compaction boundary is marked.
func TestCrossBuildIDChurnAdopted(t *testing.T) {
	h := newLineageHarness(t, nil)
	messages := make([]map[string]any, 0, 30)
	for i := 0; i < 30; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, map[string]any{
			"role":    role,
			"content": fmt.Sprintf("turn-%02d %s", i+1, strings.Repeat("detail ", 14)),
		})
	}
	first := h.prepare(messages)
	h.compress(first, "turn-03", "turn-09", "Churn adoption summary.", 4023)

	// Re-mint the ids of the folded region (a host-side identity rebuild); the
	// surviving tail keeps its ids, which is what lets the ratio detector see a
	// collapse instead of no overlap at all.
	reminted := make([]map[string]any, 0, len(messages)+2)
	for i, message := range messages {
		entry := map[string]any{"role": message["role"], "content": message["content"]}
		if i < 27 {
			entry["id"] = fmt.Sprintf("rebuild-%04d", i)
		}
		reminted = append(reminted, entry)
	}
	reminted = append(reminted, map[string]any{"role": "user", "content": "after the rebuild"})
	second := h.prepare(reminted)

	if second.State.Lineage.LastRewrite == nil || !second.State.Lineage.LastRewrite.ChurnExplained {
		t.Fatalf("rewrite verdict = %+v, want churn explained", second.State.Lineage.LastRewrite)
	}
	if second.State.Compaction != nil {
		t.Fatalf("a compaction boundary was marked for sanctioned id churn: %+v", second.State.Compaction)
	}
	if len(second.State.Blocks) != 1 || !second.State.Blocks[0].Active {
		t.Fatalf("blocks = %+v", second.State.Blocks)
	}
	if !hasSummary(renderedMessages(t, second)) {
		t.Fatal("summary lost after id churn")
	}
}

// TestSilentHistoryRewriteMarksBoundary covers a client that replaces most of
// the history with no framing: the rewrite is detected and the post-turn archive
// prunes the dead ref lineage.
func TestSilentHistoryRewriteMarksBoundary(t *testing.T) {
	h := newLineageHarness(t, nil)
	messages := make([]map[string]any, 0, 30)
	for i := 0; i < 30; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		messages = append(messages, map[string]any{
			"role":    role,
			"content": fmt.Sprintf("original-%02d %s", i+1, strings.Repeat("detail ", 14)),
		})
	}
	first := h.prepare(messages)
	h.compress(first, "original-03", "original-11", "Rewrite summary.", 4023)
	knownBefore := len(first.State.Refs.ByRaw)

	// A client rewrite of the whole conversation on the same session id: the
	// content is new (so reconciliation can neither claim nor explain it), but the
	// final exchange survives — clients keep a tail through a compaction, and the
	// ratio detector needs at least one shared id to see the collapse.
	replaced := make([]map[string]any, 0, 26)
	for i := 0; i < 25; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		replaced = append(replaced, map[string]any{
			"role":    role,
			"content": fmt.Sprintf("replacement-%02d %s", i+1, strings.Repeat("unrelated ", 14)),
		})
	}
	replaced = append(replaced, messages[len(messages)-1])
	second := h.prepare(replaced)
	if second.State.Lineage.LastRewrite == nil || !second.State.Lineage.LastRewrite.Detected {
		t.Fatalf("rewrite verdict = %+v, want detected", second.State.Lineage.LastRewrite)
	}
	if second.State.Compaction == nil || second.State.Compaction.Pending || second.State.Compaction.ArchivedAt == 0 {
		t.Fatalf("compaction boundary was not archived: %+v", second.State.Compaction)
	}
	if second.State.Compaction.ArchivedBlocks == nil {
		t.Fatal("archived block list missing")
	}
	// The dead ref lineage is pruned to the live ids and the high-water mark is
	// pinned, so freed numbers are never re-issued.
	if len(second.State.Refs.ByRaw) >= knownBefore {
		t.Fatalf("ref map was not pruned: %d >= %d", len(second.State.Refs.ByRaw), knownBefore)
	}
	if _, pinned := second.State.Refs.ByRaw[core.RefFloorRawID]; !pinned {
		t.Fatal("ref floor was not pinned")
	}
	for _, entry := range second.State.PreCompactionArchive {
		if entry.Reason == "" {
			t.Fatal("archive entry has no reason")
		}
	}
}

// TestNativeCompactionRebase covers a landed client-native compaction: the
// checkpoint framing plus decimated coverage rebases the state instead of
// leaving unanchored folds behind.
func TestNativeCompactionRebase(t *testing.T) {
	h := newLineageHarness(t, nil)
	messages := longAnthropicMessages(24)
	first := h.prepare(messages)
	h.compress(first, "msg-03", "msg-14", "Pre-compaction summary.", 4023)
	blockCount := len(first.State.Blocks)
	if blockCount == 0 {
		t.Fatal("no block to be replaced")
	}

	compacted := []map[string]any{
		{"role": "user", "content": "<compacted-summary> This is an automatically generated checkpoint condensing an earlier span of the conversation: msg-01 .. msg-09 were about setup.</compacted-summary>"},
		{"role": "assistant", "content": "Acknowledged."},
		{"role": "user", "content": "continue after the checkpoint"},
	}
	second := h.prepare(compacted)

	if second.State.NativeCompaction == nil || second.State.NativeCompaction.RebasedAt == 0 {
		t.Fatalf("native compaction boundary = %+v", second.State.NativeCompaction)
	}
	if second.State.Lineage.LastReconcile == nil || second.State.Lineage.LastReconcile.Kind != string(core.ReconcileKindNativeCompaction) {
		t.Fatalf("reconcile kind = %+v", second.State.Lineage.LastReconcile)
	}
	for _, block := range second.State.Blocks {
		t.Fatalf("pre-compaction block survived the rebase: %+v", block)
	}
	if _, pinned := second.State.Refs.ByRaw[core.RefFloorRawID]; !pinned {
		t.Fatal("ref floor was not pinned across the rebase")
	}
	if second.State.Usage == nil || second.State.Usage.InputTokens != 0 {
		t.Fatalf("usage meter survived the rebase: %+v", second.State.Usage)
	}
	if second.State.Transcript == nil || second.State.Transcript.Rows != 3 {
		t.Fatalf("transcript was not rebuilt from the compacted history: %+v", second.State.Transcript)
	}
	if !containsText(renderedMessages(t, second), "continue after the checkpoint") {
		t.Fatal("compacted tail lost")
	}
}

// TestSnapshotRenderDegradesWithoutTranscript pins the fail-open behavior: with
// nothing to render from, the client's own messages are forwarded.
func TestSnapshotRenderDegradesWithoutTranscript(t *testing.T) {
	h := newLineageHarness(t, nil)
	messages := longAnthropicMessages(12)
	prepared := h.prepare(messages)
	if prepared.State.Transcript == nil || prepared.State.Transcript.Rows != len(messages) {
		t.Fatalf("transcript = %+v", prepared.State.Transcript)
	}
	view := core.BuildSnapshotView(prepared.SourceMessages, core.State{})
	if view.Rendered {
		t.Fatalf("empty state rendered a view: %+v", view)
	}
	if view.Reason != "no-active-blocks" {
		t.Fatalf("degrade reason = %q", view.Reason)
	}
	// A transcript that cannot chain (unrelated history) degrades too.
	state := core.State{
		Blocks: []core.Block{{BlockID: "b1", Tier: 1, Summary: "s", Active: true, EffectiveMessageIDs: []string{"nope"}}},
		Transcript: &core.Transcript{Messages: []core.Message{
			{RawID: "row-1", Role: "user", ContentType: "text", Text: "one"},
			{RawID: "row-2", Role: "assistant", ContentType: "text", Text: "two"},
		}},
	}
	view = core.BuildSnapshotView(prepared.SourceMessages, state)
	if view.Rendered || view.Reason != "block-unanchored" {
		t.Fatalf("view = %+v, want block-unanchored", view)
	}
}

// TestMidHistoryEditDegradesAndHeals covers the safety valve: a client that
// changes the CONTENT of an already-recorded message must reach the model (never
// silently dropped), so the render degrades to the client view for that turn and
// the transcript adopts the new bytes so the next turn renders stably again.
func TestMidHistoryEditDegradesAndHeals(t *testing.T) {
	h := newLineageHarness(t, nil)
	messages := longAnthropicMessages(20)
	first := h.prepare(messages)
	h.compress(first, "msg-03", "msg-09", "Edit-safety summary.", 4023)

	edited := append([]map[string]any{}, messages...)
	edited[12] = map[string]any{"role": "user", "content": "msg-13 EDITED: the requirement changed"}
	edited = append(edited, map[string]any{"role": "user", "content": "question after the edit"})
	second := h.prepare(edited)

	event, ok := h.obs.last("snapshot_degrade")
	if !ok || event.SnapshotReason != "lost-tail" {
		t.Fatalf("degrade event = %+v ok=%v", event, ok)
	}
	rendered := renderedMessages(t, second)
	if !containsText(rendered, "EDITED: the requirement changed") {
		t.Fatal("the client's edit was dropped from the outbound view")
	}
	if !hasSummary(rendered) {
		t.Fatal("the compressed summary was lost on the degraded turn")
	}
	// The transcript healed, so the next turn renders from it again.
	third := h.prepare(edited)
	thirdRendered := renderedMessages(t, third)
	if !containsText(thirdRendered, "EDITED: the requirement changed") {
		t.Fatal("the healed transcript lost the edit")
	}
	if _, ok := h.obs.last("snapshot_render"); !ok {
		t.Fatal("snapshot render did not resume after the edit was adopted")
	}
	if len(third.State.Blocks) != 1 || !third.State.Blocks[0].Active {
		t.Fatalf("blocks = %+v", third.State.Blocks)
	}
}

// TestShadowModeDoesNotPersistLineage pins that shadow mode never mutates the
// session (reconciliation, snapshot render and transcript append are skipped).
func TestShadowModeDoesNotPersistLineage(t *testing.T) {
	h := newLineageHarness(t, func(cfg *ContextCompressionConfig) { cfg.Shadow = true })
	messages := longAnthropicMessages(8)
	prepared := h.prepare(messages)
	if !prepared.Shadow {
		t.Fatal("expected shadow preparation")
	}
	state, found, err := h.store.Load(context.Background(), prepared.SessionKey)
	if err != nil {
		t.Fatal(err)
	}
	if found && state.Transcript != nil {
		t.Fatal("shadow mode persisted a transcript")
	}
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}
