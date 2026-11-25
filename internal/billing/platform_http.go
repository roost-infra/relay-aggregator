package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/config"
	"github.com/JingxuanC/relay-aggregator/internal/observability"
)

// Platform operation names used in metrics (docs/observability.md labels).
const (
	opIntrospect = "introspect"
	opReserve    = "reserve"
	opSettle     = "settle"
	opRelease    = "release"
	opOperation  = "operation"
)

const (
	defaultPlatformAuthTimeout    = 2 * time.Second
	defaultPlatformBillingTimeout = 3 * time.Second
	maxPlatformResponseBytes      = 1 << 20
)

// Platform client error results reported to the metrics registry. They are a
// small fixed set: the kind of the typed error, or "ok".
const (
	platformResultOK = "ok"
)

// Console settle v2 mismatch codes. They are terminal: the outbox row is parked
// for reconciliation and never re-forwarded with the same key.
const (
	CodeAmountMismatch       = "amount_mismatch"
	CodePriceVersionMismatch = "price_version_mismatch"
)

// HTTPPlatformClient is the stdlib HTTP implementation of PlatformClient.
//
// It sends exactly the proposed shapes from docs/integration-contract.md: the
// platform is not real yet, so every path and field is a proposal. The adapter
// never invents amounts: an unparseable 2xx response is treated as an unknown
// result, never as success.
type HTTPPlatformClient struct {
	base           *url.URL
	paths          config.PlatformPaths
	serviceName    string
	serviceToken   string
	authTimeout    time.Duration
	billingTimeout time.Duration
	httpClient     *http.Client
	logger         observability.Logger
	metrics        observability.Metrics
}

var _ PlatformClient = (*HTTPPlatformClient)(nil)

// PlatformClientOption customizes NewPlatformClient. It is intended for tests
// and for the simulate mode.
type PlatformClientOption func(*HTTPPlatformClient)

// WithPlatformServiceAuth attaches the service identity the platform API
// expects. The token is resolved from the secret reference at startup.
func WithPlatformServiceAuth(service, token string) PlatformClientOption {
	return func(c *HTTPPlatformClient) {
		c.serviceName = service
		c.serviceToken = token
	}
}

// WithPlatformHTTPClient replaces the internal HTTP client.
func WithPlatformHTTPClient(client *http.Client) PlatformClientOption {
	return func(c *HTTPPlatformClient) {
		if client != nil {
			c.httpClient = client
		}
	}
}

// WithPlatformLogger attaches a structured logger (currently unused by the
// adapter itself; platform call results are reported as metrics).
func WithPlatformLogger(logger observability.Logger) PlatformClientOption {
	return func(c *HTTPPlatformClient) {
		if logger != nil {
			c.logger = logger
		}
	}
}

// WithPlatformMetrics attaches the metrics registry. PlatformCall is reported
// for every platform operation with the typed error kind as the result label.
func WithPlatformMetrics(metrics observability.Metrics) PlatformClientOption {
	return func(c *HTTPPlatformClient) {
		if metrics != nil {
			c.metrics = metrics
		}
	}
}

