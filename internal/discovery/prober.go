package discovery

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/JingxuanC/relay-aggregator/internal/upstream"
)

const (
	defaultTimeout   = 10 * time.Second
	defaultMaxBody   = 2 << 20
	defaultUserAgent = "relay-aggregator-discovery/0.1"
)

// ProberOptions configures the discovery HTTP client.
type ProberOptions struct {
	Timeout      time.Duration
	Policy       upstream.IPPolicy
	Resolver     upstream.IPResolver
	TLSConfig    *tls.Config
	MaxBodyBytes int64
	UserAgent    string
}

// Prober performs read-only discovery against candidate stations.
type Prober struct {
	client    *http.Client
	policy    upstream.IPPolicy
	timeout   time.Duration
	maxBody   int64
	userAgent string
}

// NewProber builds the discovery prober. The transport uses the same SSRF and
// DNS-rebinding protections as the upstream client.
func NewProber(opts ProberOptions) (*Prober, error) {
	transport, err := upstream.NewSafeTransport(upstream.SafeTransportOptions{
		Policy:    opts.Policy,
		Resolver:  opts.Resolver,
		TLSConfig: opts.TLSConfig,
	})
	if err != nil {
		return nil, err
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	maxBody := opts.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxBody
	}
	userAgent := opts.UserAgent
	if userAgent == "" {
		userAgent = defaultUserAgent
	}
	policy := opts.Policy
	if policy == nil {
		policy = upstream.NewStrictIPPolicy()
	}
	return &Prober{
		client: &http.Client{
			Transport: transport,
			Timeout:   timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("discovery: redirects are not followed")
			},
		},
		policy:    policy,
		timeout:   timeout,
		maxBody:   maxBody,
		userAgent: userAgent,
	}, nil
}

// Ratio is the raw pricing metadata exposed by a NewAPI/OneAPI-style
// station's /api/pricing endpoint. The values are ratios, not money; they are
// reported for review and are never turned into billing prices automatically.
type Ratio struct {
	ModelName       string  `json:"model_name"`
	QuotaType       int     `json:"quota_type"`
	ModelRatio      float64 `json:"model_ratio"`
	CompletionRatio float64 `json:"completion_ratio"`
	ModelPrice      float64 `json:"model_price"`
}

// PricingReport is the result of one /api/pricing probe.
type PricingReport struct {
	Available bool
	Latency   time.Duration
	Ratios    map[string]Ratio
	Note      string
}

// ChatReport is the result of one optional verification chat request.
type ChatReport struct {
	Model        string
	HTTPStatus   int
	Latency      time.Duration
	InputTokens  int64
	OutputTokens int64
	Err          string
}

// Report is the discovery result of one station.
type Report struct {
	Seed          Seed
	BaseURL       string
	Reachable     bool
	Models        []string
	ModelsLatency time.Duration
	Pricing       *PricingReport
	Chat          *ChatReport
	Err           string
}

// DiscoverOptions selects the optional discovery steps.
type DiscoverOptions struct {
	// FetchPricing probes the station's /api/pricing endpoint.
	FetchPricing bool
	// ChatModel sends one small chat completion with this model to verify the
	// station. Empty means no verification request.
	ChatModel string
	// ChatMaxTokens bounds the verification response. Defaults to 8.
	ChatMaxTokens int64
}

// Discover runs model discovery (and the optional pricing/chat probes) for one
// seed. It never returns an error: failures are recorded on the report so one
// bad station does not stop a batch.
func (p *Prober) Discover(ctx context.Context, seed Seed, opts DiscoverOptions) Report {
	report := Report{Seed: seed, BaseURL: seed.BaseURL}
	base, err := p.baseURL(seed.BaseURL)
	if err != nil {
		report.Err = err.Error()
		return report
	}
	key := os.Getenv(seed.KeyEnv)

	models, latency, err := p.listModels(ctx, base, key)
	if err != nil {
		report.Err = err.Error()
		return report
	}
	report.Reachable = true
	report.Models = models
	report.ModelsLatency = latency

	if opts.FetchPricing {
		report.Pricing = p.fetchPricing(ctx, base, key)
	}
	model := opts.ChatModel
	if model == "" && len(models) > 0 {
		model = models[0]
	}
	if model != "" {
		chat := p.checkChat(ctx, base, key, model, opts.ChatMaxTokens)
		report.Chat = &chat
	}
	return report
}

