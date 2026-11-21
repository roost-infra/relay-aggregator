package upstream

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
)

var testAsOf = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func testUpstreamModel() config.UpstreamModelConfig {
	return config.UpstreamModelConfig{
		PublicName:                "test-model",
		Capabilities:              []string{"chat"},
		Currency:                  "CREDIT",
		InputMinorPerMillion:      1_000_000,
		OutputMinorPerMillion:     2_000_000,
		CacheReadMinorPerMillion:  100_000,
		CacheWriteMinorPerMillion: 200_000,
	}
}

func testUpstreamConfig(id, baseURL, secretRef string) config.UpstreamConfig {
	return config.UpstreamConfig{
		ID:          id,
		BaseURL:     baseURL,
		SecretRef:   secretRef,
		Priority:    10,
		Weight:      100,
		MaxInFlight: 8,
		Timeout:     5 * time.Second,
		Models:      []config.UpstreamModelConfig{testUpstreamModel()},
		HealthCheck: config.HealthCheckConfig{
			Enabled:      true,
			Path:         "/health",
			Timeout:      time.Second,
			ExpectStatus: http.StatusOK,
		},
	}
}

func testConfig(upstreams ...config.UpstreamConfig) *config.Config {
	return &config.Config{
		Version: 1,
		Server: config.ServerConfig{
			MaxBodyBytes:   1 << 20,
			RequestTimeout: 30 * time.Second,
		},
		Upstreams: upstreams,
		Models: []config.ModelConfig{{
			PublicName:   "test-model",
			Capabilities: []string{"chat"},
			PricingMode:  config.PricingModeMultiplier,
		}},
	}
}

func testCatalog(t *testing.T, cfg *config.Config) Catalog {
	t.Helper()
	catalog, err := NewCatalog(cfg, WithCatalogVersion("test-config-v1"), WithCatalogAsOf(testAsOf))
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	return catalog
}

func newTestClient(t *testing.T, cfg *config.Config, tracker HealthTracker, resolver SecretResolver, opts ...Option) Client {
	t.Helper()
	return newTestClientWithCatalog(t, cfg, testCatalog(t, cfg), tracker, resolver, opts...)
}

func newTestClientWithCatalog(t *testing.T, cfg *config.Config, catalog Catalog, tracker HealthTracker, resolver SecretResolver, opts ...Option) Client {
	t.Helper()
	base := []Option{WithIPPolicy(allowAllPolicy{})}
	base = append(base, opts...)
	client, err := NewHTTPClient(cfg, catalog, tracker, resolver, nil, nil, base...)
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	return client
}

// allowAllPolicy admits every address. Tests that need the real rules use
// NewStrictIPPolicy directly or a recording wrapper around it.
type allowAllPolicy struct{}

func (allowAllPolicy) CheckIP(net.IP) error { return nil }

// recordingPolicy wraps a policy and records every checked address.
type recordingPolicy struct {
	inner IPPolicy
	mu    sync.Mutex
	seen  []string
}

func (p *recordingPolicy) CheckIP(ip net.IP) error {
	p.mu.Lock()
	p.seen = append(p.seen, ip.String())
	p.mu.Unlock()
	return p.inner.CheckIP(ip)
}

func (p *recordingPolicy) snapshot() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.seen...)
}

type fakeResolver struct {
	mu     sync.Mutex
	addrs  map[string][]net.IPAddr
	lookup []string
	err    error
}

func (r *fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookup = append(r.lookup, host)
	if r.err != nil {
		return nil, r.err
	}
	addrs, ok := r.addrs[host]
	if !ok {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	return append([]net.IPAddr(nil), addrs...), nil
}

func (r *fakeResolver) lookups() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lookup...)
}

type staticSecretResolver struct {
	secrets map[string]string
	err     error
}

func (r staticSecretResolver) Resolve(ref string) (string, error) {
	if r.err != nil {
		return "", r.err
	}
	secret, ok := r.secrets[ref]
	if !ok {
		return "", fmt.Errorf("unknown secret ref %q", ref)
	}
	return secret, nil
}

// newTLSTestServer starts an httptest TLS server and returns a TLS config that
// trusts its certificate.
func newTLSTestServer(t *testing.T, handler http.Handler) (*httptest.Server, *tls.Config) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	return server, &tls.Config{RootCAs: pool}
}

// newNamedTLSTestServer starts a TLS server whose certificate carries dnsName
// as a SAN, so a URL with that hostname can be verified while the connection is
// dialed to a loopback address supplied by a fake resolver.
func newNamedTLSTestServer(t *testing.T, dnsName string, handler http.Handler) (*httptest.Server, *tls.Config) {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	cert, pool := selfSignedCertForName(t, dnsName)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, &tls.Config{RootCAs: pool}
}

func selfSignedCertForName(t *testing.T, dnsName string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	now := time.Now()
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "relay-aggregator test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create CA certificate: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA certificate: %v", err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: dnsName},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:              []string{dnsName},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		BasicConstraintsValid: true,
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create leaf certificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}, pool
}

func mustDo(t *testing.T, client Client, req AttemptRequest) AttemptResult {
	t.Helper()
	return client.Do(context.Background(), req)
}

var errTestSecret = errors.New("secret backend unavailable")
