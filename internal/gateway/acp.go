package gateway

// This file wires the relay-side billion-context (acp) adapter into the shared
// request pipeline. It is deliberately fail-open: any load, acquire or
// transform failure forwards the client's original body and skips the legacy
// context-compression lanes for that turn, so enabling acp can never reject a
// request that the original path would have served.
//
// State is keyed by (authenticated org, explicit session header). A blank
// header is a pass-through: the gateway never derives a session from request
// content, because two unrelated conversations must not share compression
// state. Turns for one key are serialized with an in-process per-key lease so
// two concurrent requests cannot last-write-wins each other's state.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acp"
	"github.com/JingxuanC/relay-aggregator/internal/acpstore"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

const (
	// acpDefaultContextLimit mirrors acp.DefaultRelayModelContextLimit. The
	// gateway uses it only when neither config_overrides.model_context_limit nor
	// models[].context_window is set.
	acpDefaultContextLimit = acp.DefaultRelayModelContextLimit
	// acpSaveTimeout bounds one state save. The save is detached from the
	// request context: the upstream already succeeded, and a client disconnect
	// must not leave the state unwritten.
	acpSaveTimeout = 5 * time.Second
)

// acpRuntime is the process-wide ACP wiring built once by NewHandler.
type acpRuntime struct {
	cfg   config.ACPConfig
	store acpstore.Store
	locks *acpSessionLocks
}

func newACPRuntime(cfg config.ACPConfig, store acpstore.Store) (*acpRuntime, error) {
	if store == nil {
		if cfg.Store == config.StorageBackendPostgres {
			return nil, errors.New("gateway: acp.store=postgres requires an injected acpstore.Store")
		}
		store = acpstore.NewMemoryStore()
	}
	return &acpRuntime{cfg: cfg, store: store, locks: newACPSessionLocks()}, nil
}

// acpTurn is one in-flight session turn. The per-key lease is held from Load
// through the post-upstream Save; release is idempotent so every early return
// path can defer it.
type acpTurn struct {
	key        acpstore.SessionKey
	protocol   acp.RelayProtocol
	requestID  string
	model      string
	shadow     bool
	applied    bool
	original   []byte
	body       []byte
	state      *acp.CompressionState
	metadata   acp.RelayMetadata
	lock       func()
	released   bool
	releaseMux sync.Mutex
}

func (turn *acpTurn) release() {
	if turn == nil {
		return
	}
	turn.releaseMux.Lock()
	defer turn.releaseMux.Unlock()
	if turn.released {
		return
	}
	turn.released = true
	if turn.lock != nil {
		turn.lock()
		turn.lock = nil
	}
}