// NewPlatformClient builds the platform adapter from the configured base URL,
// path templates and timeouts.
//
// The base URL must be https, except for loopback hosts: the simulate mode
// overrides the platform base URL with a loopback test server, which the
// production configuration validator would reject. Redirects are not followed.
func NewPlatformClient(cfg config.PlatformConfig, opts ...PlatformClientOption) (*HTTPPlatformClient, error) {
	base, err := parsePlatformBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	c := &HTTPPlatformClient{
		base:           base,
		paths:          cfg.Paths,
		authTimeout:    cfg.AuthTimeout,
		billingTimeout: cfg.BillingTimeout,
		httpClient: &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		logger:  nopLogger{},
		metrics: nopMetrics{},
	}
	if c.authTimeout <= 0 {
		c.authTimeout = defaultPlatformAuthTimeout
	}
	if c.billingTimeout <= 0 {
		c.billingTimeout = defaultPlatformBillingTimeout
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.logger == nil {
		c.logger = nopLogger{}
	}
	if c.metrics == nil {
		c.metrics = nopMetrics{}
	}
	if err := validatePlatformPaths(c.paths); err != nil {
		return nil, err
	}
	return c, nil
}

func parsePlatformBaseURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("billing: platform.base_url is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("billing: invalid platform.base_url: %w", err)
	}
	if parsed.Host == "" {
		return nil, errors.New("billing: platform.base_url must include a host")
	}
	if parsed.User != nil {
		return nil, errors.New("billing: platform.base_url must not include userinfo")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("billing: platform.base_url must not include a query or fragment")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
	case "http":
		if !isLoopbackHost(parsed.Hostname()) {
			return nil, errors.New("billing: platform.base_url must use https unless the host is loopback (simulate only)")
		}
	default:
		return nil, fmt.Errorf("billing: unsupported platform.base_url scheme %q", parsed.Scheme)
	}
	return parsed, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func validatePlatformPaths(paths config.PlatformPaths) error {
	type requirement struct {
		name        string
		path        string
		placeholder string
	}
	required := []requirement{
		{"introspect", paths.Introspect, ""},
		{"reserve", paths.Reserve, ""},
		{"settle", paths.Settle, "{reservation_id}"},
		{"release", paths.Release, "{reservation_id}"},
		{"operation", paths.Operation, "{idempotency_key}"},
	}
	for _, req := range required {
		if req.path == "" {
			return fmt.Errorf("billing: platform.paths.%s is required", req.name)
		}
		if !strings.HasPrefix(req.path, "/") {
			return fmt.Errorf("billing: platform.paths.%s must start with /", req.name)
		}
		if req.placeholder == "" {
			if strings.ContainsAny(req.path, "{}") {
				return fmt.Errorf("billing: platform.paths.%s must not contain placeholders", req.name)
			}
			continue
		}
		if !strings.Contains(req.path, req.placeholder) {
			return fmt.Errorf("billing: platform.paths.%s must contain %s", req.name, req.placeholder)
		}
	}
	return nil
}

// Introspect validates a downstream API key against the platform.
func (c *HTTPPlatformClient) Introspect(ctx context.Context, apiKey string) (result AuthResult, err error) {
	defer func() { c.observe(opIntrospect, err) }()
	if strings.TrimSpace(apiKey) == "" {
		return AuthResult{}, &PlatformError{Kind: PlatformKindUnauthorized, Message: "empty api key"}
	}
	endpoint, err := c.endpoint(c.paths.Introspect, nil)
	if err != nil {
		return AuthResult{}, err
	}
	status, data, err := c.call(ctx, http.MethodPost, endpoint, c.authTimeout, introspectCallRequest{APIKey: apiKey})
	if err != nil {
		return AuthResult{}, err
	}
	if status < 200 || status >= 300 {
		return AuthResult{}, classifyPlatformStatus(status, data)
	}
	var response introspectCallResponse
	if err := decodePlatformResponse(data, &response); err != nil {
		return AuthResult{}, invalidPlatformResult("introspect response: " + err.Error())
	}
	if strings.TrimSpace(response.SubjectRef) == "" {
		return AuthResult{}, invalidPlatformResult("introspect returned an empty subject_ref")
	}
	if response.BalanceMinor == nil {
		return AuthResult{}, invalidPlatformResult("introspect returned no balance_minor")
	}
	if strings.TrimSpace(response.Currency) == "" {
		return AuthResult{}, invalidPlatformResult("introspect returned an empty currency")
	}
	result = AuthResult{
		SubjectRef:   response.SubjectRef,
		UserID:       strings.TrimSpace(response.UserID),
		BalanceMinor: *response.BalanceMinor,
		Currency:     response.Currency,
	}
	if response.AsOf != "" {
		asOf, parseErr := time.Parse(time.RFC3339, response.AsOf)
		if parseErr != nil {
			return AuthResult{}, invalidPlatformResult("introspect as_of: " + parseErr.Error())
		}
		result.AsOf = asOf
	}
	return result, nil
}

// Reserve issues a reservation. A repeated idempotency key is expected to
// return the first result, not a second hold.
func (c *HTTPPlatformClient) Reserve(ctx context.Context, req ReserveRequest) (result Reservation, err error) {
	defer func() { c.observe(opReserve, err) }()
	if req.RequestID == "" || req.IdempotencyKey == "" {
		return Reservation{}, fmt.Errorf("%w: reserve requires request_id and idempotency_key", ErrInvalidPlan)
	}
	if req.SubjectRef == "" || req.Currency == "" {
		return Reservation{}, fmt.Errorf("%w: reserve requires subject_ref and currency", ErrInvalidPlan)
	}
	if req.AmountMinor < 0 {
		return Reservation{}, fmt.Errorf("%w: reserve amount must be non-negative", ErrInvalidPlan)
	}
	if req.TTL <= 0 {
		return Reservation{}, fmt.Errorf("%w: reserve ttl must be positive", ErrInvalidPlan)
	}
	endpoint, err := c.endpoint(c.paths.Reserve, nil)
	if err != nil {
		return Reservation{}, err
	}
	payload := reserveCallRequest{
		RequestID:      req.RequestID,
		IdempotencyKey: req.IdempotencyKey,
		SubjectRef:     req.SubjectRef,
		AmountMinor:    req.AmountMinor,
		Currency:       req.Currency,
		TTLSeconds:     int64((req.TTL + time.Second - 1) / time.Second),
		Reason:         req.Reason,
		PriceVersion:   req.PriceVersion,
	}
	status, data, err := c.call(ctx, http.MethodPost, endpoint, c.billingTimeout, payload)
	if err != nil {
		return Reservation{}, err
	}
	if status < 200 || status >= 300 {
		return Reservation{}, classifyPlatformStatus(status, data)
	}
	var response reserveCallResponse
	if err := decodePlatformResponse(data, &response); err != nil {
		return Reservation{}, invalidPlatformResult("reserve response: " + err.Error())
	}
	if strings.TrimSpace(response.ReservationID) == "" {
		// A 2xx without the reservation reference does not confirm a hold.
		return Reservation{}, invalidPlatformResult("reserve returned an empty reservation_id")
	}
	result = Reservation{
		ReservationID:   response.ReservationID,
		AmountMinor:     req.AmountMinor,
		Currency:        req.Currency,
		PriceVersion:    strings.TrimSpace(response.PriceVersion),
		SettingsVersion: strings.TrimSpace(response.SettingsVersion),
	}
	if response.AmountMinor != nil {
		if *response.AmountMinor < 0 {
			return Reservation{}, invalidPlatformResult("reserve returned a negative amount_minor")
		}
		result.AmountMinor = *response.AmountMinor
	}
	if response.ExpiresAt != "" {
		expiresAt, parseErr := time.Parse(time.RFC3339, response.ExpiresAt)
		if parseErr != nil {
			return Reservation{}, invalidPlatformResult("reserve expires_at: " + parseErr.Error())
		}
		result.ExpiresAt = expiresAt
	}
	return result, nil
}

// Settle settles a reservation. The platform is expected to deduplicate by
// idempotency key and to return the first result on replay.
func (c *HTTPPlatformClient) Settle(ctx context.Context, req SettleRequest) (result OperationResult, err error) {
	defer func() { c.observe(opSettle, err) }()
	if req.RequestID == "" || req.IdempotencyKey == "" {
		return OperationResult{}, fmt.Errorf("%w: settle requires request_id and idempotency_key", ErrInvalidPlan)
	}
	if req.ReservationID == "" {
		return OperationResult{}, fmt.Errorf("%w: settle requires reservation_id", ErrInvalidPlan)
	}
	// Normalise the optional usage object at the adapter boundary too: a direct
	// caller cannot send an untrimmed/oversized model or a negative count.
	usageStats, err := normalizeUsageStats(req.Usage)
	if err != nil {
		return OperationResult{}, err
	}
	endpoint, err := c.endpoint(c.paths.Settle, map[string]string{"reservation_id": req.ReservationID})
	if err != nil {
		return OperationResult{}, err
	}
	payload := settleCallRequest{
		SettlementID:   req.SettlementID,
		IdempotencyKey: req.IdempotencyKey,
		AmountMinor:    req.AmountMinor,
		Currency:       req.Currency,
		UsageStatus:    req.UsageStatus,
		ToolCharges:    req.ToolCharges,
		Compression:    req.Compression,
		Usage:          usageStats,
	}
	if req.V2 != nil {
		// Settle v2: the contract token usage object replaces the legacy
		// usage-stats object in "usage"; the stats object moves to the additive
		// "usage_stats" field so the console daily dashboard keeps working.
		payload.Model = req.V2.Model
		payload.UpstreamID = req.V2.UpstreamID
		payload.ProviderID = req.V2.ProviderID
		payload.ProviderPlanID = req.V2.ProviderPlanID
		payload.StartedAt = formatPlatformTime(req.V2.StartedAt)
		payload.PriceVersion = req.V2.PriceVersion
		payload.UsageToken = &settleUsagePayload{
			Input:      req.V2.Usage.Input,
			Output:     req.V2.Usage.Output,
			CacheRead:  req.V2.Usage.CacheRead,
			CacheWrite: req.V2.Usage.CacheWrite,
		}
		payload.UsageStats = usageStats
		payload.Usage = nil
		if req.V2.UpstreamUsage != nil {
			payload.UpstreamUsage = &settleUsagePayload{
				Input:      req.V2.UpstreamUsage.Input,
				Output:     req.V2.UpstreamUsage.Output,
				CacheRead:  req.V2.UpstreamUsage.CacheRead,
				CacheWrite: req.V2.UpstreamUsage.CacheWrite,
			}
		}
		if req.V2.Basis != nil && req.V2.Basis.Mode != "" {
			payload.Basis = &settleBasisPayload{
				Mode:              req.V2.Basis.Mode,
				BeforeInputTokens: req.V2.Basis.BeforeInputTokens,
				AfterInputTokens:  req.V2.Basis.AfterInputTokens,
				SummaryCostMinor:  req.V2.Basis.SummaryCostMinor,
				CacheLossMinor:    req.V2.Basis.CacheLossMinor,
			}
		}
	}
	status, data, err := c.call(ctx, http.MethodPost, endpoint, c.billingTimeout, payload)
	if err != nil {
		return OperationResult{}, err
	}
	if status < 200 || status >= 300 {
		return OperationResult{}, classifyPlatformStatus(status, data)
	}
	return operationResultFromResponse(opSettle, data)
}

// Release releases a reservation. It must only be called when no request bytes
// were sent upstream.
func (c *HTTPPlatformClient) Release(ctx context.Context, req ReleaseRequest) (result OperationResult, err error) {
	defer func() { c.observe(opRelease, err) }()
	if req.RequestID == "" || req.IdempotencyKey == "" {
		return OperationResult{}, fmt.Errorf("%w: release requires request_id and idempotency_key", ErrInvalidPlan)
	}
	if req.ReservationID == "" {
		return OperationResult{}, fmt.Errorf("%w: release requires reservation_id", ErrInvalidPlan)
	}
	endpoint, err := c.endpoint(c.paths.Release, map[string]string{"reservation_id": req.ReservationID})
	if err != nil {
		return OperationResult{}, err
	}
	payload := releaseCallRequest{
		RequestID:      req.RequestID,
		IdempotencyKey: req.IdempotencyKey,
	}
	status, data, err := c.call(ctx, http.MethodPost, endpoint, c.billingTimeout, payload)
	if err != nil {
		return OperationResult{}, err
	}
	if status < 200 || status >= 300 {
		return OperationResult{}, classifyPlatformStatus(status, data)
	}
	return operationResultFromResponse(opRelease, data)
}

// GetOperation queries the result of a previous operation by its idempotency
// key. A 404 means "the platform has no record of the operation": that is a
// successful query with Found=false, not a transport error.
func (c *HTTPPlatformClient) GetOperation(ctx context.Context, idempotencyKey string) (result OperationResult, err error) {
	defer func() { c.observe(opOperation, err) }()
	if strings.TrimSpace(idempotencyKey) == "" {
		return OperationResult{}, fmt.Errorf("%w: operation query requires an idempotency_key", ErrInvalidPlan)
	}
	endpoint, err := c.endpoint(c.paths.Operation, map[string]string{"idempotency_key": idempotencyKey})
	if err != nil {
		return OperationResult{}, err
	}
	status, data, err := c.call(ctx, http.MethodGet, endpoint, c.billingTimeout, nil)
	if err != nil {
		return OperationResult{}, err
	}
	if status == http.StatusNotFound {
		return OperationResult{Found: false}, nil
	}
	if status < 200 || status >= 300 {
		return OperationResult{}, classifyPlatformStatus(status, data)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return OperationResult{Found: false}, nil
	}
	var response operationCallResponse
	if err := decodePlatformResponse(data, &response); err != nil {
		return OperationResult{}, invalidPlatformResult("operation response: " + err.Error())
	}
	found := true
	if response.Found != nil {
		found = *response.Found
	} else if response.Status == "" && response.ReservationID == "" && response.ErrorCode == "" {
		found = false
	}
	result = OperationResult{
		Found:         found,
		Operation:     response.Operation,
		Status:        response.Status,
		ReservationID: response.ReservationID,
		ErrorCode:     response.ErrorCode,
	}
	if response.AmountMinor != nil {
		result.AmountMinor = *response.AmountMinor
	}
	return result, nil
}

// --- internals -----------------------------------------------------------

// formatPlatformTime renders a settlement start instant on the wire. The zero
// value is omitted by the caller (omitempty) rather than sent as year 1.
func formatPlatformTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (c *HTTPPlatformClient) endpoint(template string, vars map[string]string) (string, error) {
	rendered := template
	for name, value := range vars {
		rendered = strings.ReplaceAll(rendered, "{"+name+"}", url.PathEscape(value))
	}
	if strings.ContainsAny(rendered, "{}") {
		return "", fmt.Errorf("billing: unresolved placeholder in platform path %q", template)
	}
	basePath := strings.TrimSuffix(c.base.EscapedPath(), "/")
	if !strings.HasPrefix(rendered, "/") {
		rendered = "/" + rendered
	}
	rawPath := basePath + rendered
	unescaped, err := url.PathUnescape(rawPath)
	if err != nil {
		return "", fmt.Errorf("billing: join platform path: %w", err)
	}
	endpoint := *c.base
	endpoint.Path = unescaped
	endpoint.RawPath = rawPath
	endpoint.RawQuery = ""
	endpoint.Fragment = ""
	return endpoint.String(), nil
}

func (c *HTTPPlatformClient) call(ctx context.Context, method, endpoint string, timeout time.Duration, body any) (int, []byte, error) {
	return c.callWithAuth(ctx, method, endpoint, timeout, body, nil)
}

func (c *HTTPPlatformClient) callWithAuth(ctx context.Context, method, endpoint string, timeout time.Duration, body any, sign func(*http.Request, []byte) error) (int, []byte, error) {
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var payload []byte
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, &PlatformError{Kind: PlatformKindRejected, Message: "encode platform request: " + err.Error()}
		}
		payload = encoded
	}
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	request, err := http.NewRequestWithContext(callCtx, method, endpoint, reader)
	if err != nil {
		return 0, nil, &PlatformError{Kind: PlatformKindUnavailable, Message: "build platform request: " + err.Error()}
	}
	request.Header.Set("Accept", "application/json")
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if c.serviceName != "" {
		request.Header.Set("X-Roost-Service", c.serviceName)
	}
	if sign != nil {
		if err := sign(request, payload); err != nil {
			return 0, nil, &PlatformError{Kind: PlatformKindUnavailable, Message: "could not sign platform request"}
		}
	} else if c.serviceToken != "" {
		request.Header.Set("X-Service-Token", c.serviceToken)
	}

	response, err := c.httpClient.Do(request)
	if err != nil {
		return 0, nil, transportPlatformError(callCtx, err)
	}
	defer response.Body.Close()
	data, readErr := io.ReadAll(io.LimitReader(response.Body, maxPlatformResponseBytes+1))
	if readErr != nil {
		return response.StatusCode, nil, &PlatformError{
			Kind:       PlatformKindUnknown,
			HTTPStatus: response.StatusCode,
			Retryable:  true,
			Message:    "read platform response: " + readErr.Error(),
		}
	}
	if len(data) > maxPlatformResponseBytes {
		return response.StatusCode, nil, &PlatformError{
			Kind:       PlatformKindUnknown,
			HTTPStatus: response.StatusCode,
			Retryable:  true,
			Message:    "platform response exceeds size limit",
		}
	}
	return response.StatusCode, data, nil
}

