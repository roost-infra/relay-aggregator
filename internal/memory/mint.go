package memory

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// consoleTokenPath is the verified console token-mint path. It is appended to
// the configured console base URL. The signed path is the full HTTP request
// path (including the console base path), which is what a reverse proxy / the
// console sees.
const consoleTokenPath = "/internal/v1/products/causal-memory/tokens"

// DefaultConsoleTimeout bounds one mint request.
const DefaultConsoleTimeout = 5 * time.Second

// ConsoleMinterConfig configures the console token minter.
type ConsoleMinterConfig struct {
	// BaseURL is the console API base URL (for example
	// https://www.roostbots.com/console-api).
	BaseURL string
	// ServiceName is the HMAC service identity (for example relay).
	ServiceName string
	// ServiceSecret is the HMAC service secret. It is resolved from the
	// environment by the composition root and must never be logged.
	ServiceSecret string
	// Timeout bounds one mint request (default 5s, max 30s).
	Timeout time.Duration
}

// ConsoleMinter mints per-org causal-memory tokens with the console's HMAC
// service signature. It is safe for concurrent use.
type ConsoleMinter struct {
	endpoint      *url.URL
	basePath      string
	serviceName   string
	serviceSecret string
	timeout       time.Duration
	client        *http.Client
	now           func() time.Time
	nonce         func() (string, error)
}

// ConsoleMinterOption customizes the minter. It is intended for tests.
type ConsoleMinterOption func(*ConsoleMinter) error

// WithMinterHTTPClient replaces the HTTP client.
func WithMinterHTTPClient(client *http.Client) ConsoleMinterOption {
	return func(m *ConsoleMinter) error {
		if client == nil {
			return fmt.Errorf("%w: nil HTTP client", ErrInvalidConfig)
		}
		m.client = client
		return nil
	}
}

// WithMinterClock replaces the clock used for the signed timestamp.
func WithMinterClock(now func() time.Time) ConsoleMinterOption {
	return func(m *ConsoleMinter) error {
		if now == nil {
			return fmt.Errorf("%w: nil clock", ErrInvalidConfig)
		}
		m.now = now
		return nil
	}
}

// WithMinterNonce replaces the nonce source. Tests use it to make the canonical
// signature deterministic.
func WithMinterNonce(nonce func() (string, error)) ConsoleMinterOption {
	return func(m *ConsoleMinter) error {
		if nonce == nil {
			return fmt.Errorf("%w: nil nonce source", ErrInvalidConfig)
		}
		m.nonce = nonce
		return nil
	}
}

