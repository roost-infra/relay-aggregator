package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/JingxuanC/relay-aggregator/internal/context/core"
	"github.com/JingxuanC/relay-aggregator/internal/context/wire"
)

// foldReusePrefixConfig is the roost-compress.local shape: a small summary
// budget (so the compress call fits a normal client max_tokens), model-decided
// nudges enabled and cache economics out of the way (the economics gate has its
// own tests).
func foldReusePrefixConfig() ContextCompressionConfig {
	cfg := testConfig()
	cfg.ContextWindow = 100_000
	cfg.GrowthEffectiveFloor = 0.5
	cfg.FillFloorPct = 0.45
	// The new first-sight rule re-arms after every successful fold once the
	// ready mass clears the growth step. The synthetic transcript keeps a few
	// hundred tokens ready, so a post-fold cooldown is what makes the next
	// turn a pure reuse turn here (production relies on the 50000-token step
	// draining the backlog).
	cfg.CooldownTurns = 2
	cfg.MaxSummaryTokens = 400
	cacheAware := DefaultCacheAwareConfig()
	cacheAware.Enabled = false
	cfg.CacheAware = &cacheAware
	decision := DefaultNudgeDecisionConfig()
	decision.Enabled = true
	decision.MaxTokens = 2048
	cfg.NudgeDecision = &decision
	return cfg
}