func (c *HTTPPlatformClient) observe(op string, err error) {
	result := platformResultOK
	if err != nil {
		result = "local_error"
		if perr, ok := asPlatformError(err); ok {
			result = string(perr.Kind)
			// Billing V2 mismatch codes get their own metric labels so a
			// transition-period drift is visible without grepping reconciliation
			// rows (contract §3 and §8).
			switch perr.Code {
			case CodeAmountMismatch, CodePriceVersionMismatch:
				result = perr.Code
			}
		}
	}
	c.metrics.PlatformCall(op, result)
}

func decodePlatformResponse(data []byte, out any) error {
	if len(bytes.TrimSpace(data)) == 0 {
		return errors.New("empty response body")
	}
	return json.Unmarshal(data, out)
}

func operationResultFromResponse(op string, data []byte) (OperationResult, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		// A bare 2xx is a positive acknowledgement of the mutating call.
		return OperationResult{Found: true, Operation: op}, nil
	}
	var response operationCallResponse
	if err := decodePlatformResponse(data, &response); err != nil {
		return OperationResult{}, invalidPlatformResult(op + " response: " + err.Error())
	}
	result := OperationResult{
		Found:         true,
		Operation:     response.Operation,
		Status:        response.Status,
		ReservationID: response.ReservationID,
		ErrorCode:     response.ErrorCode,
	}
	if result.Operation == "" {
		result.Operation = op
	}
	if response.AmountMinor != nil {
		if *response.AmountMinor < 0 {
			return OperationResult{}, invalidPlatformResult(op + " returned a negative amount_minor")
		}
		result.AmountMinor = *response.AmountMinor
	}
	switch strings.ToLower(response.Status) {
	case "", "ok", "succeeded", "settled", "released", "captured", "completed":
		return result, nil
	case "rejected", "declined", "failed", "insufficient_balance":
		return OperationResult{}, &PlatformError{Kind: PlatformKindRejected, Code: response.ErrorCode, Message: op + " status " + response.Status}
	case "conflict", "amount_mismatch":
		return OperationResult{}, &PlatformError{Kind: PlatformKindConflict, Code: response.ErrorCode, Message: op + " status " + response.Status}
	case "expired", "reservation_expired":
		return OperationResult{}, &PlatformError{Kind: PlatformKindExpired, Code: response.ErrorCode, Message: op + " status " + response.Status}
	default:
		// "pending", "processing" or an unrecognized status: the effect is not
		// confirmed, so the result is unknown and safe to retry by key.
		return OperationResult{}, &PlatformError{
			Kind:       PlatformKindUnknown,
			HTTPStatus: http.StatusOK,
			Retryable:  true,
			Code:       response.ErrorCode,
			Message:    op + " returned unconfirmed status " + response.Status,
		}
	}
}

