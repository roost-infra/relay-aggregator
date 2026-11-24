package gateway_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acpstore"
	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/context/session"
	contextstore "github.com/JingxuanC/relay-aggregator/internal/context/store"
	"github.com/JingxuanC/relay-aggregator/internal/gateway"
	"github.com/JingxuanC/relay-aggregator/internal/memory"
	platformmock "github.com/JingxuanC/relay-aggregator/internal/mock/platform"
	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	"github.com/JingxuanC/relay-aggregator/internal/tools"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

const (
	testAPIKey  = "sk-test-key"
	testSubject = "subject-1"
)

// harnessOptions customises the end-to-end harness before the stack is built.
type harnessOptions struct {
	// mutateConfig runs after the mock server URLs are written into the
	// configuration and before the catalog/handler are built.
	mutateConfig func(*config.Config)
	// breakUpstreams replaces the base URL of the indexed upstream with a
	// closed loopback port, producing a connection-refused pre-connect failure.
	breakUpstreams map[int]bool
	// noWorker disables the local outbox worker so a test can simulate a crash
	// and restart explicitly.
	noWorker bool
	// contextConfig, when non-nil, installs a context-compression engine on the
	// handler. Nil keeps the gateway's original path.
	contextConfig *engine.ContextCompressionConfig
	// contextStore, when non-nil, replaces the context-compression engine's
	// session store. Tests use it to observe whether the legacy engine was
	// called at all. Nil keeps the in-memory default.
	contextStore session.Store
	// upstreamHandler, when non-nil, replaces every mock upstream handler. It
	// lets a test inspect and answer the exact upstream requests the relay
	// makes (for example the preflight summary call) while keeping the rest of
	// the harness unchanged.
	upstreamHandler http.Handler
	// toolsRegistry, when non-nil, installs the Roost tool registry on the
	// handler. Nil keeps the gateway's original path.
	toolsRegistry *tools.Registry
	// logger, when non-nil, replaces the no-op logger so a test can inspect the
	// allowlisted log stream.
	logger observability.Logger
	// memoryClient, when non-nil, installs the optional causal-memory adapter.
	memoryClient *memory.Client
	relayControl interface {
		RelayPreferences(context.Context, string, string) (billing.RelayPreferenceSet, error)
		PersonalMemory(context.Context, billing.PersonalMemoryCall) ([]billing.PersonalMemory, error)
	}
	// acpStore, when non-nil, installs the optional relay-side billion-context
	// state store on the handler. acp.enabled still gates all behavior.
	acpStore acpstore.Store
}

type harness struct {
	t *testing.T

	cfg      *config.Config
	platform *platformmock.Platform

	upstreams       []*upstreammock.Upstream
	upstreamServers []*httptest.Server
	platformServer  *httptest.Server

	store          *usage.MemoryStore
	tracker        upstream.HealthTracker
	catalog        upstream.Catalog
	platformClient billing.PlatformClient
	service        billing.Service
	recorder       *recordingBilling
	contextEngine  *engine.Engine
	handler        *gateway.Handler
	server         *httptest.Server
	client         *http.Client

	workerCancel context.CancelFunc
}

// recordingBilling records SettlePlan values while delegating to the real
// billing service. It lets tests assert the exact usage the gateway settles.
type recordingBilling struct {
	billing.Service
	mu      sync.Mutex
	settles []billing.SettlePlan
}

func (r *recordingBilling) Settle(ctx context.Context, plan billing.SettlePlan) (billing.SettleOutcome, error) {
	r.mu.Lock()
	r.settles = append(r.settles, plan)
	r.mu.Unlock()
	return r.Service.Settle(ctx, plan)
}

func (r *recordingBilling) settlePlans() []billing.SettlePlan {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]billing.SettlePlan(nil), r.settles...)
}