// prepareACPTurn loads the session state and runs TransformRelayBody before the
// gateway's own context-compression block. A blank session header returns
// active=false and leaves the legacy path untouched (pass-through without a
// content fingerprint). Any other failure returns active=true with a nil turn:
// the caller must not run the legacy preflight/nudge lanes, otherwise one
// request could be compressed twice.
func (h *Handler) prepareACPTurn(
	ctx context.Context,
	r *http.Request,
	protocol upstream.Protocol,
	requestID string,
	req *relayRequest,
	modelCfg config.ModelConfig,
	orgID string,
	userID string,
	body []byte,
) (*acpTurn, bool) {
	runtime := h.acp
	if runtime == nil || !runtime.cfg.Enabled {
		return nil, false
	}
	relayProtocol, ok := acpRelayProtocol(protocol)
	if !ok {
		return nil, false
	}
	headerValue := strings.TrimSpace(r.Header.Get(runtime.cfg.SessionHeader))
	if headerValue == "" {
		// No explicit session: pass through untouched. There is no content
		// fingerprint fallback.
		return nil, false
	}

	key, err := acpSessionKey(orgID, userID, headerValue)
	if err != nil {
		h.log(observability.LevelWarn, "acp session header rejected", observability.Fields{
			RequestID: requestID, Model: req.model, Status: "fail_open",
			ErrorCode: "acp_invalid_session", ACPProtocol: string(relayProtocol),
		})
		return nil, true
	}
	release, err := runtime.locks.acquire(ctx, key)
	if err != nil {
		h.log(observability.LevelWarn, "acp session lease unavailable", observability.Fields{
			RequestID: requestID, Model: req.model, Status: "fail_open",
			ErrorCode: "acp_session_busy", ACPProtocol: string(relayProtocol),
		})
		return nil, true
	}
	turn := &acpTurn{
		key:       key,
		protocol:  relayProtocol,
		requestID: requestID,
		model:     req.model,
		shadow:    runtime.cfg.Shadow,
		original:  body,
		lock:      release,
	}

	state, found, err := runtime.store.Load(ctx, key)
	if err != nil {
		h.log(observability.LevelWarn, "acp state load failed", observability.Fields{
			RequestID: requestID, Model: req.model, Status: "fail_open",
			ErrorCode: "acp_store_load_failed", ACPProtocol: string(relayProtocol),
		})
		turn.release()
		return nil, true
	}
	if !found {
		state = *acp.CreateInitialState()
	}

	parsed, ok := acp.ParseWireJSON(string(body))
	if !ok {
		h.log(observability.LevelWarn, "acp body rejected", observability.Fields{
			RequestID: requestID, Model: req.model, Status: "fail_open",
			ErrorCode: "acp_invalid_body", ACPProtocol: string(relayProtocol),
		})
		turn.release()
		return nil, true
	}
	result, err := acp.TransformRelayBody(ctx, relayProtocol, parsed, &state, acp.RelayAdapterOptions{
		Enabled:   true,
		Config:    acp.DefaultConfig(acpContextLimit(modelCfg, runtime.cfg), acpConfigOverrides(runtime.cfg)),
		SessionID: key.SessionID,
	})
	if err != nil {
		h.log(observability.LevelWarn, "acp transform failed", observability.Fields{
			RequestID: requestID, Model: req.model, Status: "fail_open",
			ErrorCode: "acp_transform_failed", ACPProtocol: string(relayProtocol),
		})
		turn.release()
		return nil, true
	}

	turn.state = result.State
	turn.metadata = result.Metadata
	turn.applied = result.Metadata.Applied
	turn.body = body
	if result.Metadata.Applied {
		if transformed := []byte(result.BodyJSON()); len(transformed) > 0 {
			turn.body = transformed
		}
	}
	h.logACPTurn(turn)
	return turn, true
}

// logACPTurn emits the content-free per-turn record. Shadow turns log the
// would-be body hash and byte delta while forwarding the original body; active
// turns log the same fields for the body that is actually forwarded.
func (h *Handler) logACPTurn(turn *acpTurn) {
	if turn == nil {
		return
	}
	fields := observability.Fields{
		RequestID:       turn.requestID,
		Model:           turn.model,
		Status:          "shadow",
		ACPProtocol:     string(turn.protocol),
		ACPShadow:       turn.shadow,
		ACPApplied:      turn.applied,
		ACPTokensBefore: int64(turn.metadata.TokensBefore),
		ACPTokensAfter:  int64(turn.metadata.TokensAfter),
		ACPTokensSaved:  int64(turn.metadata.TokensSaved),
		ACPNudge:        turn.metadata.Nudge,
		ACPBodyHash:     acpBodyHash(turn.body),
		ACPDiffBytes:    int64(len(turn.body) - len(turn.original)),
	}
	if turn.shadow {
		h.log(observability.LevelInfo, "acp_shadow", fields)
		return
	}
	fields.Status = "active"
	h.log(observability.LevelInfo, "acp_active", fields)
}

// finishACPTurn persists the kernel state after the upstream accepted the
// request. Shadow turns never persist: their body was not forwarded, so the
// next real turn must not resume from state the client never saw. A save
// failure is logged and otherwise ignored (fail-open).
func (h *Handler) finishACPTurn(turn *acpTurn, loop loopResult) {
	if turn == nil {
		return
	}
	defer turn.release()
	if turn.shadow || turn.state == nil {
		return
	}
	accepted := loop.Success != nil || loop.Stream != nil
	if !accepted {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), acpSaveTimeout)
	defer cancel()
	if err := h.acp.store.Save(ctx, turn.key, *turn.state, h.acp.cfg.TTL); err != nil {
		h.log(observability.LevelWarn, "acp state save failed", observability.Fields{
			RequestID: turn.requestID, Model: turn.model, Status: "fail_open",
			ErrorCode: "acp_store_save_failed", ACPProtocol: string(turn.protocol),
		})
		return
	}
	h.log(observability.LevelDebug, "acp state saved", observability.Fields{
		RequestID: turn.requestID, Model: turn.model, Status: "saved",
		ACPProtocol: string(turn.protocol),
	})
}