func classifyPlatformStatus(status int, data []byte) *PlatformError {
	code, message := parsePlatformErrorBody(data)
	lowerCode := strings.ToLower(code)
	perr := &PlatformError{Code: code, HTTPStatus: status, Message: message}
	if perr.Message == "" {
		perr.Message = "platform returned HTTP " + http.StatusText(status)
	}

	switch {
	case strings.Contains(lowerCode, "expired"), strings.Contains(lowerCode, "lease_expired"):
		perr.Kind = PlatformKindExpired
		return perr
	case strings.Contains(lowerCode, "amount_mismatch"), strings.Contains(lowerCode, "price_version_mismatch"),
		strings.Contains(lowerCode, "conflict"), strings.Contains(lowerCode, "already_exists"):
		perr.Kind = PlatformKindConflict
		return perr
	case strings.Contains(lowerCode, "insufficient"), strings.Contains(lowerCode, "balance"), strings.Contains(lowerCode, "declined"):
		perr.Kind = PlatformKindRejected
		return perr
	case strings.Contains(lowerCode, "invalid_api_key"), strings.Contains(lowerCode, "unauthorized"),
		strings.Contains(lowerCode, "forbidden"), strings.Contains(lowerCode, "invalid_token"):
		perr.Kind = PlatformKindUnauthorized
		return perr
	case strings.Contains(lowerCode, "timeout"):
		perr.Kind = PlatformKindUnknown
		perr.Retryable = true
		return perr
	case strings.Contains(lowerCode, "unavailable"):
		perr.Kind = PlatformKindUnavailable
		perr.Retryable = true
		return perr
	}

	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		perr.Kind = PlatformKindUnauthorized
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		perr.Kind = PlatformKindUnknown
		perr.Retryable = true
	case http.StatusConflict:
		perr.Kind = PlatformKindConflict
	case http.StatusGone:
		perr.Kind = PlatformKindExpired
	case http.StatusTooManyRequests:
		perr.Kind = PlatformKindUnavailable
		perr.Retryable = true
	case http.StatusBadRequest, http.StatusPaymentRequired, http.StatusNotFound, http.StatusMethodNotAllowed,
		http.StatusNotAcceptable, http.StatusPreconditionFailed, http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity:
		perr.Kind = PlatformKindRejected
	default:
		switch {
		case status >= 300 && status < 400:
			perr.Kind = PlatformKindUnavailable
			perr.Retryable = true
		case status >= 500:
			perr.Kind = PlatformKindUnavailable
			perr.Retryable = true
		case status >= 400:
			perr.Kind = PlatformKindRejected
		default:
			perr.Kind = PlatformKindUnavailable
			perr.Retryable = true
		}
	}
	return perr
}

