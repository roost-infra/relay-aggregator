package gateway

import (
	"context"
	"net/http"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acpstore"
	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/cacheid"
	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/memory"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	"github.com/JingxuanC/relay-aggregator/internal/summary"
	"github.com/JingxuanC/relay-aggregator/internal/tools"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// Deps are the handler dependencies. They are wired once at process start.
type Deps struct {
	Config       *config.Config
	Catalog      upstream.Catalog
	Health       upstream.HealthTracker
	Router       router.Decider
	Upstreams    upstream.Client
	Billing      billing.Service
	RelayControl relayControl
	Store        usage.Store
	Logger       observability.Logger
	Metrics      observability.Metrics
	Clock        clock.Clock
	// ContextCompression is optional. A nil (or disabled) engine keeps the
	// gateway's original byte-for-byte path.
	ContextCompression *engine.Engine
	// Tools is optional. A nil or disabled registry keeps the gateway's
	// original byte-for-byte path and never injects a tool definition.
	Tools *tools.Registry
	// Memory is optional. A nil client (or memory.enabled=false) keeps the
	// gateway's original byte-for-byte path and never contacts the memory
	// service.
	Memory *memory.Client
	// ACPStore is optional. When acp.enabled=true and acp.store=memory (the
	// default) a nil store is replaced with an in-memory store. acp.store=
	// postgres requires the process to inject a Postgres-backed store here.
	ACPStore acpstore.Store
}

// Handler serves the downstream OpenAI-compatible API.
type Handler struct {
	deps          Deps
	configVersion string
	routes        http.Handler
	global        chan struct{}
	subjects      *subjectLimiter
	// summaryProvider is the optional external provider for preflight summary
	// calls. Nil means the lane uses the main upstream (or fails open when the
	// configuration requires an external provider that could not be built).
	summaryProvider *summary.Provider
	// acp is non-nil only when acp.enabled=true. It owns session state, the
	// per-key turn lease and the transform adapter.
	acp *acpRuntime
	// cacheResolver is the anonymous content-prefix fallback for analytics
	// session attribution. Nil when cache_identity.anonymous_session=false.
	cacheResolver *cacheid.SessionResolver
}

// NewHandler validates dependencies and builds the handler.
func NewHandler(deps Deps) (*Handler, error) {
	if deps.Config == nil {
		return nil, errDeps("config")
	}
	if deps.Catalog == nil {
		return nil, errDeps("upstream catalog")
	}
	if deps.Health == nil {
		return nil, errDeps("health tracker")
	}
	if deps.Router == nil {
		return nil, errDeps("router")
	}
	if deps.Upstreams == nil {
		return nil, errDeps("upstream client")
	}
	if deps.Billing == nil {
		return nil, errDeps("billing service")
	}
	if deps.Store == nil {
		return nil, errDeps("usage store")
	}
	if deps.Clock == nil {
		deps.Clock = clock.Real{}
	}
	checksum, err := deps.Config.Checksum()
	if err != nil {
		return nil, err
	}
	maxInFlight := deps.Config.Server.MaxInFlight
	if maxInFlight < 1 {
		maxInFlight = 1
	}
	h := &Handler{
		deps:          deps,
		configVersion: checksum,
		global:        make(chan struct{}, maxInFlight),
		subjects:      newSubjectLimiter(deps.Config.Server.MaxInFlightPerSubject),
	}
	h.summaryProvider = h.buildSummaryProvider()
	if deps.Config.CacheIdentity.AnonymousSession {
		// The chain store is process-local and LRU-bounded on purpose: this
		// fallback only attributes analytics, never compression state.
		h.cacheResolver = cacheid.NewSessionResolver(nil, cacheid.DefaultSessionChainTTL)
	}
	if deps.Config.ACP.Enabled {
		runtime, err := newACPRuntime(deps.Config.ACP, deps.ACPStore)
		if err != nil {
			return nil, err
		}
		h.acp = runtime
	}
	h.routes = h.buildRoutes()
	return h, nil
}

// buildSummaryProvider builds the optional external summary provider from the
// engine's resolved preflight policy. A construction failure disables the
// external lane (logged content-free): the request path then fails open or
// falls back to the main upstream per fallback_to_main.
func (h *Handler) buildSummaryProvider() *summary.Provider {
	if h.deps.ContextCompression == nil {
		return nil
	}
	policy := h.deps.ContextCompression.PreflightConfig()
	provider := policy.SummaryProvider
	if !policy.Enabled || !provider.Enabled {
		return nil
	}
	scale := h.deps.Config.Billing.MinorUnitScale
	built, err := summary.New(summary.Config{
		Protocol:       provider.Protocol,
		BaseURL:        provider.BaseURL,
		Model:          provider.Model,
		APIKeyEnv:      provider.APIKeyEnv,
		Timeout:        provider.Timeout,
		MinorUnitScale: scale,
		Price: summary.Price{
			Currency:            provider.Price.Currency,
			InputPerMillion:     provider.Price.InputPerMillion,
			OutputPerMillion:    provider.Price.OutputPerMillion,
			CacheReadPerMillion: provider.Price.CacheReadPerMillion,
		},
	})
	if err != nil {
		h.log(observability.LevelWarn, "external summary provider disabled", observability.Fields{
			Status:            "disabled",
			ErrorCode:         summary.ErrorCodeConfigInvalid,
			CompressionStatus: "preflight",
		})
		return nil
	}
	return built
}

func errDeps(name string) error {
	return &depsError{name: name}
}

type depsError struct{ name string }

func (e *depsError) Error() string { return "gateway: missing dependency: " + e.name }

func (h *Handler) buildRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", h.handleChat)
	mux.HandleFunc("POST /v1/messages", h.handleMessages)
	mux.HandleFunc("POST /v1/messages/count_tokens", h.handleCountTokens)
	mux.HandleFunc("POST /v1/responses", h.handleResponses)
	mux.HandleFunc("GET /v1/models", h.handleModels)
	mux.HandleFunc("GET /v1/models/{model}", h.handleModel)
	mux.HandleFunc("GET /healthz", h.handleHealthz)
	mux.HandleFunc("GET /readyz", h.handleReadyz)
	mux.HandleFunc("/", h.handleNotFound)
	return mux
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.routes.ServeHTTP(w, r)
}

// ConfigVersion returns the checksum of the configuration bound to this
// handler.
func (h *Handler) ConfigVersion() string { return h.configVersion }

func (h *Handler) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"status":         "ready",
		"config_version": h.configVersion,
	})
}

func (h *Handler) handleNotFound(w http.ResponseWriter, _ *http.Request) {
	writeAPIError(w, apiError{status: http.StatusNotFound, code: CodeNotFound, message: "no such endpoint"})
}

// now returns the handler clock time.
func (h *Handler) now() time.Time { return h.deps.Clock.Now() }

// log emits one allowlisted log record. A nil logger is tolerated so that
// lightweight tests can omit it.
func (h *Handler) log(level observability.Level, msg string, fields observability.Fields) {
	if h.deps.Logger == nil {
		return
	}
	h.deps.Logger.Log(context.Background(), level, msg, fields)
}

func (h *Handler) logRequest(fields observability.Fields) {
	h.log(observability.LevelInfo, "request", fields)
}

func (h *Handler) metrics() observability.Metrics {
	if h.deps.Metrics == nil {
		return nil
	}
	return h.deps.Metrics
}
