package acp

// This file is the relay-side adapter spike: it turns a provider request body
// into CoreMessage, runs the already-ported ProcessTurn pipeline, and rebuilds
// the same protocol body. It is deliberately pure: no HTTP client, no store, no
// gateway wiring and no globals. Persistence and tenant identity live in
// internal/acpstore and the caller.
//
// The adapter is behind RelayAdapterOptions.Enabled, whose zero value is false.
// A false flag is a pass-through: the body is cloned, decoded for metadata and
// returned unchanged, so a host can wire the call in production without any
// behavior change.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

// RelayProtocol is the wire dialect of an incoming provider request. The
// string values match the gateway-facing protocol names.
type RelayProtocol string

const (
	RelayProtocolAnthropic RelayProtocol = "anthropic"
	RelayProtocolOpenAI    RelayProtocol = "openai"
	RelayProtocolResponses RelayProtocol = "responses"
	RelayProtocolGoogle    RelayProtocol = "google"
)

const (
	// RelaySessionHeader is the explicit session header the gateway resolves
	// before it calls the adapter. The adapter never derives a session from
	// body content: two unrelated conversations must not share state.
	RelaySessionHeader = "X-ACP-Session-Id"
	// DefaultRelayModelContextLimit is used only when RelayAdapterOptions.Config
	// is the zero value. A real gateway passes its per-model config.
	DefaultRelayModelContextLimit = 200_000
	// DefaultRelayPreflightRatio is the estimated-input fraction of the model
	// window that triggers the optional preflight hook when ThresholdTokens is
	// unset.
	DefaultRelayPreflightRatio = 0.9
)

var (
	// ErrRelayInvalidProtocol reports an unknown relay protocol.
	ErrRelayInvalidProtocol = errors.New("acp: invalid relay protocol")
	// ErrRelayInvalidBody reports a body that is not a JSON object or that
	// lacks the protocol's conversation field.
	ErrRelayInvalidBody = errors.New("acp: invalid relay body")
)

// Valid reports whether protocol is one of the four supported codecs.
func (protocol RelayProtocol) Valid() bool {
	switch protocol {
	case RelayProtocolAnthropic, RelayProtocolOpenAI, RelayProtocolResponses, RelayProtocolGoogle:
		return true
	}
	return false
}

// RelayProtocolFromWireFormat maps the shared wire classifier onto a relay
// protocol.
func RelayProtocolFromWireFormat(format WireFormat) (RelayProtocol, bool) {
	switch format {
	case WireFormatAnthropic:
		return RelayProtocolAnthropic, true
	case WireFormatOpenai:
		return RelayProtocolOpenAI, true
	case WireFormatResponses:
		return RelayProtocolResponses, true
	case WireFormatGoogle:
		return RelayProtocolGoogle, true
	}
	return "", false
}

// DetectRelayProtocol classifies a parsed body with the existing wire
// detector. ok=false means the caller must pass the body through untouched.
func DetectRelayProtocol(body any) (RelayProtocol, bool) {
	format, ok := DetectWireFormat(body)
	if !ok {
		return "", false
	}
	return RelayProtocolFromWireFormat(format)
}

// RelayPreflightOptions configures the optional preflight compression hook.
// The zero value is off.
type RelayPreflightOptions struct {
	// Enabled turns the hook on. A caller must also provide Deps.ApplyRanges;
	// the adapter refuses to run preflight without a commit seam, because a
	// planning pass that cannot fold would still bill summary calls.
	Enabled bool
	// ThresholdTokens is the estimated input-token count above which preflight
	// runs. Zero uses DefaultRelayPreflightRatio of the model context limit.
	ThresholdTokens int
	// Deps supplies the host lanes preflight needs (ApplyRanges, summary
	// transport/plan, prompts, logging). The adapter overwrites Core, Config,
	// Session, Protocol, Model, Signal and Now with this turn's values.
	Deps PreflightDeps
	// Run overrides the kernel call for tests and scripted experiments. Nil
	// calls acp.PreflightCompress.
	Run func(PreflightDeps, []CoreMessage) PreflightResult
}