func parsePlatformErrorBody(data []byte) (code, message string) {
	if len(bytes.TrimSpace(data)) == 0 {
		return "", ""
	}
	var body platformErrorBody
	if err := json.Unmarshal(data, &body); err != nil {
		return "", ""
	}
	code = body.Error.Code
	if code == "" {
		code = body.Code
	}
	message = body.Error.Message
	if message == "" {
		message = body.Message
	}
	return strings.TrimSpace(code), strings.TrimSpace(message)
}

func transportPlatformError(ctx context.Context, err error) *PlatformError {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return &PlatformError{Kind: PlatformKindUnknown, Retryable: true, Message: "platform call timed out: " + err.Error()}
		}
		return &PlatformError{Kind: PlatformKindUnavailable, Message: "platform call canceled: " + err.Error()}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &PlatformError{Kind: PlatformKindUnknown, Retryable: true, Message: "platform call timed out: " + err.Error()}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &PlatformError{Kind: PlatformKindUnknown, Retryable: true, Message: "platform call timed out: " + err.Error()}
	}
	if errors.Is(err, context.Canceled) {
		return &PlatformError{Kind: PlatformKindUnavailable, Message: "platform call canceled: " + err.Error()}
	}
	return &PlatformError{Kind: PlatformKindUnknown, Retryable: true, Message: "platform transport failure: " + err.Error()}
}

