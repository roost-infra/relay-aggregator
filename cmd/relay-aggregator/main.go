// Command relay-aggregator is the relay-aggregator process.
//
// It has two modes:
//   - normal: load a real configuration, connect to the (proposed) Kamer
//     platform and upstreams, and serve the OpenAI-compatible relay API.
//   - --simulate: start in-process mock platform/upstreams and a memory store so
//     the end-to-end pipeline can be demonstrated locally without any real
//     network dependency. Simulation mode must never be pointed at a real
//     platform or upstream.
//
// The process does not create users, balances or a second ledger. Billing state
// here is local settlement state; the platform remains the balance truth.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/acpstore"
	"github.com/JingxuanC/relay-aggregator/internal/billing"
	"github.com/JingxuanC/relay-aggregator/internal/clock"
	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/context/engine"
	"github.com/JingxuanC/relay-aggregator/internal/gateway"
	"github.com/JingxuanC/relay-aggregator/internal/memory"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
	"github.com/JingxuanC/relay-aggregator/internal/router"
	storagepostgres "github.com/JingxuanC/relay-aggregator/internal/storage/postgres"
	"github.com/JingxuanC/relay-aggregator/internal/tools"
	"github.com/JingxuanC/relay-aggregator/internal/tools/deepseek"
	"github.com/JingxuanC/relay-aggregator/internal/upstream"
	"github.com/JingxuanC/relay-aggregator/internal/usage"
)

type options struct {
	configPath             string
	simulate               bool
	mockPlatform           bool
	allowLoopbackUpstreams bool
	listen                 string
	logLevel               string
	storage                string
	mockCurrency           string
	mockBalance            int64
}

func main() {
	opts := parseFlags()
	if err := run(opts); err != nil {
		fmt.Fprintln(os.Stderr, "relay-aggregator:", err)
		os.Exit(1)
	}
}

func parseFlags() options {
	var opts options
	flag.StringVar(&opts.configPath, "config", "configs/aggregator.example.yaml", "path to the YAML configuration")
	flag.BoolVar(&opts.simulate, "simulate", false, "run with in-process mock platform/upstreams and an in-memory store (never use in production)")
	flag.BoolVar(&opts.mockPlatform, "mock-platform", false, "use the in-process mock billing platform but the real configured upstreams (local integration only)")
	flag.BoolVar(&opts.allowLoopbackUpstreams, "allow-loopback-upstreams", false, "local only: allow 127.0.0.1/::1 upstreams when RELAY_ALLOW_LOOPBACK_UPSTREAMS=1 and listen is loopback; still rejects private and metadata addresses")
	flag.StringVar(&opts.listen, "listen", "", "override server.listen from the configuration")
	flag.StringVar(&opts.logLevel, "log-level", "info", "log level: debug, info, warn or error")
	flag.StringVar(&opts.storage, "storage", "", "override storage.backend: memory or postgres")
	flag.StringVar(&opts.mockCurrency, "mock-currency", "USD", "currency reported by -mock-platform")
	flag.Int64Var(&opts.mockBalance, "mock-balance-minor", 100_000_000, "balance in minor units for the mock platform user")
	flag.Parse()
	return opts
}