// foldReuseClientBody is a stateless Anthropic request: the client resends its
// whole history every turn, with no client-managed cache_control (so the relay
// owns the breakpoints) and a max_tokens large enough to carry a summary.
func foldReuseClientBody(t *testing.T, system any, messages []any) []byte {
	t.Helper()
	payload := map[string]any{
		"model":      "claude-test",
		"max_tokens": 4096,
		"messages":   messages,
	}
	if system != nil {
		payload["system"] = system
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	return raw
}

// driveFoldTurn runs the two-phase decision, the directive, and the compress
// tool call, returning the fold-materializing request body (the round the next
// client turn must be able to cache-match).
func driveFoldTurn(t *testing.T, eng *Engine, prepared *Prepared, startRef, endRef string) []byte {
	t.Helper()
	ctx := context.Background()
	if prepared.DecisionPrompt != "" {
		ok, err := eng.ApplyDirective(prepared, core.Decision{Compress: true, Range: startRef + "-" + endRef, Topic: "setup"})
		if err != nil || !ok {
			t.Fatalf("ApplyDirective = %v, %v", ok, err)
		}
	}
	turn, err := eng.HandleUpstreamResponse(ctx, prepared, anthropicToolResponse(t, startRef, endRef, "Summary of the early setup decisions.", 60_000))
	if err != nil {
		t.Fatalf("HandleUpstreamResponse: %v", err)
	}
	if turn.Done || len(turn.FollowupBody) == 0 || !prepared.Applied {
		t.Fatalf("fold did not materialize: turn=%+v applied=%v", turn, prepared.Applied)
	}
	return turn.FollowupBody
}

// foldRefs returns the refs of the two messages bounding a fold.
func foldRefs(t *testing.T, prepared *Prepared, startText, endText string) (string, string) {
	t.Helper()
	var startRef, endRef string
	for _, message := range prepared.WorkingMessages {
		if startText != "" && strings.Contains(message.Text, startText) && startRef == "" {
			startRef = message.Ref
		}
		if endText != "" && strings.Contains(message.Text, endText) && endRef == "" {
			endRef = message.Ref
		}
	}
	if startRef == "" || endRef == "" {
		t.Fatalf("fold refs not found: %q..%q", startRef, endRef)
	}
	return startRef, endRef
}

// TestFoldRoundPrefixMatchesReuseTurn is the cache-prefix acceptance test:
//
//	the body that MATERIALIZES a fold and the body the next stateless reuse turn
//	sends must share a byte-identical stable prefix (system + client tools +
//	every message before the fold anchor) and stamp the same cache_control
//	breakpoints on the same messages, so the provider can read the fold round's
//	cache on the reuse turn instead of re-billing the whole prompt.
//
// Before the fix the fold round stamped Prepare's PRE-fold mark plan (a single
// mark on the trailing client message) while the reuse turn recomputed marks on
// the post-fold view; on a client whose trailing message changes (or whose
// transcript-rendered prefix differs at all) the two plans disagreed, no
// breakpoint sat before the divergence, and cache_read was 0.
func TestFoldRoundPrefixMatchesReuseTurn(t *testing.T) {
	cfg := foldReusePrefixConfig()
	observer := &recordingObserver{}
	store := newRecordingStore()
	eng, err := New(Deps{Config: cfg, Store: store, Observer: observer})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := context.Background()
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "fold-prefix-stability")

	// Turn 1: a stateless full history with no prior usage.
	messages := anthropicTestMessages(12)
	turn1, err := prepareAnthropic(t, eng, foldReuseClientBody(t, anthropicSystemHead, messages), headers, "req-1")
	if err != nil || turn1 == nil {
		t.Fatalf("turn 1 Prepare = %+v, %v", turn1, err)
	}
	if _, err := eng.Settle(ctx, turn1, Usage{Input: 60_000, Output: 120, CacheRead: 1_000}); err != nil {
		t.Fatalf("settle turn 1: %v", err)
	}

	// Turn 2: growth arms the nudge; the model folds turn-03..turn-06.
	messages2 := anthropicTestMessages(14)
	turn2, err := prepareAnthropic(t, eng, foldReuseClientBody(t, anthropicSystemHead, messages2), headers, "req-2")
	if err != nil || turn2 == nil {
		t.Fatalf("turn 2 Prepare = %+v, %v", turn2, err)
	}
	if turn2.DecisionPrompt == "" {
		t.Fatalf("nudge decision not armed: trigger=%s", turn2.Trigger.Reason)
	}
	startRef, endRef := foldRefs(t, turn2, "turn-03", "turn-06")
	foldBody := driveFoldTurn(t, eng, turn2, startRef, endRef)

	// Turn 3: stateless resend of the whole history + the reply the client
	// observed + a fresh user turn.
	messages3 := append(append([]any{}, messages2...),
		map[string]any{"role": "assistant", "content": "reply"},
		map[string]any{"role": "user", "content": "continue"},
	)
	turn3, err := prepareAnthropic(t, eng, foldReuseClientBody(t, anthropicSystemHead, messages3), headers, "req-3")
	if err != nil || turn3 == nil {
		t.Fatalf("turn 3 Prepare = %+v, %v", turn3, err)
	}
	if !turn3.ReusedFold {
		t.Fatalf("turn 3 did not reuse the fold: trigger=%s", turn3.Trigger.Reason)
	}
	if len(turn3.InjectedTools) != 0 {
		t.Fatalf("reuse turn advertised compression tools: %v", turn3.InjectedTools)
	}

	foldDiag, err := prefixDiagFor(core.ProtocolAnthropic, foldBody)
	if err != nil {
		t.Fatalf("fold prefix diag: %v", err)
	}
	reuseDiag, err := prefixDiagFor(core.ProtocolAnthropic, turn3.Body)
	if err != nil {
		t.Fatalf("reuse prefix diag: %v", err)
	}
	diff := wire.ComparePrefixes(foldDiag, reuseDiag)
	t.Logf("fold stable=%d total=%d marks=%v hash=%s", foldDiag.StableMessages, foldDiag.TotalMessages, foldDiag.CacheMarkPositions, foldDiag.StablePrefixHash)
	t.Logf("reuse stable=%d total=%d marks=%v hash=%s", reuseDiag.StableMessages, reuseDiag.TotalMessages, reuseDiag.CacheMarkPositions, reuseDiag.StablePrefixHash)
	t.Logf("diff system=%v tools=%v first=%d role=%s bytes=%d/%d stableEqual=%v",
		diff.SystemDiff, diff.ToolsDiff, diff.FirstDiffIndex, diff.FirstDiffRole, diff.FirstDiffBytes, diff.SecondDiffBytes, diff.StablePrefixEqual)

	// 1. Same system head and (empty) client tool table.
	if diff.SystemDiff || diff.ToolsDiff {
		t.Fatalf("stable head drifted: systemDiff=%v toolsDiff=%v", diff.SystemDiff, diff.ToolsDiff)
	}
	// 2. The stable prefix (everything before the fold anchor) is byte-identical.
	if !diff.StablePrefixEqual {
		t.Fatalf("stable prefix hashes differ: fold=%s reuse=%s", foldDiag.StablePrefixHash, reuseDiag.StablePrefixHash)
	}
	if diff.FirstDiffIndex < 0 {
		t.Fatalf("bodies are fully identical; expected the ephemeral tail to diverge")
	}
	if diff.FirstDiffIndex < foldDiag.StableMessages {
		t.Fatalf("first divergence at message %d (%s, %d/%d bytes) is INSIDE the stable prefix (%d messages)",
			diff.FirstDiffIndex, diff.FirstDiffRole, diff.FirstDiffBytes, diff.SecondDiffBytes, foldDiag.StableMessages)
	}
	// 3. The fold round's stable messages are a byte-prefix of the reuse body.
	if diff.SharedMessages < foldDiag.StableMessages {
		t.Fatalf("shared messages = %d, want at least the fold stable prefix %d", diff.SharedMessages, foldDiag.StableMessages)
	}
	// 4. Identical cache_control breakpoints on identical messages. If these
	//    differ, the marked messages' bytes differ (a mark changes the rendered
	//    shape) and the provider cannot match the fold round's cache entry.
	if !reflect.DeepEqual(foldDiag.CacheMarkPositions, reuseDiag.CacheMarkPositions) {
		t.Fatalf("cache mark positions differ: fold=%v reuse=%v", foldDiag.CacheMarkPositions, reuseDiag.CacheMarkPositions)
	}
	if len(foldDiag.CacheMarkPositions) == 0 {
		t.Fatalf("fold round stamped no message breakpoints")
	}
	// 5. Mock provider cache: the reuse request reads at least 90% of its
	//    prompt from the fold round's breakpoints.
	ratio := mockCacheReadRatio(t, core.ProtocolAnthropic, foldBody, turn3.Body)
	t.Logf("mock cache read ratio = %.3f", ratio)
	if ratio < 0.9 {
		t.Fatalf("mock cache read ratio = %.3f, want >= 0.9", ratio)
	}

	// The persisted ledger is the post-fold plan the reuse turn kept, so a
	// following stateless turn starts from the same breakpoints.
	state, found, err := store.Load(ctx, turn3.SessionKey)
	if err != nil || !found {
		t.Fatalf("load state: found=%v err=%v", found, err)
	}
	if len(state.CacheMarks) != len(reuseDiag.CacheMarkPositions) {
		t.Fatalf("persisted ledger %v does not match rendered marks %v", state.CacheMarks, reuseDiag.CacheMarkPositions)
	}
	// The fold seam is consumed by exactly one comparison and then cleared.
	seamEvent, ok := observer.find("prefix_seam_match")
	if !ok {
		t.Fatalf("no fold-seam comparison event: %+v", observer.events)
	}
	if !seamEvent.FoldSeamCompared || !seamEvent.FoldSeamStable {
		t.Fatalf("fold seam event = %+v", seamEvent)
	}
	if seamEvent.FoldSeamFirstDiff != diff.FirstDiffIndex || seamEvent.FoldSeamRole != diff.FirstDiffRole {
		t.Fatalf("fold seam first diff = %d/%q, want %d/%q", seamEvent.FoldSeamFirstDiff, seamEvent.FoldSeamRole, diff.FirstDiffIndex, diff.FirstDiffRole)
	}
	if seamEvent.FoldSeamFoldMarks != seamEvent.FoldSeamReuseMarks {
		t.Fatalf("fold seam marks differ: fold=%s reuse=%s", seamEvent.FoldSeamFoldMarks, seamEvent.FoldSeamReuseMarks)
	}
	if state.FoldSeam != nil {
		t.Fatalf("fold seam not cleared after comparison: %+v", state.FoldSeam)
	}
}