func newHarness(t *testing.T, opts harnessOptions) *harness {
	t.Helper()
	cfg, err := config.LoadFile(filepath.Join("..", "..", "configs", "aggregator.example.yaml"))
	if err != nil {
		t.Fatalf("load example config: %v", err)
	}
	cfg.Storage.Backend = config.StorageBackendMemory
	cfg.Storage.PostgresDSNSecretRef = ""
	cfg.Platform.AuthTimeout = 100 * time.Millisecond
	cfg.Platform.BillingTimeout = 300 * time.Millisecond
	cfg.Routing.MaxAttempts = 2

	h := &harness{t: t, cfg: cfg}

	pool := x509.NewCertPool()
	h.platform = platformmock.New(platformmock.Options{
		Keys: map[string]platformmock.Credentials{
			testAPIKey: {
				SubjectRef:   testSubject,
				BalanceMinor: 10_000_000,
				Currency:     "CREDIT",
			},
		},
		TimeoutDelay: 200 * time.Millisecond,
	})
	h.platformServer = httptest.NewTLSServer(h.platform.Handler())
	pool.AddCert(h.platformServer.Certificate())
	cfg.Platform.BaseURL = h.platformServer.URL

	closedAddr := closedLoopbackAddr(t)
	for i := range cfg.Upstreams {
		mock := upstreammock.New(upstreammock.Options{
			Model: "placeholder-chat",
			DefaultScenario: upstreammock.Scenario{
				Mode:         upstreammock.ModeSuccess,
				HTTPStatus:   http.StatusOK,
				Content:      "e2e upstream response",
				InputTokens:  1000,
				OutputTokens: 500,
			},
		})
		handler := http.Handler(mock.Handler())
		if opts.upstreamHandler != nil {
			handler = opts.upstreamHandler
		}
		server := httptest.NewTLSServer(handler)
		pool.AddCert(server.Certificate())
		h.upstreams = append(h.upstreams, mock)
		h.upstreamServers = append(h.upstreamServers, server)
		baseURL := server.URL + "/v1"
		if opts.breakUpstreams[i] {
			baseURL = "https://" + closedAddr
		}
		cfg.Upstreams[i].BaseURL = baseURL
		cfg.Upstreams[i].HealthCheck.Enabled = false
	}
	if opts.mutateConfig != nil {
		opts.mutateConfig(cfg)
	}

	h.store = usage.NewMemoryStore()
	catalog, err := upstream.NewCatalog(cfg)
	if err != nil {
		t.Fatalf("new catalog: %v", err)
	}
	h.catalog = catalog
	ids := make([]string, 0, len(cfg.Upstreams))
	for _, up := range cfg.Upstreams {
		ids = append(ids, up.ID)
	}
	h.tracker = upstream.NewHealthTracker(cfg.Routing.CircuitBreaker, ids, clock.Real{})

	platformClient, err := billing.NewPlatformClient(cfg.Platform,
		billing.WithPlatformHTTPClient(&http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
			RootCAs:    pool,
			MinVersion: tls.VersionTLS12,
		}}}),
	)
	if err != nil {
		t.Fatalf("new platform client: %v", err)
	}
	logger := observability.NewNopLogger()
	if opts.logger != nil {
		logger = opts.logger
	}
	metrics := observability.NewNopMetrics()
	upstreamClient, err := upstream.NewHTTPClient(cfg, h.catalog, h.tracker,
		staticSecretResolver{}, logger, metrics,
		upstream.WithIPPolicy(allowAllPolicy{}),
		upstream.WithTLSConfig(&tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}),
	)
	if err != nil {
		t.Fatalf("new upstream client: %v", err)
	}
	service, err := billing.NewService(billing.ServiceDeps{
		Store:           h.store,
		Platform:        platformClient,
		Clock:           clock.Real{},
		Logger:          logger,
		Metrics:         metrics,
		ReservationTTL:  cfg.Billing.ReservationTTL,
		OutboxRetryBase: cfg.Routing.BackoffInitial,
		OutboxRetryMax:  cfg.Routing.BackoffMax,
	})
	if err != nil {
		t.Fatalf("new billing service: %v", err)
	}
	h.platformClient = platformClient
	h.service = service
	h.recorder = &recordingBilling{Service: service}
	if opts.contextConfig != nil {
		contextStore := session.Store(contextstore.NewMemory())
		if opts.contextStore != nil {
			contextStore = opts.contextStore
		}
		contextEngine, engineErr := engine.New(engine.Deps{
			Config: *opts.contextConfig,
			Store:  contextStore,
		})
		if engineErr != nil {
			t.Fatalf("new context engine: %v", engineErr)
		}
		h.contextEngine = contextEngine
	}
	handler, err := gateway.NewHandler(gateway.Deps{
		Config:             cfg,
		Catalog:            h.catalog,
		Health:             h.tracker,
		Router:             router.NewDecider(),
		Upstreams:          upstreamClient,
		Billing:            h.recorder,
		Store:              h.store,
		Logger:             logger,
		Metrics:            metrics,
		Clock:              clock.Real{},
		ContextCompression: h.contextEngine,
		Tools:              opts.toolsRegistry,
		Memory:             opts.memoryClient,
		RelayControl:       opts.relayControl,
		ACPStore:           opts.acpStore,
	})
	if err != nil {
		t.Fatalf("new handler: %v", err)
	}
	h.handler = handler
	h.server = httptest.NewServer(handler)
	h.client = h.server.Client()

	if !opts.noWorker {
		workerCtx, cancel := context.WithCancel(context.Background())
		h.workerCancel = cancel
		go h.runOutboxWorker(workerCtx)
	}

	t.Cleanup(func() {
		if h.workerCancel != nil {
			h.workerCancel()
		}
		h.server.Close()
		for _, server := range h.upstreamServers {
			server.Close()
		}
		h.platformServer.Close()
	})
	return h
}

