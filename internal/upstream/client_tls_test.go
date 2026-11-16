package upstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTLSRejectsUntrustedCertificate(t *testing.T) {
	server, _ := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{})
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q, want pre_connect_failed (err=%v)", res.Phase, res.Err)
	}
	if res.ErrorClass != ErrorClassTLS {
		t.Fatalf("error class = %q, want %q (err=%v)", res.ErrorClass, ErrorClassTLS, res.Err)
	}
	var unknownAuthority x509.UnknownAuthorityError
	if !errors.As(res.Err, &unknownAuthority) {
		t.Fatalf("err = %v, want an x509.UnknownAuthorityError", res.Err)
	}
}

func TestTLSMinimumVersionEnforced(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{}`)
	}))
	server.TLS = &tls.Config{MaxVersion: tls.VersionTLS11}
	server.StartTLS()
	t.Cleanup(server.Close)
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())

	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(&tls.Config{RootCAs: pool}))
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q, want pre_connect_failed for a TLS 1.1 server (err=%v)", res.Phase, res.Err)
	}
	if res.ErrorClass != ErrorClassTLS {
		t.Fatalf("error class = %q, want %q (err=%v)", res.ErrorClass, ErrorClassTLS, res.Err)
	}
}

func TestTLSNegotiatesAtLeastTLS12(t *testing.T) {
	versions := make(chan uint16, 1)
	server, tlsConfig := newTLSTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			versions <- r.TLS.Version
		}
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	cfg := testConfig(testUpstreamConfig("up-a", server.URL, ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{}, WithTLSConfig(tlsConfig))
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed (err=%v)", res.Phase, res.Err)
	}
	select {
	case negotiated := <-versions:
		if negotiated < tls.VersionTLS12 {
			t.Fatalf("negotiated TLS version %x, want at least TLS 1.2", negotiated)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not observe a TLS connection")
	}
}

func TestDialRejectsForbiddenResolvedAddress(t *testing.T) {
	resolver := &fakeResolver{addrs: map[string][]net.IPAddr{
		"rebind.test": {{IP: net.ParseIP("10.0.0.1")}},
	}}
	cfg := testConfig(testUpstreamConfig("up-a", "https://rebind.test/v1", ""))
	catalog := testCatalog(t, cfg)
	client, err := NewHTTPClient(cfg, catalog, nil, staticSecretResolver{}, nil, nil, WithResolver(resolver))
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	res := client.Do(context.Background(), AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q, want pre_connect_failed (err=%v)", res.Phase, res.Err)
	}
	if !errors.Is(res.Err, ErrForbiddenAddress) {
		t.Fatalf("err = %v, want ErrForbiddenAddress", res.Err)
	}
	if lookups := resolver.lookups(); len(lookups) != 1 || lookups[0] != "rebind.test" {
		t.Fatalf("resolver lookups = %v, want one lookup of rebind.test", lookups)
	}
}

func TestDialChecksEveryResolvedAddressBeforeDialing(t *testing.T) {
	resolver := &fakeResolver{addrs: map[string][]net.IPAddr{
		"rebind.test": {
			{IP: net.ParseIP("93.184.216.34")},
			{IP: net.ParseIP("10.0.0.1")},
		},
	}}
	policy := &recordingPolicy{inner: NewStrictIPPolicy()}
	cfg := testConfig(testUpstreamConfig("up-a", "https://rebind.test/v1", ""))
	client, err := NewHTTPClient(cfg, testCatalog(t, cfg), nil, staticSecretResolver{}, nil, nil,
		WithResolver(resolver), WithIPPolicy(policy))
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	res := client.Do(context.Background(), AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q, want pre_connect_failed (err=%v)", res.Phase, res.Err)
	}
	if !errors.Is(res.Err, ErrForbiddenAddress) {
		t.Fatalf("err = %v, want ErrForbiddenAddress", res.Err)
	}
	seen := policy.snapshot()
	if len(seen) != 2 {
		t.Fatalf("policy checked %v, want both resolved addresses", seen)
	}
	if seen[0] != "93.184.216.34" || seen[1] != "10.0.0.1" {
		t.Fatalf("policy checked %v, want the two resolved addresses in order", seen)
	}
}

func TestDialUsesValidatedResolvedIP(t *testing.T) {
	server, tlsConfig := newNamedTLSTestServer(t, "rebind.test", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"usage":{"prompt_tokens":4,"completion_tokens":6}}`)
	}))
	_, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "https://"))
	if err != nil {
		t.Fatalf("split server URL: %v", err)
	}
	resolver := &fakeResolver{addrs: map[string][]net.IPAddr{
		"rebind.test": {{IP: net.ParseIP("127.0.0.1")}},
	}}
	cfg := testConfig(testUpstreamConfig("up-a", fmt.Sprintf("https://rebind.test:%s/v1", port), ""))
	client := newTestClient(t, cfg, nil, staticSecretResolver{},
		WithTLSConfig(tlsConfig), WithResolver(resolver), WithIPPolicy(allowAllPolicy{}))
	res := mustDo(t, client, AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhaseCompleted {
		t.Fatalf("phase = %q, want completed via the validated resolved IP (err=%v)", res.Phase, res.Err)
	}
	if res.Usage.Input != 4 || res.Usage.Output != 6 {
		t.Fatalf("usage = %+v", res.Usage)
	}
	if lookups := resolver.lookups(); len(lookups) == 0 || lookups[0] != "rebind.test" {
		t.Fatalf("resolver lookups = %v, want rebind.test", lookups)
	}
}