func run(opts options) error {
	if opts.simulate && opts.mockPlatform {
		return errors.New("relay-aggregator: -simulate and -mock-platform are mutually exclusive")
	}
	if opts.simulate && opts.allowLoopbackUpstreams {
		return errors.New("relay-aggregator: -simulate already uses in-process upstreams; -allow-loopback-upstreams is for a real local upstream")
	}
	if opts.allowLoopbackUpstreams {
		if os.Getenv("RELAY_ALLOW_LOOPBACK_UPSTREAMS") != "1" {
			return errors.New("relay-aggregator: -allow-loopback-upstreams requires RELAY_ALLOW_LOOPBACK_UPSTREAMS=1")
		}
	}
	cfg, err := config.LoadFile(opts.configPath)
	if err != nil {
		return err
	}
	if opts.listen != "" {
		cfg.Server.Listen = opts.listen
	}
	if opts.storage != "" {
		switch opts.storage {
		case config.StorageBackendMemory, config.StorageBackendPostgres:
			cfg.Storage.Backend = opts.storage
		default:
			return fmt.Errorf("relay-aggregator: -storage must be %q or %q", config.StorageBackendMemory, config.StorageBackendPostgres)
		}
	}

	logger := observability.NewLogger(observability.Options{
		Writer:   os.Stderr,
		MinLevel: parseLevel(opts.logLevel),
	})
	metrics := observability.NewRegistry()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	stackOpts := stackOptions{}
	var sim *simulation
	var mockBill *mockBilling
	if opts.simulate {
		sim, err = startSimulation(cfg)
		if err != nil {
			return err
		}
		defer sim.Close()
		stackOpts.platformTLS = simulationTLSConfig()
		stackOpts.simulateUpstreams = true
		fmt.Println("WARNING: simulation mode. In-process mock platform and upstreams are used; no real platform or upstream is contacted.")
		fmt.Printf("simulation API key: %s (subject subject-demo, balance 1000000000 CREDIT)\n", simulationAPIKey)
		fmt.Printf("listening on %s\n", cfg.Server.Listen)
		fmt.Println("example:")
		fmt.Printf("  curl -sS http://%s/v1/chat/completions -H 'Authorization: Bearer %s' -H 'Content-Type: application/json' -d '{\"model\":\"placeholder-chat\",\"max_tokens\":64,\"messages\":[{\"role\":\"user\",\"content\":\"hello\"}]}'\n", cfg.Server.Listen, simulationAPIKey)
	} else if opts.mockPlatform {
		mockBill, err = startMockBilling(cfg, opts.mockCurrency, opts.mockBalance)
		if err != nil {
			return err
		}
		defer mockBill.Close()
		stackOpts.platformTLS = mockBill.tls
		fmt.Println("WARNING: mock billing platform mode. Downstream auth/reserve/settle use an in-process mock; upstreams are the real configured stations.")
		fmt.Printf("mock API key: %s (subject mock-user, balance %d minor, currency %s)\n", mockDownstreamAPIKey, opts.mockBalance, opts.mockCurrency)
		fmt.Printf("listening on %s\n", cfg.Server.Listen)
	}
	if opts.allowLoopbackUpstreams {
		stackOpts.allowLoopbackUpstreams = true
		fmt.Println("WARNING: loopback upstream dials are enabled. Private and metadata addresses stay blocked. Do not use this outside a local acceptance run.")
	}

	closers, err := buildStack(ctx, cfg, logger, metrics, stackOpts)
	if err != nil {
		return err
	}
	defer closers.closeAll()

	handler, err := gateway.NewHandler(closers.deps)
	if err != nil {
		return err
	}

	version := handler.ConfigVersion()
	logger.Log(ctx, observability.LevelInfo, "configuration loaded", observability.Fields{
		ConfigVersion: version,
		Status:        "ready",
	})

	stopWorkers := make(chan struct{})
	defer close(stopWorkers)
	go runOutboxWorker(ctx, closers.billing, metrics, logger)
	go gateway.NewHealthChecker(
		cfg, closers.catalog, closers.health, closers.upstreamClient, closers.store,
		logger, metrics, clock.Real{},
	).Run(ctx)

	server := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          nil,
	}
	metricsServer := startMetricsServer(cfg.Server.MetricsListen, metrics)

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.ListenAndServe()
	}()
	logger.Log(ctx, observability.LevelInfo, "server listening", observability.Fields{Status: "listening"})

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		if metricsServer != nil {
			_ = metricsServer.Shutdown(shutdownCtx)
		}
		logger.Log(context.Background(), observability.LevelInfo, "server stopped", observability.Fields{Status: "stopped"})
		return nil
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func parseLevel(value string) observability.Level {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "debug":
		return observability.LevelDebug
	case "warn", "warning":
		return observability.LevelWarn
	case "error":
		return observability.LevelError
	default:
		return observability.LevelInfo
	}
}

// stack is the fully wired dependency set plus the resources that need closing.
type stack struct {
	deps           gateway.Deps
	store          usage.Store
	billing        billing.Service
	catalog        upstream.Catalog
	health         upstream.HealthTracker
	upstreamClient upstream.Client
	logger         observability.Logger
	metrics        observability.Metrics
	contextEngine  *engine.Engine
	tools          *tools.Registry
	memoryClient   *memory.Client
	acpStore       acpstore.Store
	closeFns       []func()
}

func listenIsLoopback(listen string) bool {
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		host = listen
	}
	host = strings.Trim(host, "[]")
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	}
}

func (s *stack) closeAll() {
	for i := len(s.closeFns) - 1; i >= 0; i-- {
		s.closeFns[i]()
	}
}

