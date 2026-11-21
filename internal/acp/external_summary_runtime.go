package acp

// Ports src/external-summary-runtime.ts: the per-request ConfiguredSummaryPlan
// and the process-wide executor. The shared executor is a package global sized
// SUMMARY_CONCURRENCY_DEFAULT, mirroring upstream's module-level singleton
// (unsynchronized module state is replaced by the executor's own mutex).

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// DefaultSummaryExecutor is the process-wide executor (`const executor`).
var DefaultSummaryExecutor = NewExternalSummaryExecutor(SummaryConcurrencyDefault)

var summaryCandidateWarningsMu sync.Mutex
var seenSummaryCandidateWarnings = map[string]struct{}{}

// SummaryPlanStats mirrors the `stats` record on ConfiguredSummaryPlan.
type SummaryPlanStats struct {
	Calls    int
	Attempts int
}

// SummaryPlanOptions carries the Go seams for plan construction: credential
// store, environment, transport, logger and session id.
type SummaryPlanOptions struct {
	Store     *SummaryCredentialStore
	Env       map[string]string
	Transport HTTPDoer
	Log       func(level string, message string)
	SessionID string
}

// ConfiguredSummaryPlan mirrors ConfiguredSummaryPlan.
type ConfiguredSummaryPlan struct {
	settings   ExternalSummarySettings
	candidates []SummaryCandidate
	sessionID  string
	statsMu    sync.Mutex
	stats      SummaryPlanStats
}

// Settings returns the parsed settings (read-only view).
func (plan *ConfiguredSummaryPlan) Settings() ExternalSummarySettings { return plan.settings }

// Stats mirrors the public `stats` record.
func (plan *ConfiguredSummaryPlan) Stats() SummaryPlanStats {
	plan.statsMu.Lock()
	defer plan.statsMu.Unlock()
	return plan.stats
}

// Summarize mirrors ConfiguredSummaryPlan.summarize.
func (plan *ConfiguredSummaryPlan) Summarize(ctx context.Context, work []SummaryWork) ExternalSummaryBatchResult {
	options := &SummaryPoolOptions{Concurrency: plan.settings.Concurrency}
	batch := DefaultSummaryExecutor.ExecuteBatch(ctx, work, plan.candidates, plan.settings.Budget, options)
	plan.statsMu.Lock()
	plan.stats.Calls++
	for _, item := range batch.Results {
		plan.stats.Attempts += len(item.Attempts)
	}
	plan.statsMu.Unlock()
	return batch
}