// --- wire shapes (docs/integration-contract.md proposals) ----------------

type introspectCallRequest struct {
	APIKey string `json:"api_key"`
}

type introspectCallResponse struct {
	SubjectRef string `json:"subject_ref"`
	// UserID is optional: a platform that has not yet bound keys to users omits
	// it (or sends ""), and legacy keys stay subject_ref-scoped.
	UserID       string `json:"user_id"`
	BalanceMinor *int64 `json:"balance_minor"`
	Currency     string `json:"currency"`
	AsOf         string `json:"as_of"`
}

type reserveCallRequest struct {
	RequestID      string `json:"request_id"`
	IdempotencyKey string `json:"idempotency_key"`
	SubjectRef     string `json:"subject_ref"`
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency"`
	TTLSeconds     int64  `json:"ttl_seconds"`
	Reason         string `json:"reason,omitempty"`
	// PriceVersion is optional (billing V2 contract §4): when omitted the
	// console pins the lease to its current version.
	PriceVersion string `json:"price_version,omitempty"`
}

type reserveCallResponse struct {
	ReservationID   string `json:"reservation_id"`
	ExpiresAt       string `json:"expires_at"`
	AmountMinor     *int64 `json:"amount_minor"`
	AmountCredits   *int64 `json:"amount_credits"`
	PriceVersion    string `json:"price_version"`
	SettingsVersion string `json:"settings_version"`
}