// stackOptions selects the local integration overrides. Zero value means the
// production wiring: real platform, real upstreams, configured storage.
type stackOptions struct {
	// platformTLS trusts the in-process mock platform TLS certificate.
	platformTLS *tls.Config
	// simulateUpstreams points at in-process mock upstreams (simulate mode only).
	simulateUpstreams bool
	// allowLoopbackUpstreams permits 127.0.0.1/::1 upstream dials. It is set
	// only after the process checked RELAY_ALLOW_LOOPBACK_UPSTREAMS=1.
	allowLoopbackUpstreams bool
}

func buildStack(ctx context.Context, cfg *config.Config, logger observability.Logger, metrics observability.Metrics, opts stackOptions) (*stack, error) {
	s := &stack{logger: logger, metrics: metrics}

	// Storage.
	switch cfg.Storage.Backend {
	case config.StorageBackendMemory:
		if !opts.simulateUpstreams {
			fmt.Fprintln(os.Stderr, "WARNING: storage.backend=memory is simulation-only; state does not survive a restart")
		}
		s.store = usage.NewMemoryStore()
	case config.StorageBackendPostgres:
		dsn, err := resolveEnvironmentSecret(cfg.Storage.PostgresDSNSecretRef)
		if err != nil {
			return nil, fmt.Errorf("storage: %w", err)
		}
		pgStore, err := storagepostgres.New(ctx, dsn)
		if err != nil {
			return nil, err
		}
		if err := pgStore.Migrate(ctx); err != nil {
			pgStore.Close()
			return nil, fmt.Errorf("storage: migrate: %w", err)
		}
		s.store = pgStore
		s.closeFns = append(s.closeFns, pgStore.Close)
	default:
		return nil, fmt.Errorf("storage: unsupported backend %q", cfg.Storage.Backend)
	}

	// Platform adapter.
	platformOpts := []billing.PlatformClientOption{
		billing.WithPlatformLogger(logger),
		billing.WithPlatformMetrics(metrics),
	}
	if tc := opts.platformTLS; tc != nil {
		platformOpts = append(platformOpts, billing.WithPlatformHTTPClient(&http.Client{
			Transport: &http.Transport{TLSClientConfig: tc},
		}))
	}
	if ref := cfg.Platform.ServiceTokenSecretRef; ref != "" {
		token, err := resolveEnvironmentSecret(ref)
		if err != nil {
			return nil, err
		}
		service := cfg.Platform.ServiceName
		if service == "" {
			service = "relay"
		}
		platformOpts = append(platformOpts, billing.WithPlatformServiceAuth(service, token))
	}
	platformClient, err := billing.NewPlatformClient(cfg.Platform, platformOpts...)
	if err != nil {
		return nil, err
	}

	// Upstream catalog, health and client.
	catalog, err := upstream.NewCatalog(cfg)
	if err != nil {
		return nil, err
	}
	s.catalog = catalog
	ids := make([]string, 0, len(cfg.Upstreams))
	for _, up := range cfg.Upstreams {
		ids = append(ids, up.ID)
	}
	s.health = upstream.NewHealthTracker(cfg.Routing.CircuitBreaker, ids, clock.Real{})

	var secretResolver upstream.SecretResolver = environmentSecretResolver{}
	var clientOpts []upstream.Option
	if opts.simulateUpstreams {
		secretResolver = staticSecretResolver{value: "sk-simulated-upstream"}
		clientOpts = append(clientOpts, upstream.WithIPPolicy(allowLoopbackPolicy{}))
		if sim := simulationTLSConfig(); sim != nil {
			clientOpts = append(clientOpts, upstream.WithTLSConfig(sim))
		}
	} else if opts.allowLoopbackUpstreams {
		if !listenIsLoopback(cfg.Server.Listen) {
			return nil, errors.New("relay-aggregator: -allow-loopback-upstreams requires a loopback server.listen")
		}
		clientOpts = append(clientOpts, upstream.WithIPPolicy(upstream.NewLoopbackDevPolicy()))
		logger.Log(ctx, observability.LevelWarn, "loopback upstreams enabled for local acceptance", observability.Fields{
			Status: "local_loopback_upstreams",
		})
	}
	upstreamClient, err := upstream.NewHTTPClient(cfg, catalog, s.health, secretResolver, logger, metrics, clientOpts...)
	if err != nil {
		return nil, err
	}
	s.upstreamClient = upstreamClient

	// Billing service.
	billingService, err := billing.NewService(billing.ServiceDeps{
		Store:           s.store,
		Platform:        platformClient,
		Clock:           clock.Real{},
		Logger:          logger,
		Metrics:         metrics,
		ReservationTTL:  cfg.Billing.ReservationTTL,
		OutboxRetryBase: cfg.Routing.BackoffInitial,
		OutboxRetryMax:  cfg.Routing.BackoffMax,
	})
	if err != nil {
		return nil, err
	}
	s.billing = billingService

	userPreferences := cfg.Platform.RelayPreferences && opts.platformTLS == nil
	s.initContextCompression(ctx, cfg, userPreferences, logger)
	// Memory is wired before tools so the model-decided memory provider can be
	// registered in the same tool registry as the other providers.
	s.initMemory(ctx, cfg, logger)
	s.initTools(ctx, cfg, logger)
	s.initACPStore(ctx, cfg, logger)

	s.deps = gateway.Deps{
		Config:    cfg,
		Catalog:   catalog,
		Health:    s.health,
		Router:    router.NewDecider(),
		Upstreams: upstreamClient,
		Billing:   billing.WithInternalBilling(billingService),
		Store:     s.store,
		Logger:    logger,
		Metrics:   metrics,
		Clock:     clock.Real{},
		ACPStore:  s.acpStore,
	}
	if userPreferences {
		s.deps.RelayControl = platformClient
	}
	s.deps.ContextCompression = s.contextEngine
	s.deps.Tools = s.tools
	s.deps.Memory = s.memoryClient
	return s, nil
}

