package upstream

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// SafeTransportOptions configures an out-of-band safe HTTP transport.
type SafeTransportOptions struct {
	// Policy defaults to NewStrictIPPolicy when nil.
	Policy IPPolicy
	// Resolver defaults to net.DefaultResolver when nil.
	Resolver IPResolver
	// TLSConfig is cloned; verification is never disabled and the minimum
	// version is raised to TLS 1.2.
	TLSConfig *tls.Config
}

// NewSafeTransport returns an *http.Transport with the same URL/address
// protections as the upstream client: no proxy, per-dial host resolution,
// every resolved address checked, TLS 1.2 minimum with verification enabled,
// no automatic compression and a bounded response header size.
//
// It exists for out-of-band tooling such as upstream model discovery. The
// caller still owns the http.Client and must refuse redirects itself.
func NewSafeTransport(opts SafeTransportOptions) (*http.Transport, error) {
	policy := opts.Policy
	if policy == nil {
		policy = NewStrictIPPolicy()
	}
	resolver := opts.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if opts.TLSConfig != nil {
		tlsConfig = opts.TLSConfig.Clone()
		if tlsConfig.MinVersion < tls.VersionTLS12 {
			tlsConfig.MinVersion = tls.VersionTLS12
		}
		tlsConfig.InsecureSkipVerify = false
	}
	dialer := &safeDialer{
		policy:   policy,
		resolver: resolver,
		dialer:   &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second},
	}
	return &http.Transport{
		// No proxy: a proxy would bypass the dial-time address checks.
		Proxy:                  nil,
		DialContext:            dialer.DialContext,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           20,
		MaxIdleConnsPerHost:    4,
		IdleConnTimeout:        60 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		ExpectContinueTimeout:  time.Second,
		DisableCompression:     true,
		MaxResponseHeaderBytes: maxResponseHeaderBytes,
		TLSClientConfig:        tlsConfig,
	}, nil
}

// ValidateBaseURL applies the same https/address rules as the upstream client
// without building a catalog. It exists for out-of-band tooling that probes a
// candidate base URL before any configuration entry exists.
func ValidateBaseURL(raw string, policy IPPolicy) error {
	if policy == nil {
		policy = NewStrictIPPolicy()
	}
	_, err := parseBaseURL(raw, policy)
	return err
}

// safeDialer resolves the host on every dial (defeating DNS rebinding),
// validates every returned address and dials a checked address directly.
type safeDialer struct {
	policy   IPPolicy
	resolver IPResolver
	dialer   *net.Dialer
}

// DialContext implements the http.Transport DialContext hook.
func (d *safeDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("upstream: dial %q: %w", addr, err)
	}
	ips, err := d.resolveHost(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("upstream: resolve %q: no addresses", host)
	}
	// Every resolved address must pass before any connection is attempted.
	for _, ip := range ips {
		if err := d.policy.CheckIP(ip); err != nil {
			return nil, fmt.Errorf("upstream: resolve %q: %w", host, err)
		}
	}
	var lastErr error
	for _, ip := range ips {
		conn, dialErr := d.dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no address could be dialed")
	}
	return nil, fmt.Errorf("upstream: dial %q: %w", host, lastErr)
}

func (d *safeDialer) resolveHost(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	addrs, err := d.resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("upstream: resolve %q: %w", host, err)
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	return ips, nil
}
