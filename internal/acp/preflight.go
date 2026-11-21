package acp

// This file ports the model-agnostic preflight compression planner from the
// billion-context proxy: src/preflight.ts (v0.1.216 checkout, the proxy source
// layer that sits ABOVE the acp-kernel). It uses the kernel types ported in
// this package (Config, CoreMessage, CompressionCore, CompressionState,
// ViableRanges, CountMessageTokens, DefaultCountTokens, ParseCompressInput)
// and never re-implements a wire codec.
//
// The exported surface mirrors preflight.ts; where Go needs a seam (network
// egress, the proxy's stream.ts apply lane, session persistence) the seam is a
// field on PreflightDeps and is documented there. See doc.go for the slice-level
// notes and known parity gaps.

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

// preflight constants (preflight.ts).
const (
	// MaxPreflightRounds is MAX_PREFLIGHT_ROUNDS.
	MaxPreflightRounds = 16
	// MaxSummaryCallsPerPreflight is MAX_SUMMARY_CALLS_PER_PREFLIGHT.
	MaxSummaryCallsPerPreflight = 16
	// NetShrinkTolerance is NET_SHRINK_TOLERANCE.
	NetShrinkTolerance = 1.05

	chunkFraction                 = 0.6
	minChunkTokens                = 2000
	minSummaryChars               = 50
	summaryJoinGap                = 2
	maxSummaryOutputTokens        = 32768
	maxPreflightSummaryBatch      = 4
	maxTierDistillCalls           = 6
	tierDistillSourceCharBudget   = 60_000
	transientEmptySummaryRetries  = 2
	transientEmptyRetryBudget     = 4
	deterministicEmptyStickyLimit = 3
	futilitySlack                 = 1.2
	fitForwardEstimateOnlyMargin  = 0.85
	emergencyRoundCap             = 512
	digestHeadChars               = 120
	summaryScaffoldingTokens      = 256
	minClampedSummaryOutput       = 64
)

// emergencyFoldCoverage is EMERGENCY_FOLD_COVERAGE (derived, exactly as
// upstream computes it).
const emergencyFoldCoverage = MaxPreflightRounds * 2 * chunkFraction

// BillingAttributionPrefix is BILLING_ATTRIBUTION_PREFIX.
const BillingAttributionPrefix = "x-anthropic-billing-header:"

// PreflightProtocol is the four-wire union preflight supports.
type PreflightProtocol string

const (
	ProtocolAnthropic PreflightProtocol = "anthropic"
	ProtocolOpenAI    PreflightProtocol = "openai"
	ProtocolResponses PreflightProtocol = "responses"
	ProtocolGoogle    PreflightProtocol = "google"
)

// BillingBlock is the `{ type: "text", text }` billing-attribution block
// carried into anthropic summary calls (#2189).
type BillingBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// PreflightSessionStats is the proxy session.stats slice preflight reads and
// mutates.
type PreflightSessionStats struct {
	LastInputTokens          int
	LastInputTokensSource    string // "usage" | "overflow-arm" | "estimate" | ""
	CompressCreditTokens     int
	CalibratedEstimate       *float64
	CalibratedEstimateModel  *string
	CalibratedEstimateOrigin *string
}

// PreflightSession is the proxy session state preflightCompress operates on,
// reduced to the fields this slice reads. State/Metadata/Stats are mutated in
// place exactly like upstream's session object; ContentStore mirrors the
// lazily materialized kernel store (persistence is out of scope).
type PreflightSession struct {
	ID           string
	State        *CompressionState
	Metadata     map[string]any
	Stats        PreflightSessionStats
	LastCompress *LastCompressInfo
	ContentStore *MessageContentStore
	// CcrEnabled / Ccr are the session-effective CCR resolution (the proxy's
	// ccrEnabled/effectiveCcr pair); nil Ccr + enabled=false == no CCR.
	CcrEnabled bool
	Ccr        *CcrConfig
	// RevisionEpoch mirrors the proxy's session revision counter, exposed so a
	// host ApplyRanges seam can cancel a fold the same way stream.ts does. This
	// port never reads it.
	RevisionEpoch int
	// Dirty mirrors markDirty: set on metadata/content-store writes. The host
	// owns persistence.
	Dirty bool
}

func (session *PreflightSession) calibrationStats() CalibrationStats {
	return CalibrationStats{
		CalibratedEstimate:       session.Stats.CalibratedEstimate,
		CalibratedEstimateModel:  session.Stats.CalibratedEstimateModel,
		CalibratedEstimateOrigin: session.Stats.CalibratedEstimateOrigin,
	}
}

func (session *PreflightSession) lastModel() *string {
	if session.Metadata == nil {
		return nil
	}
	model, ok := session.Metadata["lastModel"].(string)
	if !ok {
		return nil
	}
	return &model
}