func (h *harness) runOutboxWorker(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for {
				count, err := h.service.ProcessOutbox(ctx, 50)
				if errors.Is(err, billing.ErrOutboxDrained) {
					break
				}
				if err != nil || count == 0 {
					break
				}
			}
		}
	}
}

func (h *harness) chat(body string, headers map[string]string) (*http.Response, []byte) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.server.URL+"/v1/chat/completions", bytes.NewBufferString(body))
	if err != nil {
		h.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("do request: %v", err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		h.t.Fatalf("read response: %v", err)
	}
	return resp, data
}

func (h *harness) requestRecord(t *testing.T, requestID string) usage.Request {
	t.Helper()
	record, ok, err := h.store.GetRequest(context.Background(), requestID)
	if err != nil {
		t.Fatalf("get request: %v", err)
	}
	if !ok {
		t.Fatalf("request %s not found", requestID)
	}
	return record
}

func (h *harness) attempts(t *testing.T, requestID string) []usage.Attempt {
	t.Helper()
	attempts, err := h.store.ListAttempts(context.Background(), requestID)
	if err != nil {
		t.Fatalf("list attempts: %v", err)
	}
	return attempts
}

func (h *harness) waitFor(description string, timeout time.Duration, condition func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s", description)
}

func parseErrorCode(t *testing.T, body []byte) string {
	t.Helper()
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode error body %q: %v", body, err)
	}
	return payload.Error.Code
}

func chatRequestBody(maxTokens int) string {
	return fmt.Sprintf(`{"model":"placeholder-chat","max_tokens":%d,"messages":[{"role":"user","content":"hello"}]}`, maxTokens)
}

func closedLoopbackAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	return addr
}

type allowAllPolicy struct{}

func (allowAllPolicy) CheckIP(net.IP) error { return nil }

type staticSecretResolver struct{}

func (staticSecretResolver) Resolve(string) (string, error) { return "sk-upstream-test", nil }