// initACPStore wires the optional relay-side billion-context state store. The
// section is default-off; when enabled with store=memory no external
// dependency is touched. A requested Postgres store that cannot be resolved
// falls back to the in-process store with a warning rather than failing
// startup: ACP is additive and every request path remains fail-open.
func (s *stack) initACPStore(ctx context.Context, cfg *config.Config, logger observability.Logger) {
	if !cfg.ACP.Enabled {
		return
	}
	if cfg.ACP.Store == config.StorageBackendMemory {
		s.acpStore = acpstore.NewMemoryStore()
		logger.Log(ctx, observability.LevelInfo, "acp state store ready", observability.Fields{
			Status: "acp_store_memory", Result: cfg.ACP.Store,
		})
		return
	}
	ref := cfg.ACPPostgresDSNSecretRef()
	if ref == "" {
		s.acpStore = acpstore.NewMemoryStore()
		logger.Log(ctx, observability.LevelWarn, "acp postgres disabled: no DSN reference", observability.Fields{
			Status: "acp_store_memory", ErrorCode: "acp_dsn_unavailable",
		})
		return
	}
	dsn, err := resolveEnvironmentSecret(ref)
	if err != nil {
		s.acpStore = acpstore.NewMemoryStore()
		logger.Log(ctx, observability.LevelWarn, "acp postgres disabled: secret unavailable", observability.Fields{
			Status: "acp_store_memory", ErrorCode: "secret_unavailable",
		})
		return
	}
	if cfg.Storage.Backend != config.StorageBackendPostgres || ref != cfg.Storage.PostgresDSNSecretRef {
		// A dedicated ACP DSN must own its own schema migration. 0008 is
		// additive and idempotent, so applying it here cannot duplicate a
		// table an operator already created.
		migrator, migErr := storagepostgres.New(ctx, dsn)
		if migErr == nil {
			migErr = migrator.Migrate(ctx)
			migrator.Close()
		}
		if migErr != nil {
			s.acpStore = acpstore.NewMemoryStore()
			logger.Log(ctx, observability.LevelWarn, "acp postgres disabled: migrate failed", observability.Fields{
				Status: "acp_store_memory", ErrorCode: "acp_migrate_failed",
			})
			return
		}
	}
	pg, err := acpstore.NewPostgres(ctx, dsn)
	if err != nil {
		s.acpStore = acpstore.NewMemoryStore()
		logger.Log(ctx, observability.LevelWarn, "acp postgres unavailable", observability.Fields{
			Status: "acp_store_memory", ErrorCode: "postgres_unavailable",
		})
		return
	}
	s.acpStore = pg
	s.closeFns = append(s.closeFns, pg.Close)
	logger.Log(ctx, observability.LevelInfo, "acp state store ready", observability.Fields{
		Status: "acp_store_postgres", Result: cfg.ACP.Store,
	})
}