// mockCacheReadRatio simulates the provider's prefix cache:
//
//   - every cache_control breakpoint of the previously sent body defines one
//     cache entry keyed by the exact bytes of system + tools + messages up to
//     that breakpoint;
//   - a new request reads the LONGEST previously written entry whose bytes are
//     a prefix of its own prompt;
//   - the ratio is cached bytes / the request's own prompt bytes.
//
// This is the mechanical version of Anthropic's "reuse the longest cached
// prefix" rule; content never leaves the test.
func mockCacheReadRatio(t *testing.T, protocol core.Protocol, previous, current []byte) float64 {
	t.Helper()
	entries := cacheEntriesFor(t, protocol, previous)
	best := 0
	for _, entry := range entries {
		if entry.bytes > best && prefixMatches(t, protocol, entry.prefix, current) {
			best = entry.bytes
		}
	}
	total := promptBytes(t, protocol, current)
	if total == 0 {
		return 0
	}
	return float64(best) / float64(total)
}

type mockCacheEntry struct {
	prefix string
	bytes  int
}

func cacheEntriesFor(t *testing.T, protocol core.Protocol, body []byte) []mockCacheEntry {
	t.Helper()
	diag, err := prefixDiagFor(protocol, body)
	if err != nil {
		t.Fatalf("prefix diag: %v", err)
	}
	var entries []mockCacheEntry
	if diag.SystemCached {
		key, size := prefixKey(t, protocol, body, 0)
		entries = append(entries, mockCacheEntry{prefix: key, bytes: size})
	}
	for _, position := range diag.CacheMarkPositions {
		key, size := prefixKey(t, protocol, body, position+1)
		entries = append(entries, mockCacheEntry{prefix: key, bytes: size})
	}
	return entries
}

