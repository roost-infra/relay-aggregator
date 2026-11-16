package gateway

import (
	"context"
	"net/http"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

// Deps are the handler dependencies. They are wired once at process start.
type Deps struct {
	Config    *config.Config
	Catalog   upstream.Catalog
	Health    upstream.HealthTracker
	Router    router.Decider
	Upstreams upstream.Client
	Billing   billing.Service
	Store     usage.Store
	Logger    observability.Logger
	Metrics   observability.Metrics
	Clock     clock.Clock
}

// Handler serves the downstream OpenAI-compatible API.
type Handler struct {
	deps          Deps
	configVersion string
	routes        http.Handler
	global        chan struct{}
	subjects      *subjectLimiter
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
	h.routes = h.buildRoutes()
	return h, nil
}

func errDeps(name string) error {
	return &depsError{name: name}
}

type depsError struct{ name string }

func (e *depsError) Error() string { return "gateway: missing dependency: " + e.name }

func (h *Handler) buildRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", h.handleChat)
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