func (p *Prober) baseURL(raw string) (*url.URL, error) {
	if err := upstream.ValidateBaseURL(raw, p.policy); err != nil {
		return nil, err
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("discovery: parse base URL: %w", err)
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	if !strings.HasSuffix(parsed.Path, "/v1") {
		parsed.Path += "/v1"
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed, nil
}

func (p *Prober) listModels(ctx context.Context, base *url.URL, key string) ([]string, time.Duration, error) {
	modelsURL := *base
	modelsURL.Path += "/models"
	status, body, latency, err := p.get(ctx, modelsURL.String(), key)
	if err != nil {
		return nil, latency, fmt.Errorf("discovery: list models: %w", err)
	}
	if status != http.StatusOK {
		return nil, latency, fmt.Errorf("discovery: list models: unexpected HTTP %d: %s", status, sanitizeBody(body))
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, latency, fmt.Errorf("discovery: list models: invalid JSON: %w", err)
	}
	seen := make(map[string]bool, len(payload.Data))
	models := make([]string, 0, len(payload.Data))
	for _, item := range payload.Data {
		id := strings.TrimSpace(item.ID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		models = append(models, id)
	}
	sort.Strings(models)
	if len(models) == 0 {
		return nil, latency, errors.New("discovery: list models: station returned no models")
	}
	return models, latency, nil
}

// fetchPricing probes the NewAPI/OneAPI-style /api/pricing endpoint on the
// station origin. A missing endpoint is not an error: the price is not part of
// the standard OpenAI protocol.
func (p *Prober) fetchPricing(ctx context.Context, base *url.URL, key string) *PricingReport {
	report := &PricingReport{Ratios: make(map[string]Ratio)}
	origin := *base
	origin.Path = "/api/pricing"
	origin.RawQuery = ""
	origin.Fragment = ""
	status, body, latency, err := p.get(ctx, origin.String(), key)
	report.Latency = latency
	if err != nil {
		report.Note = "pricing endpoint unavailable: " + err.Error()
		return report
	}
	if status != http.StatusOK {
		report.Note = fmt.Sprintf("pricing endpoint returned HTTP %d", status)
		return report
	}
	var payload struct {
		Success *bool   `json:"success"`
		Data    []Ratio `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		report.Note = "pricing endpoint returned invalid JSON"
		return report
	}
	if payload.Success != nil && !*payload.Success {
		report.Note = "pricing endpoint reported success=false"
		return report
	}
	for _, ratio := range payload.Data {
		if strings.TrimSpace(ratio.ModelName) == "" {
			continue
		}
		report.Ratios[ratio.ModelName] = ratio
	}
	report.Available = len(report.Ratios) > 0
	if !report.Available {
		report.Note = "pricing endpoint returned no model ratios"
	}
	return report
}

func (p *Prober) checkChat(ctx context.Context, base *url.URL, key, model string, maxTokens int64) ChatReport {
	if maxTokens <= 0 {
		maxTokens = 8
	}
	chatURL := *base
	chatURL.Path += "/chat/completions"
	payload := map[string]any{
		"model":      model,
		"max_tokens": maxTokens,
		"messages": []map[string]string{
			{"role": "user", "content": "ping"},
		},
	}
	raw, err := json.Marshal(payload)
	report := ChatReport{Model: model}
	if err != nil {
		report.Err = "cannot encode verification request"
		return report
	}
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL.String(), bytes.NewReader(raw))
	if err != nil {
		report.Err = "cannot build verification request"
		return report
	}
	p.setHeaders(req, key)
	resp, err := p.client.Do(req)
	report.Latency = time.Since(start)
	if err != nil {
		report.Err = "request failed: " + err.Error()
		return report
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, p.maxBody))
	report.HTTPStatus = resp.StatusCode
	if resp.StatusCode != http.StatusOK {
		report.Err = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, sanitizeBody(body))
		return report
	}
	var completion struct {
		Choices []json.RawMessage `json:"choices"`
		Usage   struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &completion); err != nil || len(completion.Choices) == 0 {
		report.Err = "response is not an OpenAI-compatible completion"
		return report
	}
	report.InputTokens = completion.Usage.PromptTokens
	report.OutputTokens = completion.Usage.CompletionTokens
	return report
}

func (p *Prober) get(ctx context.Context, rawURL, key string) (int, []byte, time.Duration, error) {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, 0, err
	}
	p.setHeaders(req, key)
	resp, err := p.client.Do(req)
	latency := time.Since(start)
	if err != nil {
		return 0, nil, latency, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, p.maxBody))
	if err != nil {
		return resp.StatusCode, nil, latency, err
	}
	return resp.StatusCode, body, latency, nil
}

func (p *Prober) setHeaders(req *http.Request, key string) {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", p.userAgent)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
}

// sanitizeBody truncates a response body for an error message. It removes
// lines that look like key material so a station echo cannot leak secrets.
func sanitizeBody(body []byte) string {
	const maxLen = 200
	text := strings.TrimSpace(string(body))
	for _, marker := range []string{"sk-", "Bearer "} {
		if index := strings.Index(text, marker); index >= 0 {
			text = text[:index] + "[redacted]"
		}
	}
	if len(text) > maxLen {
		text = text[:maxLen] + "..."
	}
	return text
}