// RelayAdapterOptions configures TransformRelayBody.
type RelayAdapterOptions struct {
	// Enabled is the rollout flag. False (the zero value) is a pass-through.
	Enabled bool
	// Config is the kernel config. The zero value (ModelContextLimit <= 0)
	// selects DefaultConfig(DefaultRelayModelContextLimit, ...).
	Config Config
	// CountTokens overrides the kernel token counter.
	CountTokens TokenCountFn
	// Now overrides the kernel clock (epoch milliseconds). Tests pin it.
	Now func() int64
	// RenderTags selects the tag rendering strategy; empty means "all" (the
	// kernel default). A host that wants a byte-minimal body when nothing was
	// folded can set RenderStrategyNone.
	RenderTags RenderStrategy
	// SessionID is only used to label preflight state/metadata. The gateway
	// resolves it (together with the authenticated OrgID and UserID) via
	// acpstore.KeyFromHeader before calling this function; the adapter never
	// reads the header itself and never derives a session from body content.
	// The adapter does not need the user id: it is part of the store key, not
	// of the pure transform.
	SessionID string
	// Preflight is the optional over-threshold compression hook.
	Preflight RelayPreflightOptions
	// Reconcile, when set, runs on the decoded inbound messages before the
	// turn pipeline. The host uses it to re-anchor fold blocks onto a history
	// the client re-serialized (upstream src/fold-reconcile.ts). It returns
	// the state to run the turn with and a content-free kind label for
	// telemetry; a nil return keeps the incoming state.
	Reconcile func(state *CompressionState, messages []CoreMessage) (*CompressionState, string)
	// UsageTokens is the last upstream-measured input token count for this
	// session (usage-grade). When > 0 it replaces the raw-body estimate as the
	// turn's token count, so pressure and emergency-truncation decisions track
	// what the provider actually saw. Zero means "no sample yet": the adapter
	// falls back to the estimate, matching the kernel's estimate-hold path.
	UsageTokens int64
	// Snapshot, when set, may replace the decoded inbound messages with the
	// host's server-authoritative view (upstream src/server/snapshot-render.ts,
	// #3756). It runs after Reconcile and before the turn pipeline; a nil or
	// !Rendered result keeps the client messages. ok=false means "lane
	// inactive": the adapter keeps the client messages and records nothing.
	Snapshot func(state *CompressionState, messages []CoreMessage) (RelaySnapshotResult, bool)
}

// RelaySnapshotResult is one snapshot-render outcome. Messages is the view to
// run the turn with when Rendered is true; Reason names the degrade cause
// otherwise. Content-free.
type RelaySnapshotResult struct {
	Messages []CoreMessage
	Rendered bool
	Reason   string
}

// RelayPreflightMetadata reports whether the preflight hook ran and what it
// observed. It never contains request bodies or prompt text.
type RelayPreflightMetadata struct {
	Ran              bool    `json:"ran"`
	ThresholdTokens  int     `json:"thresholdTokens"`
	SkippedReason    string  `json:"skippedReason,omitempty"`
	CompressedRanges int     `json:"compressedRanges"`
	SavedTokens      float64 `json:"savedTokens"`
	FitsWindow       bool    `json:"fitsWindow"`
	FailureKind      string  `json:"failureKind,omitempty"`
	FailureDetail    string  `json:"failureDetail,omitempty"`
}