func prefixMatches(t *testing.T, protocol core.Protocol, prefix string, body []byte) bool {
	t.Helper()
	diag, err := prefixDiagFor(protocol, body)
	if err != nil {
		return false
	}
	candidates := []int{0}
	for _, position := range diag.CacheMarkPositions {
		candidates = append(candidates, position+1)
	}
	candidates = append(candidates, diag.TotalMessages)
	for _, count := range candidates {
		key, _ := prefixKey(t, protocol, body, count)
		if key == prefix {
			return true
		}
	}
	return false
}

// prefixKey hashes system + tools + the first count messages and returns their
// exact serialized size. The byte size is the cache-read accounting proxy.
func prefixKey(t *testing.T, protocol core.Protocol, body []byte, count int) (string, int) {
	t.Helper()
	system, tools, err := wire.RawSystemAndTools(protocol, body)
	if err != nil {
		t.Fatalf("raw system/tools: %v", err)
	}
	messages, err := wire.RawMessageList(protocol, body)
	if err != nil {
		t.Fatalf("raw messages: %v", err)
	}
	if count < 0 {
		count = 0
	}
	if count > len(messages) {
		count = len(messages)
	}
	h := sha256.New()
	writePart(h, "system", system)
	writePart(h, "tools", tools)
	size := len(system) + len(tools)
	for i := 0; i < count; i++ {
		writePart(h, fmt.Sprintf("message-%d", i), messages[i])
		size += len(messages[i])
	}
	return hex.EncodeToString(h.Sum(nil)), size
}

func writePart(h interface{ Write([]byte) (int, error) }, label string, raw json.RawMessage) {
	_, _ = h.Write([]byte(label))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(raw)
	_, _ = h.Write([]byte{0})
}

func promptBytes(t *testing.T, protocol core.Protocol, body []byte) int {
	t.Helper()
	system, tools, err := wire.RawSystemAndTools(protocol, body)
	if err != nil {
		t.Fatalf("raw system/tools: %v", err)
	}
	messages, err := wire.RawMessageList(protocol, body)
	if err != nil {
		t.Fatalf("raw messages: %v", err)
	}
	size := len(system) + len(tools)
	for _, message := range messages {
		size += len(message)
	}
	return size
}

// TestLowOutputBudgetSkipsFold covers the truncated-tool-arguments failure: a
// client max_tokens smaller than the summary budget plus the tool-call framing
// can only produce a truncated compress call (the live "compress_parse
// missing-content keys=[]" signature), so the turn must not arm compression and
// must not send a directive.
func TestLowOutputBudgetSkipsFold(t *testing.T) {
	cfg := testConfig()
	cfg.ContextWindow = 100_000
	cfg.GrowthEffectiveFloor = 0.5
	cfg.FillFloorPct = 0.45
	// Default summary budget (2000) -> required output budget 3024.
	cfg.MaxSummaryTokens = DefaultMaxSummary
	decision := DefaultNudgeDecisionConfig()
	decision.Enabled = true
	cfg.NudgeDecision = &decision
	observer := &recordingObserver{}
	store := newRecordingStore()
	eng, err := New(Deps{Config: cfg, Store: store, Observer: observer})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "low-budget-session")

	messages := anthropicTestMessages(12)
	body := foldReuseClientBody(t, anthropicSystemHead, messages)
	// Shrink the client's output budget below the fold minimum.
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	doc["max_tokens"] = 512
	small, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	// Turn 1 arms nothing (no measurement yet), but still advertises the
	// voluntary surface; the gate must stand down.
	turn1, err := prepareAnthropic(t, eng, small, headers, "req-1")
	if turn1 != nil {
		t.Fatalf("low-budget turn prepared = %+v, want passthrough", turn1)
	}
	if err == nil || !errorContains(err, reasonOutputBudgetTooSmall) {
		t.Fatalf("Prepare err = %v, want %s", err, reasonOutputBudgetTooSmall)
	}
	event, ok := observer.find("fold_skipped_output_budget")
	if !ok {
		t.Fatalf("no fold_skipped_output_budget event: %+v", observer.events)
	}
	if event.ClientMaxTokens != 512 || event.RequiredOutputTokens != DefaultMaxSummary+FoldOutputOverheadTokens {
		t.Fatalf("budget event = max %d required %d", event.ClientMaxTokens, event.RequiredOutputTokens)
	}
}