// PreflightFailureKind mirrors the "upstream" | "exhausted" | "aborted" union.
type PreflightFailureKind string

const (
	PreflightFailureUpstream  PreflightFailureKind = "upstream"
	PreflightFailureExhausted PreflightFailureKind = "exhausted"
	PreflightFailureAborted   PreflightFailureKind = "aborted"
)

// PreflightFailure mirrors the failure record carried on PreflightResult.
// Optional TS fields are pointers so absence stays distinguishable.
type PreflightFailure struct {
	Kind          PreflightFailureKind `json:"kind"`
	Retryable     *bool                `json:"retryable,omitempty"`
	Deterministic *bool                `json:"deterministic,omitempty"`
	Status        *int                 `json:"status,omitempty"`
	Detail        string               `json:"detail"`
}

// PreflightResult mirrors PreflightResult. SavedTokens/PayloadEstimate are
// float64 because the estimate-calibration factor can make them fractional
// upstream (TS `number`).
type PreflightResult struct {
	CompressedRanges      int               `json:"compressedRanges"`
	SavedTokens           float64           `json:"savedTokens"`
	PayloadEstimate       float64           `json:"payloadEstimate"`
	RangesRemaining       int               `json:"rangesRemaining"`
	FitsWindow            bool              `json:"fitsWindow"`
	Failure               *PreflightFailure `json:"failure,omitempty"`
	ExternalDispatch      *ExternalDispatch `json:"externalDispatch,omitempty"`
	HadFoldableCandidates bool              `json:"hadFoldableCandidates"`
}

// ExternalDispatch mirrors the #2662 telemetry pair.
type ExternalDispatch struct {
	Calls    int `json:"calls"`
	Attempts int `json:"attempts"`
}

// ExternalSummaryPlan is the structural ConfiguredSummaryPlan contract
// preflight consumes (summarize + stats).
type ExternalSummaryPlan interface {
	Summarize(ctx context.Context, work []SummaryWork) ExternalSummaryBatchResult
	Stats() SummaryPlanStats
}

// SummaryOutcome is the TS union
// `{summary, external?} | {unusable, transient?, deterministic?}`. Unusable ==
// "" means success.
type SummaryOutcome struct {
	Summary       string
	External      bool
	Unusable      string
	Transient     bool
	Deterministic bool
}

// OK reports whether the outcome carries a usable summary.
func (outcome SummaryOutcome) OK() bool { return outcome.Unusable == "" }

// PreflightReason is the display-only compressReason union.
type PreflightReason string

const (
	PreflightReasonGrowth   PreflightReason = "growth"
	PreflightReasonOverflow PreflightReason = "overflow"
)

// RewriteCtx mirrors stream.ts RewriteCtx for the preflight fold lane.
type RewriteCtx struct {
	Core             CompressionCore
	Config           Config
	Messages         []CoreMessage
	CompressMessages []CoreMessage
	Session          *PreflightSession
	LastNudge        *NudgeDecision
	Log              func(message string)
}

// ProxyToolResult mirrors the stream.ts ProxyToolResult slice preflight reads.
type ProxyToolResult struct {
	Outcome       string // "applied" | "refused" | "partial"
	Text          string
	BlocksCreated int
}

// ApplyRangesOptions mirrors `opts` for applyRanges.
type ApplyRangesOptions struct {
	LoopTracking bool
}

// ApplyRangesFunc applies one parsed fold to the session. preflight.ts imports
// stream.ts applyRanges directly; this port makes the lane a seam because
// stream.ts (receipts, loop breakers, cache ledger, persistence, subagent
// mirroring) is outside this slice. A host-supplied implementation must keep
// the observable contract preflight relies on: apply via
// core.ApplyCompression, commit session.State, credit
// stats.CompressCreditTokens by the kernel's TokensCompressed, net
// stats.LastInputTokens by the same gross amount, and return Outcome
// "refused" (with Text) when the kernel created no block or the fold is
// rejected. The Go-only TestApplyRanges in the golden tests implements the
// internal-lane subset.
type ApplyRangesFunc func(ranges []ParsedRange, ctx *RewriteCtx, opts ApplyRangesOptions) ProxyToolResult