// RelayMetadata is the per-turn telemetry the gateway needs to decide whether
// to use the transformed body, log a shadow result, or count a nudge.
type RelayMetadata struct {
	Enabled  bool          `json:"enabled"`
	Protocol RelayProtocol `json:"protocol"`
	// Applied reports that the rebuilt wire body differs from the request
	// body. It includes tag rendering, so it is not a claim that a block was
	// folded; use BlocksCreated or Preflight for that.
	Applied       bool   `json:"applied"`
	SkippedReason string `json:"skippedReason,omitempty"`
	Nudge         bool   `json:"nudge"`
	NudgeReason   string `json:"nudgeReason,omitempty"`
	// NudgeText is the fully rendered model-facing nudge for this turn, empty
	// unless ShouldInject. The adapter exposes it but never injects it: shadow
	// callers must be able to log the would-be nudge without sending it, and
	// the host owns the latest-user injection seam. Rendering goes through
	// RenderNudgeText so the wire text cannot drift from the kernel's own
	// renderer.
	NudgeText string `json:"nudgeText,omitempty"`
	// NudgeVoice is RenderNudgeText's gentle/emergency classification. It is
	// content-free and only set when NudgeText is.
	NudgeVoice string `json:"nudgeVoice,omitempty"`
	// ReconcileKind is the fold-reconciliation outcome label ("noop",
	// "resend", "repair", "native-compaction", ...). Content-free.
	ReconcileKind string `json:"reconcileKind,omitempty"`
	// TokenCountSource is "usage" when the turn's token count came from the last
	// upstream sample, "estimate" otherwise. Content-free.
	TokenCountSource string `json:"tokenCountSource,omitempty"`
	// SnapshotRendered reports that the server-authoritative view replaced the
	// client messages for this turn; SnapshotReason names the degrade cause
	// otherwise. Both content-free.
	SnapshotRendered bool                    `json:"snapshotRendered,omitempty"`
	SnapshotReason   string                  `json:"snapshotReason,omitempty"`
	TokensBefore     int                     `json:"tokensBefore"`
	TokensAfter      int                     `json:"tokensAfter"`
	TokensSaved      int                     `json:"tokensSaved"`
	Blocks           int                     `json:"blocks"`
	ActiveBlocks     int                     `json:"activeBlocks"`
	BlocksCreated    int                     `json:"blocksCreated"`
	MessagesBefore   int                     `json:"messagesBefore"`
	MessagesAfter    int                     `json:"messagesAfter"`
	Preflight        *RelayPreflightMetadata `json:"preflight,omitempty"`
}

// RelayResult is one transformed turn.
//
// Body is the cloned, transformed wire value (ordered JSON model). Use
// BodyJSON for the JSON text; encoding/json cannot marshal the ordered model's
// unexported representation directly.
type RelayResult struct {
	Body     any
	State    *CompressionState
	Metadata RelayMetadata
}

// BodyJSON renders the transformed body exactly like JSON.stringify.
func (result RelayResult) BodyJSON() string {
	return StringifyWireJSON(result.Body)
}

