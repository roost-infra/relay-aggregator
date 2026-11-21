package main

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	platformmock "github.com/JingxuanC/relay-aggregator/internal/mock/platform"
	upstreammock "github.com/JingxuanC/relay-aggregator/internal/mock/upstream"
)

// simulationAPIKey is the API key accepted by the mock platform in --simulate
// mode.
const simulationAPIKey = "sk-simulated-key"

// simulatedTLS is the certificate pool the simulate-mode upstream client trusts.
// It is process-local and never used by normal mode.
var simulatedTLS *tls.Config

func simulationTLSConfig() *tls.Config { return simulatedTLS }

// simulation holds the in-process doubles and rewrites the configuration so the
// ordinary production wiring points at them.
type simulation struct {
	platformServer  *httptest.Server
	upstreamServers []*httptest.Server
	platform        *platformmock.Platform
	upstreams       []*upstreammock.Upstream
}

// startSimulation starts the mock platform/upstreams and rewrites cfg. Hosts
// become loopback test servers; storage becomes the memory backend.
func startSimulation(cfg *config.Config) (*simulation, error) {
	sim := &simulation{}
	sim.platform = platformmock.New(platformmock.Options{
		Keys: map[string]platformmock.Credentials{
			simulationAPIKey: {
				SubjectRef:   "subject-demo",
				BalanceMinor: 1_000_000_000,
				Currency:     "CREDIT",
			},
		},
	})
	sim.platformServer = httptest.NewTLSServer(sim.platform.Handler())
	cfg.Platform.BaseURL = sim.platformServer.URL

	cfg.Storage.Backend = config.StorageBackendMemory
	cfg.Storage.PostgresDSNSecretRef = ""

	pool := x509.NewCertPool()
	if cert := sim.platformServer.Certificate(); cert != nil {
		pool.AddCert(cert)
	}
	for i := range cfg.Upstreams {
		model := "placeholder-chat"
		mock := upstreammock.New(upstreammock.Options{
			Model: model,
			DefaultScenario: upstreammock.Scenario{
				Mode:            upstreammock.ModeSuccess,
				HTTPStatus:      http.StatusOK,
				Content:         "hello from the simulated upstream",
				InputTokens:     5,
				OutputTokens:    20,
				CacheReadTokens: 0,
			},
		})
		server := httptest.NewTLSServer(mock.Handler())
		if cert := server.Certificate(); cert != nil {
			pool.AddCert(cert)
		}
		sim.upstreamServers = append(sim.upstreamServers, server)
		sim.upstreams = append(sim.upstreams, mock)
		// The upstream client appends /chat/completions to the catalog base
		// URL; the mock serves /v1/chat/completions.
		cfg.Upstreams[i].BaseURL = server.URL + "/v1"
		cfg.Upstreams[i].HealthCheck.Enabled = false
	}
	simulatedTLS = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return sim, nil
}

// Close stops every in-process simulation server.
func (s *simulation) Close() {
	if s == nil {
		return
	}
	for _, server := range s.upstreamServers {
		server.Close()
	}
	if s.platformServer != nil {
		s.platformServer.Close()
	}
}