type settleCallRequest struct {
	SettlementID   string `json:"settlement_id"`
	IdempotencyKey string `json:"idempotency_key"`
	AmountMinor    int64  `json:"amount_minor"`
	Currency       string `json:"currency,omitempty"`
	UsageStatus    string `json:"usage_status"`
	// ToolCharges is the shared Phase 2 breakdown. amount_minor above already
	// includes it. The field is omitted when empty so token-only settlements
	// keep their Phase 1 wire shape.
	ToolCharges []ToolCharge `json:"tool_charges,omitempty"`
	// Compression is the optional Phase 3 compression accounting object. It is
	// omitted when the request was not compressed, so the wire shape stays
	// backward compatible.
	Compression *CompressionAccounting `json:"compression,omitempty"`
	// Usage is either the legacy usage-stats object or, on the settle v2 path,
	// the contract token usage object. The adapter never sets both: UsageToken
	// wins and the stats object is sent as UsageStats.
	Usage *UsageStats `json:"usage,omitempty"`
	// UsageToken is the settle v2 contract usage object. It is a pointer so an
	// all-zero but meaningful object could still be sent; the service only sets
	// it when a v2 payload exists.
	UsageToken    *settleUsagePayload `json:"-"`
	UpstreamUsage *settleUsagePayload `json:"upstream_usage,omitempty"`
	// UsageStats is the additive usage-stats object on the settle v2 path.
	UsageStats *UsageStats `json:"usage_stats,omitempty"`
	// Settle v2 identity/price fields (contract §3).
	Model          string `json:"model,omitempty"`
	UpstreamID     string `json:"upstream_id,omitempty"`
	ProviderID     string `json:"provider_id,omitempty"`
	ProviderPlanID string `json:"provider_plan_id,omitempty"`
	StartedAt      string `json:"started_at,omitempty"`
	PriceVersion   string `json:"price_version,omitempty"`
	// Basis is the optional compression basis object.
	Basis *settleBasisPayload `json:"basis,omitempty"`
}