// TransformRelayBody is the pure adapter entry point.
//
// It never mutates body or state. The input body is cloned through
// JSON.stringify/JSON.parse, and state is cloned through the same JSON boundary
// before ProcessTurn runs, so a caller may reuse both values even when the
// pipeline folds messages or mutates the state.
//
// With options.Enabled=false the function only validates/decodes for metadata
// and returns the cloned body unchanged. With it true, the caller owns the
// decision to forward Body instead of the original request body (shadow mode
// logs Metadata and forwards the original).
func TransformRelayBody(ctx context.Context, protocol RelayProtocol, body any, state *CompressionState, options RelayAdapterOptions) (RelayResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return RelayResult{}, err
	}
	if !protocol.Valid() {
		return RelayResult{}, fmt.Errorf("%w: %q", ErrRelayInvalidProtocol, protocol)
	}
	if !wireIsObject(body) {
		return RelayResult{}, fmt.Errorf("%w: body is not a JSON object", ErrRelayInvalidBody)
	}

	originalJSON := StringifyWireJSON(body)
	cloned, ok := ParseWireJSON(originalJSON)
	if !ok {
		return RelayResult{}, fmt.Errorf("%w: body is not re-encodable JSON", ErrRelayInvalidBody)
	}
	options = options.withDefaults()

	workingState, err := cloneRelayState(state)
	if err != nil {
		return RelayResult{}, err
	}
	decoded, err := decodeRelayBody(protocol, cloned)
	if err != nil {
		return RelayResult{}, err
	}

	metadata := RelayMetadata{
		Enabled:        options.Enabled,
		Protocol:       protocol,
		TokensBefore:   relayEstimateTokens(decoded.messages, options.CountTokens),
		MessagesBefore: len(decoded.messages),
	}
	if !options.Enabled {
		metadata.SkippedReason = "disabled"
		metadata.TokensAfter = metadata.TokensBefore
		metadata.MessagesAfter = metadata.MessagesBefore
		metadata.Blocks = len(workingState.Blocks)
		metadata.ActiveBlocks = len(ActiveBlocks(workingState))
		return RelayResult{Body: cloned, State: workingState, Metadata: metadata}, nil
	}

	if options.Reconcile != nil {
		if reconciled, kind := options.Reconcile(workingState, decoded.messages); reconciled != nil {
			workingState = reconciled
			metadata.ReconcileKind = kind
		}
	}
	if options.Snapshot != nil {
		if view, ok := options.Snapshot(workingState, decoded.messages); ok {
			metadata.SnapshotReason = view.Reason
			if view.Rendered && len(view.Messages) > 0 {
				decoded.messages = view.Messages
				metadata.SnapshotRendered = true
				metadata.SnapshotReason = ""
			}
		}
	}
	semanticBefore, err := relayMessagesJSON(decoded.messages)
	if err != nil {
		return RelayResult{}, err
	}
	core := CreateCore(Ports{CountTokens: options.CountTokens, Now: options.Now})
	blocksBefore := len(workingState.Blocks)
	tokenCount := metadata.TokensBefore
	tokenCountSource := "estimate"
	if options.UsageTokens > 0 {
		tokenCount = int(options.UsageTokens)
		tokenCountSource = "usage"
	}
	metadata.TokenCountSource = tokenCountSource
	if options.Preflight.Enabled {
		workingState, metadata.Preflight = relayMaybePreflight(ctx, protocol, options, core, decoded, workingState, tokenCount)
	}

	turn := core.ProcessTurn(ProcessTurnInput{
		Messages:         decoded.messages,
		State:            workingState,
		Config:           options.Config,
		TokenCount:       tokenCount,
		TokenCountSource: tokenCountSource,
		RenderTags:       options.RenderTags,
	})
	if turn.State == nil {
		return RelayResult{}, errors.New("acp: relay adapter produced a nil state")
	}
	semanticAfter, err := relayMessagesJSON(turn.Messages)
	if err != nil {
		return RelayResult{}, err
	}
	// Only rebuild the wire container when the kernel actually changed the
	// conversation. A no-op turn keeps the caller's exact original container,
	// which avoids losing protocol fields that the codecs do not model.
	if semanticAfter != semanticBefore {
		transformed, err := decoded.rebuild(turn.Messages)
		if err != nil {
			return RelayResult{}, err
		}
		if err := relayObjectSet(cloned, decoded.field, transformed); err != nil {
			return RelayResult{}, err
		}
	}

	metadata.Applied = StringifyWireJSON(cloned) != originalJSON
	if turn.Nudge != nil {
		metadata.Nudge = turn.Nudge.ShouldInject
		metadata.NudgeReason = turn.Nudge.Reason
		if turn.Nudge.ShouldInject {
			// Render through the kernel renderer (with this turn's protocol
			// mapping) instead of duplicating any nudge text logic here. The
			// adapter does not know whether the host is shadowing, so it
			// exposes the text unconditionally and leaves injection to the
			// caller.
			rendered := RenderNudgeText(turn.Nudge, nil, NudgePromptSections{}, relayNudgeProtocol(protocol))
			metadata.NudgeText = rendered.Text
			metadata.NudgeVoice = string(rendered.Voice)
		}
	}
	metadata.TokensAfter = relayEstimateTokens(turn.Messages, options.CountTokens)
	if metadata.TokensBefore > metadata.TokensAfter {
		metadata.TokensSaved = metadata.TokensBefore - metadata.TokensAfter
	}
	metadata.Blocks = len(turn.State.Blocks)
	metadata.ActiveBlocks = len(ActiveBlocks(turn.State))
	if metadata.Blocks > blocksBefore {
		metadata.BlocksCreated = metadata.Blocks - blocksBefore
	}
	metadata.MessagesAfter = len(turn.Messages)
	return RelayResult{Body: cloned, State: turn.State, Metadata: metadata}, nil
}

// relayDecodedBody carries the codec projection and its inverse. rebuild is
// captured from the cloned body only, so raw wire sidecars never alias the
// caller's input.
type relayDecodedBody struct {
	field    string
	messages []CoreMessage
	model    string
	rebuild  func([]CoreMessage) (any, error)
}