// PreflightDeps mirrors PreflightDeps. Optional TS properties are pointers.
type PreflightDeps struct {
	Core    CompressionCore
	Session *PreflightSession
	Config  Config
	// CompressionTarget is the best-effort target below the hard window.
	CompressionTarget *int
	// CompressReason labels the applied blocks' topic.
	CompressReason *PreflightReason
	Prompts        Prompts
	Surface        *PackSurface
	Protocol       PreflightProtocol
	URL            string
	Headers        map[string]string
	// Resign is the #3226 body-covering signature hook. Nil = unsigned lane.
	Resign func(headers map[string]string, body string)
	Model  string
	// ProxyURL is the outbound proxy for summary egress. Nil = direct.
	ProxyURL *string
	// Signal is the caller's cancellation signal. Nil = never aborted.
	Signal context.Context
	Log    func(level string, message string)
	// ImageReserve is the #1843 image reserve for this request.
	ImageReserve *int
	// MeasureImageReserve rebuilds the image reserve after folds.
	MeasureImageReserve func(messages []CoreMessage) int
	// WireOverhead is the constant wire overhead (#470).
	WireOverhead *int
	// UnknownBaseline selects the char-count upper-bound regime (#553).
	UnknownBaseline bool
	// UpstreamOrigin is the k-hat provenance origin (#1933 F1).
	UpstreamOrigin *string
	// ForceStreamSummary forces SSE summaries (#2133).
	ForceStreamSummary bool
	// ExternalSummary is the configured external-summary plan (nil = legacy).
	// The Go interface mirrors the TS structural type: a host may inject a
	// scripted plan (golden tests do), while ConfiguredSummaryPlan is the
	// production implementation.
	ExternalSummary ExternalSummaryPlan
	// ExternalSummaryConfig is the Go shape of the request Config rail's
	// `compress.externalSummary`: when ExternalSummary is nil and this is set,
	// preflight builds the plan itself exactly as configuredSummaryPlan does.
	// Any = decoded JSON (map[string]any) or an ExternalSummarySettings value.
	ExternalSummaryConfig any
	// SummaryPlanFactory overrides the plan builder used for
	// ExternalSummaryConfig (defaults to BuildConfiguredSummaryPlan with the
	// process environment and credential store).
	SummaryPlanFactory func(raw any, sessionID string) (*ConfiguredSummaryPlan, error)
	// StreamSummaryOff is the explicit streamSummary=false opt-out (#2155).
	StreamSummaryOff bool
	// BillingBlock is the client's billing-attribution block (#2189).
	BillingBlock *BillingBlock
	// ViewDeltaCorrection is the #5974 measured view/reconstruction delta.
	ViewDeltaCorrection *int

	// --- Go-only seams (not in PreflightDeps upstream) --------------------

	// ApplyRanges is the stream.ts apply lane. It is REQUIRED for any fold to
	// commit; nil makes every folds attempt report a refusal.
	ApplyRanges ApplyRangesFunc
	// HTTP performs summary HTTP calls. Nil = DefaultHTTPDoer.
	HTTP HTTPDoer
	// Now returns epoch milliseconds. Nil = wall clock.
	Now func() int64
	// Sleep waits ms, waking early on Signal. Nil = SleepWithContext.
	Sleep func(ctx context.Context, ms int)
	// DumpSummaryRejection is the error-dump.ts sink (nil = no dump).
	DumpSummaryRejection func(status int, sessionID string, requestBody string, responseBody string)
	// ReplayMaxAttempts / ReplayBaseDelayMS override the fetch-util knobs
	// without environment variables (nil = knobs/defaults).
	ReplayMaxAttempts *int
	ReplayBaseDelayMS *int
}

func (deps *PreflightDeps) log(level string, message string) {
	if deps.Log != nil {
		deps.Log(level, message)
	}
}

func (deps *PreflightDeps) nowMS() int64 {
	if deps.Now != nil {
		return deps.Now()
	}
	return nowEpochMS()
}

func (deps *PreflightDeps) sleep(ms int) {
	if deps.Sleep != nil {
		deps.Sleep(deps.Signal, ms)
		return
	}
	SleepWithContext(deps.Signal, ms)
}

func (deps *PreflightDeps) maxAttempts() int {
	if deps.ReplayMaxAttempts != nil {
		return *deps.ReplayMaxAttempts
	}
	return ReplayMaxAttempts()
}

func (deps *PreflightDeps) backoffMS(attempt int) int {
	base := ReplayBaseDelayMS()
	if deps.ReplayBaseDelayMS != nil {
		base = *deps.ReplayBaseDelayMS
	}
	delay := base
	for i := 1; i < attempt; i++ {
		delay *= 2
	}
	return delay
}

func (deps *PreflightDeps) aborted() bool {
	return deps.Signal != nil && deps.Signal.Err() != nil
}

func (deps *PreflightDeps) ctx() context.Context {
	if deps.Signal != nil {
		return deps.Signal
	}
	return context.Background()
}

// configMinCompressRange / configMaxSummaryLength / configMinSummaryLength are
// the three config.compress reads preflight performs.
func configMinCompressRange(config Config) int { return config.Compress.MinCompressRange }
func configMaxSummaryLength(config Config) int { return config.Compress.MaxSummaryLength }
func configMinSummaryLength(config Config) int { return config.Compress.MinSummaryLength }