// acpSessionKey binds state to the authenticated console user when the
// platform provides one. A legacy token (or a platform that has not yet bound
// keys to users) has no user id and falls back to the org-scoped legacy bucket
// rather than rejecting the request.
func acpSessionKey(orgID, userID, headerValue string) (acpstore.SessionKey, error) {
	if strings.TrimSpace(userID) != "" {
		return acpstore.KeyFromHeader(orgID, userID, headerValue)
	}
	return acpstore.KeyFromHeaderLegacy(orgID, headerValue)
}

func acpRelayProtocol(protocol upstream.Protocol) (acp.RelayProtocol, bool) {
	switch protocol {
	case upstream.ProtocolChat:
		return acp.RelayProtocolOpenAI, true
	case upstream.ProtocolMessages:
		return acp.RelayProtocolAnthropic, true
	case upstream.ProtocolResponses:
		return acp.RelayProtocolResponses, true
	}
	return "", false
}

func acpContextLimit(modelCfg config.ModelConfig, cfg config.ACPConfig) int {
	if cfg.ConfigOverrides.ModelContextLimit != nil {
		return *cfg.ConfigOverrides.ModelContextLimit
	}
	if modelCfg.ContextWindow > 0 {
		return int(modelCfg.ContextWindow)
	}
	return acpDefaultContextLimit
}

// acpConfigOverrides maps the validated YAML subset onto acp.ConfigOverrides.
// Nil fields mean "keep acp.DefaultConfig".
func acpConfigOverrides(cfg config.ACPConfig) acp.ConfigOverrides {
	overrides := acp.ConfigOverrides{}
	in := cfg.ConfigOverrides
	if in.TiersEnabled != nil || in.Tier2Trigger != nil || in.Tier3Trigger != nil {
		tiers := acp.TierConfigOverrides{
			Enabled:      in.TiersEnabled,
			Tier2Trigger: in.Tier2Trigger,
			Tier3Trigger: in.Tier3Trigger,
		}
		overrides.Tiers = &tiers
	}
	overrides.PromotionThreshold = in.PromotionThreshold
	overrides.PreserveRecentMessages = in.PreserveRecentMessages
	overrides.PreserveRecentTokens = in.PreserveRecentTokens
	overrides.ModelContextLimit = in.ModelContextLimit
	return overrides
}

func acpBodyHash(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// acpSessionLocks serializes turns per SessionKey. Entries are reference
// counted and removed when the last waiter/turn leaves, so the map is bounded
// by in-flight sessions rather than by every session ever seen.
type acpSessionLocks struct {
	mu      sync.Mutex
	entries map[acpstore.SessionKey]*acpSessionLock
}

type acpSessionLock struct {
	token chan struct{}
	refs  int
}

func newACPSessionLocks() *acpSessionLocks {
	return &acpSessionLocks{entries: make(map[acpstore.SessionKey]*acpSessionLock)}
}

// acquire blocks until the key's lease is available or ctx ends. The returned
// function is idempotent-safe only when called once; acpTurn.release guards
// that.
func (locks *acpSessionLocks) acquire(ctx context.Context, key acpstore.SessionKey) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	locks.mu.Lock()
	entry := locks.entries[key]
	if entry == nil {
		entry = &acpSessionLock{token: make(chan struct{}, 1)}
		locks.entries[key] = entry
	}
	entry.refs++
	locks.mu.Unlock()

	unref := func() {
		locks.mu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(locks.entries, key)
		}
		locks.mu.Unlock()
	}

	select {
	case entry.token <- struct{}{}:
		return func() {
			<-entry.token
			unref()
		}, nil
	case <-ctx.Done():
		unref()
		return nil, ctx.Err()
	}
}

// Len reports the number of live lease entries. Tests only.
func (locks *acpSessionLocks) Len() int {
	locks.mu.Lock()
	defer locks.mu.Unlock()
	return len(locks.entries)
}