func decodeRelayBody(protocol RelayProtocol, body any) (relayDecodedBody, error) {
	switch protocol {
	case RelayProtocolAnthropic:
		if _, ok := wireArrayItems(wireGet(body, "messages")); !ok {
			return relayDecodedBody{}, fmt.Errorf("%w: anthropic body has no messages array", ErrRelayInvalidBody)
		}
		flat := AnthropicToCore(body)
		return relayDecodedBody{
			field:    "messages",
			messages: flat.Msgs,
			model:    relayModel(body),
			rebuild: func(messages []CoreMessage) (any, error) {
				return &jsArray{items: CoreToAnthropic(messages, flat.CacheControls)}, nil
			},
		}, nil

	case RelayProtocolOpenAI:
		rawMessages, ok := wireArrayItems(wireGet(body, "messages"))
		if !ok {
			return relayDecodedBody{}, fmt.Errorf("%w: openai body has no messages array", ErrRelayInvalidBody)
		}
		// OpenAIToCore hoists the leading system/developer run out of the fold
		// space. Keep those original objects so the rebuild preserves the exact
		// role (developer vs system), content shape and unknown fields instead
		// of re-injecting them as a synthetic system message.
		prefixLen := 0
		for _, message := range rawMessages {
			role, _ := wireGetString(message, "role")
			if role != "system" && role != "developer" {
				break
			}
			prefixLen++
		}
		prefix := append([]any(nil), rawMessages[:prefixLen]...)
		flat := OpenAIToCore(body)
		return relayDecodedBody{
			field:    "messages",
			messages: flat.Msgs,
			model:    relayModel(body),
			rebuild: func(messages []CoreMessage) (any, error) {
				rebuilt := CoreToOpenAI(messages)
				if len(prefix) == 0 {
					return &jsArray{items: rebuilt}, nil
				}
				combined := make([]any, 0, len(prefix)+len(rebuilt))
				combined = append(combined, prefix...)
				combined = append(combined, rebuilt...)
				return &jsArray{items: combined}, nil
			},
		}, nil

	case RelayProtocolResponses:
		input := wireGet(body, "input")
		if _, isString := input.(string); !isString {
			if _, ok := wireArrayItems(input); !ok {
				return relayDecodedBody{}, fmt.Errorf("%w: responses body has no input", ErrRelayInvalidBody)
			}
		}
		projection := ResponsesToCore(body)
		return relayDecodedBody{
			field:    "input",
			messages: projection.Msgs,
			model:    relayModel(body),
			rebuild: func(messages []CoreMessage) (any, error) {
				return PatchResponsesInput(projection, messages), nil
			},
		}, nil

	case RelayProtocolGoogle:
		if _, ok := wireArrayItems(wireGet(body, "contents")); !ok {
			return relayDecodedBody{}, fmt.Errorf("%w: google body has no contents array", ErrRelayInvalidBody)
		}
		flat := GoogleToCore(body)
		model := relayModel(body)
		return relayDecodedBody{
			field:    "contents",
			messages: flat.Msgs,
			model:    model,
			rebuild: func(messages []CoreMessage) (any, error) {
				return &jsArray{items: CoreToGoogle(messages, model)}, nil
			},
		}, nil
	}
	return relayDecodedBody{}, fmt.Errorf("%w: %q", ErrRelayInvalidProtocol, protocol)
}

// relayMaybePreflight runs the over-threshold planning hook. It returns the
// (possibly folded) state as its own value; the caller's state is never passed
// to preflight.
func relayMaybePreflight(ctx context.Context, protocol RelayProtocol, options RelayAdapterOptions, core CompressionCore, decoded relayDecodedBody, state *CompressionState, estimatedTokens int) (*CompressionState, *RelayPreflightMetadata) {
	threshold := options.Preflight.ThresholdTokens
	if threshold <= 0 {
		threshold = int(math.Ceil(DefaultRelayPreflightRatio * float64(options.Config.ModelContextLimit)))
	}
	metadata := &RelayPreflightMetadata{ThresholdTokens: threshold}
	if estimatedTokens <= threshold {
		metadata.SkippedReason = "below-threshold"
		return state, metadata
	}
	if options.Preflight.Deps.ApplyRanges == nil {
		// A fold cannot commit without the host lane; skipping avoids summary
		// work that could never change the request.
		metadata.SkippedReason = "apply-seam-missing"
		return state, metadata
	}
	if options.Preflight.Run == nil && options.Preflight.Deps.ExternalSummary == nil &&
		options.Preflight.Deps.ExternalSummaryConfig == nil && options.Preflight.Deps.HTTP == nil {
		// PreflightCompress would otherwise fall back to the real default HTTP
		// doer. Requiring an explicit summary lane keeps the hook offline by
		// default even when an operator turns it on by accident.
		metadata.SkippedReason = "summary-lane-missing"
		return state, metadata
	}

	deps := options.Preflight.Deps
	deps.Core = core
	deps.Config = options.Config
	deps.Session = &PreflightSession{
		ID:       relaySessionID(options.SessionID),
		State:    state,
		Metadata: map[string]any{},
	}
	deps.Protocol = relayPreflightProtocol(protocol)
	deps.Signal = ctx
	deps.Model = decoded.model
	deps.Now = options.Now
	run := options.Preflight.Run
	if run == nil {
		run = PreflightCompress
	}
	result := run(deps, decoded.messages)
	metadata.Ran = true
	metadata.CompressedRanges = result.CompressedRanges
	metadata.SavedTokens = result.SavedTokens
	metadata.FitsWindow = result.FitsWindow
	if result.Failure != nil {
		metadata.FailureKind = string(result.Failure.Kind)
		metadata.FailureDetail = result.Failure.Detail
	}
	next := state
	if deps.Session.State != nil {
		next = deps.Session.State
	}
	return next, metadata
}