func (deps *PreflightDeps) httpDoer() HTTPDoer {
	if deps.HTTP != nil {
		return deps.HTTP
	}
	return DefaultHTTPDoer
}

// --- estimateCoreMessages -------------------------------------------------

var messageTokenMemo = map[string]int{}

const messageTokenMemoCap = 200_000

var kernelMintedID = regexp.MustCompile(`^h_[0-9a-f]{16}(?:_\d+)?$`)

// EstimateCoreMessages mirrors estimateCoreMessages (CJK-aware, thinking-aware,
// memoized for kernel-minted ids).
func EstimateCoreMessages(messages []CoreMessage) int {
	tokens := 0
	for _, message := range messages {
		id := message.ID
		if kernelMintedID.MatchString(id) {
			textLength := -1
			if message.Text != nil {
				textLength = utf16Units(*message.Text)
			}
			thinking := ""
			if message.ThinkingTokens != nil {
				thinking = fmt.Sprintf("%d", *message.ThinkingTokens)
			}
			key := fmt.Sprintf("%s|%d|%s", id, textLength, thinking)
			if cached, ok := messageTokenMemo[key]; ok {
				tokens += cached
				continue
			}
			counted := CountMessageTokens(message, DefaultCountTokens)
			if len(messageTokenMemo) >= messageTokenMemoCap {
				messageTokenMemo = map[string]int{}
			}
			messageTokenMemo[key] = counted
			tokens += counted
		} else {
			tokens += CountMessageTokens(message, DefaultCountTokens)
		}
	}
	return tokens
}

// ClearEstimateCoreMessagesMemoForTests mirrors
// clearEstimateCoreMessagesMemoForTests.
func ClearEstimateCoreMessagesMemoForTests() {
	messageTokenMemo = map[string]int{}
}

// nonTextBodyKeys are the binary-carrying fields excluded from the raw-body
// walk (#554/#5932).
var nonTextBodyKeys = map[string]struct{}{
	"data": {}, "url": {}, "b64_json": {}, "file_data": {}, "image_url": {},
}

// EstimateRawBodyTokens mirrors estimateRawBodyTokens.
func EstimateRawBodyTokens(parsed any) int {
	tokens := 0
	type frame struct {
		value  any
		key    string
		hasKey bool
	}
	pending := []frame{{value: parsed}}
	for len(pending) > 0 {
		item := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		switch value := item.value.(type) {
		case string:
			_, excluded := nonTextBodyKeys[item.key]
			if !item.hasKey || !excluded {
				tokens += DefaultCountTokens(value)
			}
		case []any:
			for _, child := range value {
				pending = append(pending, frame{value: child, key: item.key, hasKey: item.hasKey})
			}
		case *jsArray:
			for _, child := range value.items {
				pending = append(pending, frame{value: child, key: item.key, hasKey: item.hasKey})
			}
		case map[string]any:
			for key, child := range value {
				pending = append(pending, frame{value: child, key: key, hasKey: true})
			}
		case *jsObject:
			for _, key := range value.keys {
				child, _ := value.get(key)
				pending = append(pending, frame{value: child, key: key, hasKey: true})
			}
		}
	}
	return tokens
}

// RawBodyBreakdown mirrors RawBodyBreakdown.
type RawBodyBreakdown struct {
	Total    int `json:"total"`
	Messages int `json:"messages"`
	Tools    int `json:"tools"`
	System   int `json:"system"`
	Other    int `json:"other"`
}

// EstimateRawBodyBreakdown mirrors estimateRawBodyBreakdown.
func EstimateRawBodyBreakdown(parsed any) RawBodyBreakdown {
	buckets := [4]int{}
	type frame struct {
		value  any
		key    string
		hasKey bool
		bucket int
	}
	pending := make([]frame, 0, 8)
	if object, ok := parsed.(map[string]any); ok {
		for key, value := range object {
			bucket := 3
			switch key {
			case "messages":
				bucket = 0
			case "tools":
				bucket = 1
			case "system":
				bucket = 2
			}
			pending = append(pending, frame{value: value, key: key, hasKey: true, bucket: bucket})
		}
	} else if object, ok := parsed.(*jsObject); ok {
		for _, key := range object.keys {
			value, _ := object.get(key)
			bucket := 3
			switch key {
			case "messages":
				bucket = 0
			case "tools":
				bucket = 1
			case "system":
				bucket = 2
			}
			pending = append(pending, frame{value: value, key: key, hasKey: true, bucket: bucket})
		}
	} else {
		pending = append(pending, frame{value: parsed, bucket: 3})
	}
	for len(pending) > 0 {
		item := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		switch value := item.value.(type) {
		case string:
			_, excluded := nonTextBodyKeys[item.key]
			if !item.hasKey || !excluded {
				buckets[item.bucket] += DefaultCountTokens(value)
			}
		case []any:
			for _, child := range value {
				pending = append(pending, frame{value: child, key: item.key, hasKey: item.hasKey, bucket: item.bucket})
			}
		case *jsArray:
			for _, child := range value.items {
				pending = append(pending, frame{value: child, key: item.key, hasKey: item.hasKey, bucket: item.bucket})
			}
		case map[string]any:
			for key, child := range value {
				pending = append(pending, frame{value: child, key: key, hasKey: true, bucket: item.bucket})
			}
		case *jsObject:
			for _, key := range value.keys {
				child, _ := value.get(key)
				pending = append(pending, frame{value: child, key: key, hasKey: true, bucket: item.bucket})
			}
		}
	}
	return RawBodyBreakdown{
		Total:    buckets[0] + buckets[1] + buckets[2] + buckets[3],
		Messages: buckets[0], Tools: buckets[1], System: buckets[2], Other: buckets[3],
	}
}