// TestLowOutputBudgetReuseKeepsFold verifies the other half of the budget
// guard: once a fold exists, a starved turn must still render the persisted
// fold (a pure reuse turn, no compression surface) instead of being forwarded
// uncompressed — otherwise the small-budget turn would re-expand the folded
// span and destroy the provider cache.
func TestLowOutputBudgetReuseKeepsFold(t *testing.T) {
	cfg := foldReusePrefixConfig()
	eng, _ := testEngine(t, cfg)
	ctx := context.Background()
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "low-budget-reuse")

	messages := anthropicTestMessages(12)
	turn1, err := prepareAnthropic(t, eng, foldReuseClientBody(t, anthropicSystemHead, messages), headers, "req-1")
	if err != nil || turn1 == nil {
		t.Fatalf("turn 1 = %+v, %v", turn1, err)
	}
	if _, err := eng.Settle(ctx, turn1, Usage{Input: 60_000, Output: 120, CacheRead: 1_000}); err != nil {
		t.Fatalf("settle: %v", err)
	}
	messages2 := anthropicTestMessages(14)
	turn2, err := prepareAnthropic(t, eng, foldReuseClientBody(t, anthropicSystemHead, messages2), headers, "req-2")
	if err != nil || turn2 == nil {
		t.Fatalf("turn 2 = %+v, %v", turn2, err)
	}
	startRef, endRef := foldRefs(t, turn2, "turn-03", "turn-06")
	if foldBody := driveFoldTurn(t, eng, turn2, startRef, endRef); len(foldBody) == 0 {
		t.Fatal("fold did not materialize")
	}

	// The client now shrinks its output budget. The fold is already persisted,
	// so the turn is a reuse turn; it must not advertise compression tools or a
	// directive (there is nothing to truncate).
	small := foldReuseClientBody(t, anthropicSystemHead, messages2)
	var doc map[string]any
	if err := json.Unmarshal(small, &doc); err != nil {
		t.Fatal(err)
	}
	doc["max_tokens"] = 512
	small, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	turn3, err := prepareAnthropic(t, eng, small, headers, "req-3")
	if err != nil || turn3 == nil {
		t.Fatalf("low-budget reuse Prepare = %+v, %v", turn3, err)
	}
	if !turn3.ReusedFold {
		t.Fatalf("fold not reused: trigger=%s", turn3.Trigger.Reason)
	}
	if len(turn3.InjectedTools) != 0 {
		t.Fatalf("low-budget reuse advertised compression tools: %v", turn3.InjectedTools)
	}
	if turn3.DecisionPrompt != "" {
		t.Fatal("low-budget reuse armed a nudge decision")
	}
	if !strings.Contains(string(turn3.Body), core.SummaryHeader) {
		t.Fatalf("low-budget reuse lost the persisted fold:\n%s", turn3.Body)
	}
}