// NewConsoleMinter validates cfg and builds a minter. A missing service secret
// is a construction error: the caller should disable the adapter and serve the
// normal request path.
func NewConsoleMinter(cfg ConsoleMinterConfig, opts ...ConsoleMinterOption) (*ConsoleMinter, error) {
	base, err := validateBaseURL("memory.console_url", cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	serviceName := strings.TrimSpace(cfg.ServiceName)
	if serviceName == "" || strings.ContainsAny(serviceName, " \t\r\n") || len(serviceName) > 64 {
		return nil, fmt.Errorf("%w: service_name must be a single token of at most 64 characters", ErrInvalidConfig)
	}
	secret := cfg.ServiceSecret
	if strings.TrimSpace(secret) == "" {
		return nil, ErrMissingServiceKey
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultConsoleTimeout
	}
	if timeout > 30*time.Second {
		return nil, fmt.Errorf("%w: timeout must be <= 30s", ErrInvalidConfig)
	}

	basePath := strings.TrimRight(base.EscapedPath(), "/")
	endpoint := *base
	unescaped, err := url.PathUnescape(basePath + consoleTokenPath)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid console base path", ErrInvalidConfig)
	}
	endpoint.Path = unescaped
	endpoint.RawPath = basePath + consoleTokenPath
	endpoint.RawQuery = ""
	endpoint.Fragment = ""

	m := &ConsoleMinter{
		endpoint:      &endpoint,
		basePath:      basePath,
		serviceName:   serviceName,
		serviceSecret: secret,
		timeout:       timeout,
		client: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		now:   time.Now,
		nonce: randomNonce,
	}
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(m); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// Endpoint returns the mint URL without the query string. It contains no
// secret and is safe to use in tests and diagnostics.
func (m *ConsoleMinter) Endpoint() string {
	if m == nil || m.endpoint == nil {
		return ""
	}
	return m.endpoint.String()
}

// Mint requests one organization token. The response body is only parsed, never
// echoed; errors carry a stable code and at most the HTTP status.
//
// The console receives the token mint at {console_url}/internal/... . Its HMAC
// verifier may see the full request path (including the console base path) or
// the path after a proxy strips that base. The primary signature uses the full
// path; a 401/403 retries once with the base-relative path. Both attempts use
// the same secret and body, so a rejection cannot mint a token.
func (m *ConsoleMinter) Mint(ctx context.Context, orgID string) (MintedToken, error) {
	if m == nil {
		return MintedToken{}, fmt.Errorf("%w: nil minter", ErrInvalidConfig)
	}
	orgID = strings.TrimSpace(orgID)
	if orgID == "" {
		return MintedToken{}, ErrMissingOrganization
	}
	body, err := json.Marshal(struct {
		OrgID string `json:"org_id"`
	}{OrgID: orgID})
	if err != nil {
		return MintedToken{}, newError("mint", ErrorCodeMintInvalid, 0, err)
	}

	callCtx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()

	lastStatus := 0
	for _, path := range m.signingPaths() {
		status, data, err := m.send(callCtx, body, path)
		if err != nil {
			return MintedToken{}, err
		}
		lastStatus = status
		if status >= 200 && status <= 299 {
			return decodeMintedToken(data, status, orgID)
		}
		if status != http.StatusUnauthorized && status != http.StatusForbidden {
			break
		}
	}
	code := ErrorCodeMintHTTPStatus
	if lastStatus == http.StatusUnauthorized || lastStatus == http.StatusForbidden {
		code = ErrorCodeUnauthorized
	}
	return MintedToken{}, newError("mint", code, lastStatus, nil)
}

// signingPaths returns the full request path and, when the console base path is
// non-empty, the base-relative path used by a proxy that strips it.
func (m *ConsoleMinter) signingPaths() []string {
	full := m.endpoint.EscapedPath()
	paths := []string{full}
	base := strings.TrimRight(m.basePath, "/")
	if base != "" && strings.HasPrefix(full, base+"/") {
		if relative := strings.TrimPrefix(full, base); relative != "" && relative != full {
			paths = append(paths, relative)
		}
	}
	return paths
}

// send signs and sends one mint request for the given path.
func (m *ConsoleMinter) send(ctx context.Context, body []byte, path string) (int, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return 0, nil, newError("mint", ErrorCodeMintHTTPStatus, 0, err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")

	timestamp := fmt.Sprintf("%d", m.now().UTC().Unix())
	nonce, err := m.nonce()
	if err != nil {
		return 0, nil, newError("mint", ErrorCodeMintInvalid, 0, err)
	}
	digest := sha256.Sum256(body)
	canonical := strings.Join([]string{
		m.serviceName,
		timestamp,
		nonce,
		http.MethodPost,
		path,
		hex.EncodeToString(digest[:]),
	}, "\n")
	mac := hmac.New(sha256.New, []byte(m.serviceSecret))
	_, _ = mac.Write([]byte(canonical))
	request.Header.Set("X-Roost-Service", m.serviceName)
	request.Header.Set("X-Roost-Timestamp", timestamp)
	request.Header.Set("X-Roost-Nonce", nonce)
	request.Header.Set("X-Roost-Signature", hex.EncodeToString(mac.Sum(nil)))

	response, err := m.client.Do(request)
	if err != nil {
		return 0, nil, newError("mint", ErrorCodeMintHTTPStatus, 0, err)
	}
	defer response.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if readErr != nil {
		return response.StatusCode, nil, newError("mint", ErrorCodeMintHTTPStatus, response.StatusCode, readErr)
	}
	if len(data) > maxResponseBytes {
		return response.StatusCode, nil, newError("mint", ErrorCodeResponseTooLarge, response.StatusCode, ErrResponseTooLarge)
	}
	return response.StatusCode, data, nil
}

func decodeMintedToken(data []byte, status int, orgID string) (MintedToken, error) {
	var decoded struct {
		Token     string `json:"token"`
		TokenHash string `json:"token_hash"`
		OrgID     string `json:"org_id"`
		MCPURL    string `json:"mcp_url"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return MintedToken{}, newError("mint", ErrorCodeMintInvalid, status, nil)
	}
	token := strings.TrimSpace(decoded.Token)
	if token == "" {
		return MintedToken{}, newError("mint", ErrorCodeMintInvalid, status, nil)
	}
	mintedOrg := strings.TrimSpace(decoded.OrgID)
	if mintedOrg == "" {
		mintedOrg = orgID
	}
	return MintedToken{
		Token:     token,
		TokenHash: decoded.TokenHash,
		OrgID:     mintedOrg,
		MCPURL:    decoded.MCPURL,
	}, nil
}

// randomNonce returns a 128-bit random hex nonce.
func randomNonce() (string, error) {
	buf := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("%w: generate nonce", ErrInvalidConfig)
	}
	return hex.EncodeToString(buf), nil
}