type settleUsagePayload struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
}

type settleBasisPayload struct {
	Mode              string `json:"mode"`
	BeforeInputTokens int64  `json:"before_input_tokens"`
	AfterInputTokens  int64  `json:"after_input_tokens"`
	SummaryCostMinor  int64  `json:"summary_cost_minor"`
	CacheLossMinor    int64  `json:"cache_loss_minor"`
}

// MarshalJSON resolves the two possible "usage" shapes: the settle v2 token
// object wins, otherwise the legacy usage-stats object is emitted under the same
// key. Everything else is the plain struct encoding.
func (r settleCallRequest) MarshalJSON() ([]byte, error) {
	type wire settleCallRequest
	payload := struct {
		wire
		Usage any `json:"usage,omitempty"`
	}{wire: wire(r)}
	switch {
	case r.UsageToken != nil:
		payload.Usage = r.UsageToken
	case r.Usage != nil:
		payload.Usage = r.Usage
	}
	return json.Marshal(payload)
}

type releaseCallRequest struct {
	RequestID      string `json:"request_id"`
	IdempotencyKey string `json:"idempotency_key"`
}

type operationCallResponse struct {
	Found         *bool  `json:"found"`
	Operation     string `json:"operation"`
	Status        string `json:"status"`
	ReservationID string `json:"reservation_id"`
	AmountMinor   *int64 `json:"amount_minor"`
	ErrorCode     string `json:"error_code"`
}

type platformErrorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
	Code    string `json:"code"`
	Message string `json:"message"`
}