// TestFoldRoundPrefixSurvivesReplacedTail covers the harder stateless shape:
// the client replaces its LAST message each turn (a harness that rewrites its
// instruction) instead of appending. Prepare's pre-fold plan then carried a
// single breakpoint on that replaced message; the fold round re-used it, the
// reuse turn retired it and marked the new instruction, and the provider had
// no cached prefix to match — cache_read collapsed to 0.
//
// The fix re-seeds the plan on the post-fold stable view, filling the budget,
// so at least one breakpoint sits on a message the next turn still sends.
func TestFoldRoundPrefixSurvivesReplacedTail(t *testing.T) {
	cfg := foldReusePrefixConfig()
	eng, _ := testEngine(t, cfg)
	ctx := context.Background()
	headers := http.Header{}
	headers.Set(DefaultSessionHeader, "fold-prefix-replaced-tail")

	base := anthropicTestMessages(12)
	withInstruction := func(instruction string) []any {
		out := append([]any{}, base...)
		out = append(out, map[string]any{"role": "user", "content": "turn-13 " + instruction})
		return out
	}
	turn1, err := prepareAnthropic(t, eng, foldReuseClientBody(t, anthropicSystemHead, withInstruction("instruction-one")), headers, "req-1")
	if err != nil || turn1 == nil {
		t.Fatalf("turn 1 = %+v, %v", turn1, err)
	}
	if _, err := eng.Settle(ctx, turn1, Usage{Input: 60_000, Output: 120, CacheRead: 1_000}); err != nil {
		t.Fatalf("settle: %v", err)
	}

	// Turn 2 grows by one message and replaces the trailing instruction, so
	// turn 1's mark key retires before the fold — the live ledger is thin.
	grown := append(append([]any{}, base...),
		map[string]any{"role": "assistant", "content": "turn-13 reply"},
		map[string]any{"role": "user", "content": "instruction-two"},
	)
	turn2, err := prepareAnthropic(t, eng, foldReuseClientBody(t, anthropicSystemHead, grown), headers, "req-2")
	if err != nil || turn2 == nil {
		t.Fatalf("turn 2 = %+v, %v", turn2, err)
	}
	if turn2.DecisionPrompt == "" {
		t.Skipf("nudge not armed (trigger=%s); scenario not exercised", turn2.Trigger.Reason)
	}
	startRef, endRef := foldRefs(t, turn2, "turn-03", "turn-06")
	foldBody := driveFoldTurn(t, eng, turn2, startRef, endRef)

	// Turn 3 sends the same length but a DIFFERENT trailing instruction: the
	// fold round's newest breakpoint names a message this request no longer has.
	replaced := append(append([]any{}, base...),
		map[string]any{"role": "assistant", "content": "turn-13 reply"},
		map[string]any{"role": "user", "content": "instruction-three"},
	)
	turn3, err := prepareAnthropic(t, eng, foldReuseClientBody(t, anthropicSystemHead, replaced), headers, "req-3")
	if err != nil || turn3 == nil {
		t.Fatalf("turn 3 = %+v, %v", turn3, err)
	}
	if !turn3.ReusedFold {
		t.Fatalf("turn 3 did not reuse the fold: trigger=%s", turn3.Trigger.Reason)
	}
	foldDiag, err := prefixDiagFor(core.ProtocolAnthropic, foldBody)
	if err != nil {
		t.Fatalf("fold diag: %v", err)
	}
	reuseDiag, err := prefixDiagFor(core.ProtocolAnthropic, turn3.Body)
	if err != nil {
		t.Fatalf("reuse diag: %v", err)
	}
	diff := wire.ComparePrefixes(foldDiag, reuseDiag)
	if diff.SystemDiff || diff.ToolsDiff || !diff.StablePrefixEqual {
		t.Fatalf("stable head drifted: %+v", diff)
	}
	ratio := mockCacheReadRatio(t, core.ProtocolAnthropic, foldBody, turn3.Body)
	t.Logf("fold marks=%v reuse marks=%v ratio=%.3f firstDiff=%d", foldDiag.CacheMarkPositions, reuseDiag.CacheMarkPositions, ratio, diff.FirstDiffIndex)
	if ratio < 0.9 {
		t.Fatalf("mock cache read ratio = %.3f on a replaced-tail reuse, want >= 0.9", ratio)
	}
	// A breakpoint must exist on a message both turns still share.
	shared := 0
	for _, position := range foldDiag.CacheMarkPositions {
		for _, other := range reuseDiag.CacheMarkPositions {
			if position == other && position < len(foldDiag.MessageHashes) && position < len(reuseDiag.MessageHashes) &&
				foldDiag.MessageHashes[position] == reuseDiag.MessageHashes[position] {
				shared++
			}
		}
	}
	if shared == 0 {
		t.Fatalf("no shared cache breakpoint on identical bytes: fold=%v reuse=%v", foldDiag.CacheMarkPositions, reuseDiag.CacheMarkPositions)
	}
}

func errorContains(err error, want string) bool {
	return err != nil && want != "" && strings.Contains(err.Error(), want)
}