// relayNudgeProtocol maps the relay dialect onto the nudge renderer's union.
// NudgeProtocolAnthropic also selects the lane note that keeps the summary in
// the compress tool's content argument.
func relayNudgeProtocol(protocol RelayProtocol) NudgeProtocol {
	switch protocol {
	case RelayProtocolAnthropic:
		return NudgeProtocolAnthropic
	case RelayProtocolOpenAI:
		return NudgeProtocolOpenAI
	case RelayProtocolResponses:
		return NudgeProtocolResponses
	case RelayProtocolGoogle:
		return NudgeProtocolGoogle
	}
	return ""
}

// relayPreflightProtocol maps the relay dialect onto preflight's union.
func relayPreflightProtocol(protocol RelayProtocol) PreflightProtocol {
	switch protocol {
	case RelayProtocolAnthropic:
		return ProtocolAnthropic
	case RelayProtocolOpenAI:
		return ProtocolOpenAI
	case RelayProtocolResponses:
		return ProtocolResponses
	case RelayProtocolGoogle:
		return ProtocolGoogle
	}
	return ProtocolAnthropic
}

func relaySessionID(sessionID string) string {
	if sessionID == "" {
		return "acp-relay"
	}
	return sessionID
}

func relayEstimateTokens(messages []CoreMessage, countTokens TokenCountFn) int {
	total := 0
	for _, message := range messages {
		total += CountMessageTokens(message, countTokens)
	}
	return total
}

func relayModel(body any) string {
	model, _ := wireGetString(body, "model")
	return model
}

func relayMessagesJSON(messages []CoreMessage) (string, error) {
	raw, err := json.Marshal(messages)
	if err != nil {
		return "", fmt.Errorf("acp: encode relay messages: %w", err)
	}
	return string(raw), nil
}

func relayObjectSet(body any, key string, value any) error {
	switch typed := body.(type) {
	case *jsObject:
		typed.set(key, value)
		return nil
	case map[string]any:
		typed[key] = value
		return nil
	}
	return fmt.Errorf("%w: body is not an object", ErrRelayInvalidBody)
}

func cloneRelayState(state *CompressionState) (*CompressionState, error) {
	if state == nil {
		return CreateInitialState(), nil
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return nil, fmt.Errorf("acp: clone relay state: %w", err)
	}
	var clone CompressionState
	if err := json.Unmarshal(raw, &clone); err != nil {
		return nil, fmt.Errorf("acp: clone relay state: %w", err)
	}
	return &clone, nil
}

func (options RelayAdapterOptions) withDefaults() RelayAdapterOptions {
	if options.Config.ModelContextLimit <= 0 {
		options.Config = DefaultConfig(DefaultRelayModelContextLimit, ConfigOverrides{})
	}
	if options.CountTokens == nil {
		options.CountTokens = DefaultCountTokens
	}
	if options.Now == nil {
		options.Now = func() int64 { return time.Now().UnixMilli() }
	}
	if options.RenderTags == "" {
		// Upstream proxy default (src/server/relay.ts: prepared.renderTags ??
		// "text-only"): only text cores carry <acp> tags. Tagging tool-call
		// arguments/results would rewrite payload bytes the provider cached and
		// that a signature may cover.
		options.RenderTags = RenderStrategyTextOnly
	}
	return options
}