func TestDialDNSFailureIsPreConnect(t *testing.T) {
	resolver := &fakeResolver{err: &net.DNSError{Err: "server misbehaving", Name: "rebind.test", IsTemporary: true}}
	cfg := testConfig(testUpstreamConfig("up-a", "https://rebind.test/v1", ""))
	client, err := NewHTTPClient(cfg, testCatalog(t, cfg), nil, staticSecretResolver{}, nil, nil,
		WithResolver(resolver), WithIPPolicy(allowAllPolicy{}))
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	res := client.Do(context.Background(), AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q, want pre_connect_failed", res.Phase)
	}
	if res.ErrorClass != ErrorClassDNS {
		t.Fatalf("error class = %q, want %q", res.ErrorClass, ErrorClassDNS)
	}
	var dnsErr *net.DNSError
	if !errors.As(res.Err, &dnsErr) {
		t.Fatalf("err = %v, want *net.DNSError", res.Err)
	}
}

func TestDialTimeoutIsPreConnect(t *testing.T) {
	resolver := &slowResolver{delay: 200 * time.Millisecond}
	cfg := testConfig(testUpstreamConfig("up-a", "https://rebind.test/v1", ""))
	cfg.Upstreams[0].Timeout = 50 * time.Millisecond
	client, err := NewHTTPClient(cfg, testCatalog(t, cfg), nil, staticSecretResolver{}, nil, nil,
		WithResolver(resolver), WithIPPolicy(allowAllPolicy{}))
	if err != nil {
		t.Fatalf("NewHTTPClient: %v", err)
	}
	res := client.Do(context.Background(), AttemptRequest{UpstreamID: "up-a", Model: "test-model"})
	if res.Phase != PhasePreConnectFailed {
		t.Fatalf("phase = %q, want pre_connect_failed", res.Phase)
	}
	if res.ErrorClass != ErrorClassTimeout {
		t.Fatalf("error class = %q, want %q (err=%v)", res.ErrorClass, ErrorClassTimeout, res.Err)
	}
}

type slowResolver struct{ delay time.Duration }

func (r *slowResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	select {
	case <-time.After(r.delay):
		return nil, &net.DNSError{Err: "timeout", Name: host, IsTimeout: true}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
