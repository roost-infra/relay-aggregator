package main

import (
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

// environmentSecretResolver resolves only secret://env/NAME. Production key
// material must come from KMS or the existing platform secret store, which is
// still an open question; the placeholder provider stays unresolved.
type environmentSecretResolver struct{}

// Resolve implements upstream.SecretResolver.
func (environmentSecretResolver) Resolve(ref string) (string, error) {
	const prefix = "secret://env/"
	if !strings.HasPrefix(ref, prefix) {
		return "", fmt.Errorf("%w: secret ref %q: only secret://env/NAME is implemented; KMS/secret manager is pending", upstream.ErrSecretUnavailable, ref)
	}
	name := strings.TrimPrefix(ref, prefix)
	if name == "" {
		return "", fmt.Errorf("%w: secret ref %q: empty environment variable name", upstream.ErrSecretUnavailable, ref)
	}
	value := os.Getenv(name)
	if value == "" {
		return "", fmt.Errorf("%w: secret ref %q: environment variable %s is empty", upstream.ErrSecretUnavailable, ref, name)
	}
	return value, nil
}

// resolveEnvironmentSecret resolves a secret reference for local development.
func resolveEnvironmentSecret(ref string) (string, error) {
	return environmentSecretResolver{}.Resolve(ref)
}

// staticSecretResolver is used only by --simulate.
type staticSecretResolver struct{ value string }

// Resolve implements upstream.SecretResolver.
func (r staticSecretResolver) Resolve(string) (string, error) { return r.value, nil }

// allowLoopbackPolicy permits any address. It exists only for --simulate: the
// mock upstreams live on 127.0.0.1. Production must use
// upstream.NewStrictIPPolicy, which is the client default.
type allowLoopbackPolicy struct{}

// CheckIP implements upstream.IPPolicy.
func (allowLoopbackPolicy) CheckIP(net.IP) error { return nil }