// EstimateCoreMessagesUpper mirrors estimateCoreMessagesUpper (every char is
// one token; UTF-16 units like JavaScript length).
func EstimateCoreMessagesUpper(messages []CoreMessage) int {
	chars := 0
	for _, message := range messages {
		if message.Text != nil {
			chars += utf16Units(*message.Text)
		}
	}
	return chars
}

// EstimateCoreMessagesUpperBytes mirrors estimateCoreMessagesUpperBytes.
func EstimateCoreMessagesUpperBytes(messages []CoreMessage) int {
	bytes := 0
	for _, message := range messages {
		if message.Text != nil {
			bytes += len(*message.Text)
		}
	}
	return bytes
}

// TextDuplication is the measureCoreTextDuplication result.
type TextDuplication struct {
	MessageCount  int `json:"messageCount"`
	TotalBytes    int `json:"totalBytes"`
	UniqueBytes   int `json:"uniqueBytes"`
	DistinctTexts int `json:"distinctTexts"`
}

var acpRefTagPrefix = regexp.MustCompile("^\n?<acp\\s[^>]*>m\\d+</acp>\n?")

// MeasureCoreTextDuplication mirrors measureCoreTextDuplication.
func MeasureCoreTextDuplication(messages []CoreMessage) TextDuplication {
	distinct := map[string]int{}
	totalBytes := 0
	messageCount := 0
	for _, message := range messages {
		text := ""
		if message.Text != nil {
			text = acpRefTagPrefix.ReplaceAllString(*message.Text, "")
		}
		bytes := len(text)
		if bytes == 0 {
			continue
		}
		messageCount++
		totalBytes += bytes
		digest := sha256.Sum256([]byte(text))
		key := base64.StdEncoding.EncodeToString(digest[:])
		if _, ok := distinct[key]; !ok {
			distinct[key] = bytes
		}
	}
	uniqueBytes := 0
	for _, bytes := range distinct {
		uniqueBytes += bytes
	}
	return TextDuplication{MessageCount: messageCount, TotalBytes: totalBytes, UniqueBytes: uniqueBytes, DistinctTexts: len(distinct)}
}

// DescribeCoreTextDuplication mirrors describeCoreTextDuplication.
func DescribeCoreTextDuplication(messages []CoreMessage) string {
	measure := MeasureCoreTextDuplication(messages)
	if measure.TotalBytes == 0 {
		return "core text is empty"
	}
	ratio := 1 - float64(measure.UniqueBytes)/float64(measure.TotalBytes)
	return fmt.Sprintf("%d message(s), %dB core over %d distinct text(s), %dB unique, duplicateRatio=%s — repeats are billed as tokens; a high ratio means the payload grew by repetition (fold/view build), not by content (#4079)",
		measure.MessageCount, measure.TotalBytes, measure.DistinctTexts, measure.UniqueBytes, jsToFixed(ratio, 3))
}

func spanUnitsOf(messages []CoreMessage, startIdx int, endIdx int, countText func(string) int) int {
	units := 0
	for i := startIdx; i <= endIdx && i < len(messages); i++ {
		text := ""
		if messages[i].Text != nil {
			text = *messages[i].Text
		}
		units += countText(text)
	}
	return units
}

// snapToUsableBounds snaps [lo,hi] inward to messages carrying a usable
// (non-BLOCKED) ref. nil when nothing usable remains (#2672).
func snapToUsableBounds(idxToRef map[int]string, lo int, hi int) (int, int, bool) {
	l, h := lo, hi
	usable := func(i int) bool {
		ref, ok := idxToRef[i]
		return ok && ref != BlockedRef
	}
	for l <= h && !usable(l) {
		l++
	}
	for h >= l && !usable(h) {
		h--
	}
	if l <= h {
		return l, h, true
	}
	return 0, 0, false
}