// initTools wires the optional Roost tool registry. Missing or invalid
// providers are skipped without failing startup: a missing DeepSeek key must not
// disable the model-decided memory tools, and vice versa. The registry exists
// whenever at least one provider is available.
func (s *stack) initTools(ctx context.Context, cfg *config.Config, logger observability.Logger) {
	providers := make([]tools.Provider, 0, 2)
	enabled := make([]string, 0, 2)
	freeTools := make([]string, 0, len(memory.ToolNames()))

	if cfg.Tools.Enabled {
		apiKey, err := resolveEnvironmentSecret(cfg.Tools.Providers.DeepSeek.SecretRef)
		if err != nil {
			logger.Log(ctx, observability.LevelWarn, "deepseek tool provider disabled: secret unavailable", observability.Fields{
				Status: "disabled", ErrorCode: "tool_secret_unavailable",
			})
		} else {
			provider, providerErr := deepseek.New(deepseek.Options{
				BaseURL: cfg.Tools.Providers.DeepSeek.BaseURL,
				APIKey:  apiKey,
			})
			if providerErr != nil {
				logger.Log(ctx, observability.LevelWarn, "deepseek tool provider disabled: provider configuration invalid", observability.Fields{
					Status: "disabled", ErrorCode: "tool_provider_invalid",
				})
			} else {
				providers = append(providers, provider)
				enabled = append(enabled, deepseek.ProviderName)
			}
		}
	}

	// Model-decided memory is a free tool provider. It is only registered when
	// memory.mode=model_decided and the memory client itself was wired.
	if cfg.Memory.Enabled && cfg.Memory.ModelDecided() {
		if s.memoryClient == nil {
			logger.Log(ctx, observability.LevelWarn, "memory tools disabled: memory client unavailable", observability.Fields{
				Status: "disabled", ErrorCode: "memory_tools_client_unavailable",
			})
		} else {
			provider, err := memory.NewProvider(memory.ProviderOptions{Client: s.memoryClient, Scope: cfg.Memory.Scope})
			if err != nil {
				logger.Log(ctx, observability.LevelWarn, "memory tools disabled: provider configuration invalid", observability.Fields{
					Status: "disabled", ErrorCode: "memory_tools_provider_invalid",
				})
			} else {
				providers = append(providers, provider)
				enabled = append(enabled, memory.ProviderName)
				freeTools = append(freeTools, memory.ToolNames()...)
			}
		}
	}

	if len(providers) == 0 {
		if cfg.Tools.Enabled || (cfg.Memory.Enabled && cfg.Memory.ModelDecided()) {
			logger.Log(ctx, observability.LevelWarn, "roost tools disabled: no available provider", observability.Fields{
				Status: "disabled", ErrorCode: "tool_surface_empty",
			})
		}
		return
	}

	pricing := toolPriceBook(cfg.Tools.Pricing)
	if !cfg.Tools.Enabled {
		// Memory tools are free and tools.enabled=false means no priced surface.
		pricing = nil
	}
	registry, err := tools.New(tools.Options{
		Providers:          providers,
		EnabledProviders:   enabled,
		FreeTools:          freeTools,
		MaxCallsPerRequest: cfg.Tools.Limits.MaxCallsPerRequest,
		MaxRounds:          cfg.Tools.Limits.MaxRounds,
		Models:             cfg.Tools.Models,
		ExcludeModels:      cfg.Tools.ExcludeModels,
		Pricing:            pricing,
	})
	if err != nil {
		logger.Log(ctx, observability.LevelWarn, "roost tools disabled: registry configuration invalid", observability.Fields{
			Status: "disabled", ErrorCode: "tool_registry_invalid",
		})
		return
	}
	for _, warning := range registry.Warnings() {
		logger.Log(ctx, observability.LevelWarn, "roost tools configuration warning", observability.Fields{
			Status: "warning", ErrorCode: "tool_registry_warning", Warning: warning,
		})
	}
	if !registry.Enabled() {
		logger.Log(ctx, observability.LevelWarn, "roost tools disabled: no advertised tool", observability.Fields{
			Status: "disabled", ErrorCode: "tool_surface_empty",
		})
		return
	}
	s.tools = registry
	if cfg.Memory.Enabled && cfg.Memory.ModelDecided() {
		logger.Log(ctx, observability.LevelInfo, "model-decided memory tools enabled", observability.Fields{
			Status: "memory_tools_ready",
			Result: strings.Join(memory.ToolNames(), ","),
		})
	}
}