func summaryProxyURLFromEnv(env map[string]string) *string {
	value := ""
	if env != nil {
		value = env["BILI_UPSTREAM_PROXY"]
	} else {
		value = os.Getenv("BILI_UPSTREAM_PROXY")
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

// NewConfiguredSummaryPlan mirrors `new ConfiguredSummaryPlan(raw, store, env,
// sessionId)`: it re-parses the expanded settings (so a hand-built rail value
// gets the same validation), resolves credentials, and builds one HTTP
// candidate per target. Invalid settings return an error (upstream throws).
func NewConfiguredSummaryPlan(raw any, options SummaryPlanOptions) (*ConfiguredSummaryPlan, error) {
	settings, err := ParseExternalSummarySettings(raw, true)
	if err != nil {
		return nil, err
	}
	plan := &ConfiguredSummaryPlan{settings: settings, sessionID: options.SessionID}
	store := options.Store
	if store == nil {
		store = DefaultSummaryCredentialStore(options.Env)
	}
	env := options.Env
	if options.Transport == nil {
		options.Transport = DefaultHTTPDoer
	}
	proxyURL := summaryProxyURLFromEnv(env)
	jsonResponseBytes := settings.Budget.MaxSummaryBytes*4 + 65536
	plan.candidates = make([]SummaryCandidate, 0, len(settings.Targets))
	for _, target := range settings.Targets {
		candidate, err := buildSummaryCandidate(target, store, proxyURL, jsonResponseBytes, settings.Budget, options)
		if err != nil {
			reason := err.Error()
			signature := target.Name + "|" + reason
			summaryCandidateWarningsMu.Lock()
			_, seen := seenSummaryCandidateWarnings[signature]
			seenSummaryCandidateWarnings[signature] = struct{}{}
			summaryCandidateWarningsMu.Unlock()
			if !seen && options.Log != nil {
				options.Log("warn", "[external-summary] candidate "+target.Name+" unavailable: "+reason+" — it will be skipped until fixed")
			}
			plan.candidates = append(plan.candidates, SummaryCandidateFunc(func(context.Context, SummaryWork) (string, error) {
				return "", errSummaryCandidateUnavailable
			}))
			continue
		}
		plan.candidates = append(plan.candidates, candidate)
	}
	return plan, nil
}

func buildSummaryCandidate(target ExternalSummaryTarget, store *SummaryCredentialStore, proxyURL *string, jsonResponseBytes int, planBudget SummaryBudget, options SummaryPlanOptions) (SummaryCandidate, error) {
	key := ""
	if target.APIKey != nil {
		key = *target.APIKey
	} else {
		reference := ""
		if target.CredentialRef != nil {
			reference = *target.CredentialRef
		}
		value, present, err := store.Resolve(reference)
		if err != nil {
			return nil, err
		}
		if !present || value == "" {
			label := target.CredentialRef
			text := "(none)"
			if label != nil {
				text = *label
			}
			return nil, errSummaryCredentialUnresolved(text)
		}
		key = value
	}
	headers := map[string]string{}
	switch target.Protocol {
	case ProtocolAnthropic:
		headers["x-api-key"] = key
	case ProtocolGoogle:
		headers["x-goog-api-key"] = key
	default:
		headers["authorization"] = "Bearer " + key
	}
	responseBytes := jsonResponseBytes
	if target.Stream {
		if minimum := 8 * 1024 * 1024; minimum > responseBytes {
			responseBytes = minimum
		}
	}
	stream := target.Stream
	contextWindow := target.ContextWindow
	outputTokens := target.OutputTokens
	sessionID := options.SessionID
	return CreateSummaryHTTPCandidate(SummaryHTTPTarget{
		Protocol: target.Protocol, URL: target.URL, Model: target.Model, Headers: headers,
		Stream: &stream, ContextWindow: &contextWindow, OutputTokens: &outputTokens,
		ProxyURL: proxyURL, SessionID: &sessionID,
	}, responseBytes, &planBudget, options.Transport, options.Log)
}

// errSummaryCandidateUnavailable mirrors the placeholder candidate's refusal.
var errSummaryCandidateUnavailable = &summaryPlanError{"External summary candidate unavailable"}

type summaryPlanError struct{ message string }

func (e *summaryPlanError) Error() string { return e.message }

func errSummaryCredentialUnresolved(reference string) error {
	return &summaryPlanError{"credential " + reference + " did not resolve to a value"}
}

// DefaultSummaryCredentialStore is the Go shape of
// `${configFile()}.summary-credentials.json`: BILI_SUMMARY_CREDENTIALS_FILE
// overrides, otherwise `~/.bili.json.summary-credentials.json`. The proxy's
// config-file module is out of scope (documented).
func DefaultSummaryCredentialStore(env map[string]string) *SummaryCredentialStore {
	path := ""
	if env != nil {
		path = env["BILI_SUMMARY_CREDENTIALS_FILE"]
	} else {
		path = os.Getenv("BILI_SUMMARY_CREDENTIALS_FILE")
	}
	if strings.TrimSpace(path) == "" {
		home, err := os.UserHomeDir()
		if err == nil {
			path = filepath.Join(home, ".bili.json.summary-credentials.json")
		}
	}
	return NewSummaryCredentialStore(path, env)
}

// ConfiguredSummaryPlanFromRail mirrors configuredSummaryPlan: nil when the
// rail value is not an object or the chain is not enabled; invalid settings
// return an error (never a silent fallback to main-model summaries).
func ConfiguredSummaryPlanFromRail(raw any, sessionID string) (*ConfiguredSummaryPlan, error) {
	object, ok := asObject(raw)
	if !ok || object["enabled"] != true {
		return nil, nil
	}
	return NewConfiguredSummaryPlan(raw, SummaryPlanOptions{SessionID: sessionID})
}