// pushSpanHalves pushes the two usable halves of a failed span, oldest half
// first (#726/#2672).
func pushSpanHalves(idxToRef map[int]string, spans *[]span, cs int, ce int) {
	mid := (cs + ce) / 2
	if upperLo, upperHi, ok := snapToUsableBounds(idxToRef, mid+1, ce); ok {
		*spans = append(*spans, span{start: upperLo, end: upperHi})
	}
	if lowerLo, lowerHi, ok := snapToUsableBounds(idxToRef, cs, mid); ok {
		*spans = append(*spans, span{start: lowerLo, end: lowerHi})
	}
}

// span is the [start,end] message-index tuple preflight's worklist carries.
type span struct {
	start int
	end   int
}

// SplitSummaryContent mirrors splitSummaryContent.
func SplitSummaryContent(content string, budget int, countTokens func(string) int) []string {
	chunks := make([]string, 0, 4)
	units := stringToUTF16(content)
	offset := 0
	for offset < len(units) {
		low := offset + 1
		high := len(units)
		for low < high {
			mid := (low + high + 1) / 2
			if countTokens(utf16ToString(units[offset:mid])) <= budget {
				low = mid
			} else {
				high = mid - 1
			}
		}
		// #1615 family: never strand a lone surrogate at a chunk boundary.
		if low-offset > 1 && low < len(units) {
			c := units[low-1]
			if c >= 0xd800 && c <= 0xdbff {
				low--
			}
		}
		chunks = append(chunks, utf16ToString(units[offset:low]))
		offset = low
	}
	return chunks
}

// truncateSummaryToLimit rescues an over-cap assembled summary (#1775).
func truncateSummaryToLimit(text string, maxChars int, minChars int) (string, bool) {
	units := stringToUTF16(text)
	if len(units) <= maxChars {
		return text, true
	}
	marker := "\n[truncated]"
	room := maxChars - len(marker)
	if room < minChars {
		return "", false
	}
	cut := -1
	for i := room; i >= 0; i-- {
		if units[i] == '\n' {
			cut = i
			break
		}
	}
	if cut < minChars || cut < 0 {
		cut = room
	}
	out := utf16ToString(units[:cut]) + marker
	if utf16Units(out) <= maxChars && utf16Units(trimJSSpace(out)) >= minChars {
		return out, true
	}
	return "", false
}

// mergeSubMinimumFragments merges poison fragments below minCompressRange into
// their neighbours (#4740).
func mergeSubMinimumFragments(messages []CoreMessage, spans []span, minChars int, isCoveredIdx func(int) bool) []span {
	if minChars <= 0 || len(spans) == 0 {
		return spans
	}
	chars := func(item span) int {
		total := 0
		for i := item.start; i <= item.end; i++ {
			if i >= 0 && i < len(messages) && messages[i].Text != nil {
				total += utf16Units(*messages[i].Text)
			}
		}
		return total
	}
	out := make([]span, 0, len(spans))
	fragStart := -1
	for i := 0; i < len(spans); i++ {
		s := spans[i]
		run := span{start: s.start, end: s.end}
		if fragStart >= 0 {
			run.start = fragStart
		}
		blockedByCoverage := false
		if i+1 < len(spans) && isCoveredIdx != nil && isCoveredIdx(spans[i+1].start) {
			blockedByCoverage = true
		}
		if chars(run) < minChars && i < len(spans)-1 && !blockedByCoverage {
			fragStart = run.start
			continue
		}
		if chars(run) < minChars && len(out) > 0 {
			out[len(out)-1].end = run.end
		} else {
			out = append(out, run)
		}
		fragStart = -1
	}
	return out
}

// splitChunks mirrors splitChunks.
func splitChunks(messages []CoreMessage, startIdx int, endIdx int, budget int, minUnits int, countText func(string) int) []span {
	chunks := make([]span, 0, 8)
	cur := startIdx
	for cur <= endIdx {
		total := 0
		last := cur
		for i := cur; i <= endIdx; i++ {
			text := ""
			if messages[i].Text != nil {
				text = *messages[i].Text
			}
			t := countText(text)
			if total+t > budget && i > cur && (minUnits <= 0 || total >= minUnits) {
				break
			}
			total += t
			last = i
		}
		chunks = append(chunks, span{start: cur, end: last})
		cur = last + 1
	}
	return chunks
}

// --- summaryPayload -------------------------------------------------------

func safeHost(url string) *string {
	parsed, ok := parseURL(url)
	if !ok {
		return nil
	}
	return &parsed.Host
}

// SummaryOutputTokens mirrors summaryOutputTokens.
func SummaryOutputTokens(model string, host *string) int {
	hostValue := ""
	if host != nil {
		hostValue = *host
	}
	known, ok := PeekRegistryOutputLimit(model, hostValue)
	if !ok {
		return maxSummaryOutputTokens
	}
	if known < maxSummaryOutputTokens {
		return known
	}
	return maxSummaryOutputTokens
}