// initMemory wires the optional causal-memory adapter. A missing service secret
// or invalid endpoint disables the adapter without failing startup: memory is
// additive, and every request continues on the original path.
func (s *stack) initMemory(ctx context.Context, cfg *config.Config, logger observability.Logger) {
	if !cfg.Memory.Enabled {
		return
	}
	secret := os.Getenv(cfg.Memory.ServiceSecretEnv)
	if strings.TrimSpace(secret) == "" {
		logger.Log(ctx, observability.LevelWarn, "causal memory disabled: service secret unavailable", observability.Fields{
			Status: "disabled", ErrorCode: "memory_service_secret_unavailable",
		})
		return
	}
	minter, err := memory.NewConsoleMinter(memory.ConsoleMinterConfig{
		BaseURL:       cfg.Memory.ConsoleURL,
		ServiceName:   cfg.Memory.ServiceName,
		ServiceSecret: secret,
	})
	if err != nil {
		logger.Log(ctx, observability.LevelWarn, "causal memory disabled: token minter invalid", observability.Fields{
			Status: "disabled", ErrorCode: "memory_minter_invalid",
		})
		return
	}
	cache, err := memory.NewTokenCache(minter, cfg.Memory.OrgTokenTTL)
	if err != nil {
		logger.Log(ctx, observability.LevelWarn, "causal memory disabled: token cache invalid", observability.Fields{
			Status: "disabled", ErrorCode: "memory_token_cache_invalid",
		})
		return
	}
	client, err := memory.NewClient(memory.ClientConfig{
		MCPURL:            cfg.Memory.MCPURL,
		InitializeTimeout: 10 * time.Second,
		RetrieveTimeout:   cfg.Memory.Retrieve.Timeout,
		WriteTimeout:      cfg.Memory.Write.Timeout,
		Limit:             cfg.Memory.Retrieve.Limit,
		MaxTokens:         cfg.Memory.Retrieve.MaxTokens,
	}, memory.WithTokenSource(cache))
	if err != nil {
		logger.Log(ctx, observability.LevelWarn, "causal memory disabled: MCP client invalid", observability.Fields{
			Status: "disabled", ErrorCode: "memory_client_invalid",
		})
		return
	}
	s.memoryClient = client
	logger.Log(ctx, observability.LevelInfo, "causal memory enabled", observability.Fields{
		Status: "memory_ready",
		Result: cfg.Memory.MemoryMode(),
	})
}

// toolPriceBook converts the validated YAML pricing map into the registry's
// per-unit price book. An empty map is preserved as nil so the registry keeps
// the Phase 1 free (unbilled) behavior.
func toolPriceBook(pricing map[string]config.ToolPricingConfig) map[string]tools.Price {
	if len(pricing) == 0 {
		return nil
	}
	book := make(map[string]tools.Price, len(pricing))
	for name, price := range pricing {
		if !price.EnabledOrDefault() {
			// A disabled entry is not advertised. Omitting it is equivalent to
			// leaving the tool unpriced; the registry logs the warning.
			continue
		}
		book[name] = tools.Price{
			Unit:              tools.Unit(price.EffectiveUnit()),
			UnitPriceMicro:    price.EffectiveUnitPriceMicro(),
			ProviderCostMicro: price.EffectiveProviderCostMicro(),
		}
	}
	return book
}

// runOutboxWorker drains the local outbox and refreshes backlog metrics.
func runOutboxWorker(ctx context.Context, service billing.Service, metrics observability.Metrics, logger observability.Logger) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for {
				count, err := service.ProcessOutbox(ctx, 50)
				if errors.Is(err, billing.ErrOutboxDrained) {
					break
				}
				if err != nil {
					logger.Log(ctx, observability.LevelError, "outbox worker error", observability.Fields{ErrorCode: "outbox_error"})
					break
				}
				if count == 0 {
					break
				}
			}
			if counts, err := service.PendingCounts(ctx); err == nil {
				metrics.OutboxPending(counts.OutboxPending)
				metrics.ReconciliationPending(counts.ReconciliationPending)
			}
		}
	}
}

func startMetricsServer(listen string, metrics observability.Registry) *http.Server {
	if strings.TrimSpace(listen) == "" {
		return nil
	}
	server := &http.Server{
		Addr:              listen,
		Handler:           metrics.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, "relay-aggregator: metrics server:", err)
		}
	}()
	return server
}
