package main

import (
	"crypto/tls"
	"crypto/x509"
	"net/http/httptest"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	platformmock "github.com/JingxuanC/relay-aggregator/internal/mock/platform"
)

// mockDownstreamAPIKey is accepted by the in-process mock billing platform in
// -mock-platform mode.
const mockDownstreamAPIKey = "sk-mock-downstream-key"

// mockBilling is the local-only billing platform used to exercise real
// upstreams before the real Kamer platform contract is available. It is not a
// user system: it exists only to let the gateway run end to end.
type mockBilling struct {
	server   *httptest.Server
	platform *platformmock.Platform
	tls      *tls.Config
}

// startMockBilling starts an in-process platform, points cfg.Platform.BaseURL
// at it and returns the TLS trust config for the platform client.
func startMockBilling(cfg *config.Config, currency string, balanceMinor int64) (*mockBilling, error) {
	if currency == "" {
		currency = "USD"
	}
	if balanceMinor <= 0 {
		balanceMinor = 100_000_000
	}
	platform := platformmock.New(platformmock.Options{
		Keys: map[string]platformmock.Credentials{
			mockDownstreamAPIKey: {
				SubjectRef:   "mock-user",
				BalanceMinor: balanceMinor,
				Currency:     currency,
			},
		},
		TimeoutDelay: 2 * time.Second,
	})
	server := httptest.NewTLSServer(platform.Handler())
	cfg.Platform.BaseURL = server.URL

	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	return &mockBilling{
		server:   server,
		platform: platform,
		tls:      &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}, nil
}

// Close stops the mock platform server.
func (m *mockBilling) Close() {
	if m == nil {
		return
	}
	if m.server != nil {
		m.server.Close()
	}
}