func windowClampedOutput(base int, window *int, system string, content string) int {
	if window == nil || *window <= 0 {
		return base
	}
	input := DefaultCountTokens(system) + DefaultCountTokens(content) + summaryScaffoldingTokens
	headroom := *window - input
	if headroom <= 0 {
		return base
	}
	clamped := headroom
	if clamped < minClampedSummaryOutput {
		clamped = minClampedSummaryOutput
	}
	if clamped > base {
		clamped = base
	}
	return clamped
}

// SummaryPayload mirrors summaryPayload for the four protocols. The returned
// ordered object stringifies to the exact JSON.stringify bytes upstream sends
// (insertion order, not Go map order).
func SummaryPayload(protocol PreflightProtocol, model string, system string, content string, stream bool, includeMaxOutputTokens bool, host *string, window *int, billingBlock *BillingBlock, codexClient bool) *jsObject {
	maxOutputTokens := windowClampedOutput(SummaryOutputTokens(model, host), window, system, content)
	switch protocol {
	case ProtocolAnthropic:
		var systemOut any = system
		if billingBlock != nil {
			systemOut = &jsArray{items: []any{
				wireObjectOf("type", billingBlock.Type, "text", billingBlock.Text),
				wireObjectOf("type", "text", "text", system),
			}}
		}
		return wireObjectOf(
			"model", model,
			"max_tokens", maxOutputTokens,
			"system", systemOut,
			"messages", &jsArray{items: []any{wireObjectOf("role", "user", "content", content)}},
			"stream", stream,
		)
	case ProtocolOpenAI:
		return wireObjectOf(
			"model", model,
			"max_tokens", maxOutputTokens,
			"messages", &jsArray{items: []any{
				wireObjectOf("role", "system", "content", system),
				wireObjectOf("role", "user", "content", content),
			}},
			"stream", stream,
		)
	case ProtocolGoogle:
		payload := wireObjectOf("contents", &jsArray{items: []any{
			wireObjectOf("role", "user", "parts", &jsArray{items: []any{wireObjectOf("text", content)}}),
		}})
		if system != "" {
			payload.set("systemInstruction", wireObjectOf("parts", &jsArray{items: []any{wireObjectOf("text", system)}}))
		}
		if includeMaxOutputTokens {
			payload.set("generationConfig", wireObjectOf("maxOutputTokens", maxSummaryOutputTokens))
		}
		return payload
	}
	// responses
	var input any
	if codexClient {
		input = &jsArray{items: []any{wireObjectOf(
			"type", "message", "role", "user",
			"content", &jsArray{items: []any{wireObjectOf("type", "input_text", "text", content)}},
		)}}
	} else {
		input = &jsArray{items: []any{wireObjectOf("role", "user", "content", content)}}
	}
	payload := wireObjectOf("model", model, "instructions", system, "input", input, "stream", stream, "store", false)
	if codexClient {
		payload.set("include", &jsArray{items: []any{"reasoning.encrypted_content"}})
	}
	if includeMaxOutputTokens {
		payload.set("max_output_tokens", maxOutputTokens)
	}
	return payload
}

// --- deterministicDigest --------------------------------------------------

// DigestEntry is one summary-input part for the emergency digest (#2383).
type DigestEntry struct {
	Ref   string `json:"ref"`
	Label string `json:"label"`
	Text  string `json:"text"`
}

// DeterministicDigestOptions mirrors DeterministicDigestOptions.
type DeterministicDigestOptions struct {
	// MaxSummary is compress.maxSummaryLength chars; nil or <= 0 means
	// unbounded.
	MaxSummary       *int
	MinSummaryLength int
	// ShrinkBound is the countText ceiling (spanUnits / NET_SHRINK_TOLERANCE).
	ShrinkBound int
	CountText   func(text string) int
}

var digestLabelCategoryPattern = regexp.MustCompile(`^(?:assistant tool-call|tool result) (\S+)`)

func digestLabelCategory(label string) string {
	match := digestLabelCategoryPattern.FindStringSubmatch(label)
	if match != nil {
		return match[1]
	}
	return label
}

// DeterministicDigest mirrors deterministicDigest.
func DeterministicDigest(entries []DigestEntry, startRef string, endRef string, opts DeterministicDigestOptions) string {
	countText := opts.CountText
	if countText == nil {
		countText = DefaultCountTokens
	}
	maxSummary := opts.MaxSummary
	totalChars := 0
	for _, entry := range entries {
		totalChars += utf16Units(entry.Text)
	}
	header := fmt.Sprintf("[deterministic digest %s:%s] %d message(s), ~%d char(s) total. Emergency fast-path under extreme overflow (#2383): structural digest, no LLM summary; originals preserved - decompress this block to restore them verbatim.",
		startRef, endRef, len(entries), totalChars)

	structureLine := ""
	if len(entries) > 0 {
		counts := map[string]int{}
		order := make([]string, 0, len(entries))
		for _, entry := range entries {
			category := digestLabelCategory(entry.Label)
			if _, ok := counts[category]; !ok {
				order = append(order, category)
			}
			counts[category]++
		}
		sort.SliceStable(order, func(i, j int) bool { return counts[order[i]] > counts[order[j]] })
		parts := make([]string, 0, len(order))
		for _, category := range order {
			parts = append(parts, fmt.Sprintf("%d×%s", counts[category], category))
		}
		structureLine = fmt.Sprintf("Structure: %s.", strings.Join(parts, ", "))
	}

	fits := func(form string) bool {
		if countText(form) > opts.ShrinkBound {
			return false
		}
		if maxSummary != nil && *maxSummary > 0 && utf16Units(form) > *maxSummary {
			return false
		}
		return true
	}
	line := func(entry DigestEntry, headChars int) string {
		head := ""
		if headChars > 0 {
			flattened := strings.Join(strings.Fields(entry.Text), " ")
			head = " :: " + utf16Slice(strings.TrimSpace(flattened), 0, headChars)
		}
		return fmt.Sprintf("[%s %s] %dch%s", entry.Ref, entry.Label, utf16Units(entry.Text), head)
	}
	preamble := header
	if len(entries) > 0 {
		preamble = header + "\n" + structureLine + "\n"
	}

	tryForm := func(headChars int) (string, bool) {
		if len(entries) == 0 {
			return preamble, fits(preamble)
		}
		body := make([]string, 0, len(entries))
		for _, entry := range entries {
			body = append(body, line(entry, headChars))
		}
		form := preamble + strings.Join(body, "\n")
		return form, fits(form)
	}

	candidates := []int{digestHeadChars}
	if maxSummary != nil && *maxSummary > 0 && len(entries) > 0 {
		n := len(entries)
		baseLen := utf16Units(preamble)
		for _, entry := range entries {
			baseLen += utf16Units(line(entry, 0)) + 1
		}
		computed := int(math.Floor(float64(*maxSummary-baseLen-4*n+1) / float64(n)))
		if computed >= 24 && computed < digestHeadChars {
			candidates = append(candidates, computed)
		}
		if computed < 24 {
			candidates = append(candidates, 24)
		}
	}
	candidates = append(candidates, 0)
	for _, headChars := range candidates {
		if form, ok := tryForm(headChars); ok {
			return form
		}
	}
	if fits(preamble) {
		return preamble
	}
	if fits(header) {
		return header
	}
	marker := fmt.Sprintf("[deterministic digest %s:%s]", startRef, endRef)
	if utf16Units(marker) >= opts.MinSummaryLength {
		return marker
	}
	pad := opts.MinSummaryLength - utf16Units(marker) - 1
	if pad < 0 {
		pad = 0
	}
	return marker + " " + strings.Repeat("x", pad)
}

// --- billing attribution / credential shape -------------------------------

// ExtractBillingAttributionBlock mirrors extractBillingAttributionBlock.
// system is a string, []any, or *jsArray.
func ExtractBillingAttributionBlock(system any) *BillingBlock {
	var blocks []any
	switch typed := system.(type) {
	case []any:
		blocks = typed
	case *jsArray:
		blocks = typed.items
	default:
		return nil
	}
	for _, raw := range blocks {
		block, ok := isObjectValue(raw)
		if !ok {
			if object, ok := raw.(*jsObject); ok {
				block = object.asMap()
			} else {
				continue
			}
		}
		if block["type"] != "text" {
			continue
		}
		text, ok := block["text"].(string)
		if ok && strings.HasPrefix(jsTrimStart(text), BillingAttributionPrefix) {
			return &BillingBlock{Type: "text", Text: text}
		}
	}
	return nil
}

func (object *jsObject) asMap() map[string]any {
	out := make(map[string]any, len(object.keys))
	for _, key := range object.keys {
		out[key], _ = object.get(key)
	}
	return out
}

func jsTrimStart(text string) string {
	return strings.TrimLeftFunc(text, isJSSpaceRune)
}

// IsCredentialShapeRejection mirrors isCredentialShapeRejection.
func IsCredentialShapeRejection(status int, body string) bool {
	if status != 429 {
		return false
	}
	var parsed map[string]any
	if err := decodeJSONMap(body, &parsed); err != nil {
		return false
	}
	errorObject, _ := parsed["error"].(map[string]any)
	if errorObject == nil {
		return false
	}
	return errorObject["type"] == "rate_limit_error" && errorObject["message"] == "Error"
}
