package acp

// Ports the preflight-reachable subset of src/external-summary-settings.ts:
// the EXPANDED-shape parser (parseExternalSummarySettings) plus its budget /
// concurrency / auto-fold validation and the endpoint trust guards
// (src/private-host.ts + the allowPrivateHttpProviders knob). The config-file
// syntax layer (parseExternalSummaryChain / expandExternalSummaryChain /
// expandExternalSummaryChainTolerant) is deliberately not ported: it resolves
// provider recipes from the proxy's config file, which is not part of this
// slice. Callers hand the expanded settings to ConfiguredSummaryPlan, exactly
// as the request Config rail does after expansion.

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
)

// SummaryConcurrencyDefault is SUMMARY_CONCURRENCY_DEFAULT.
const SummaryConcurrencyDefault = 4

// AUTO_FOLD constants.
const (
	AutoFoldTargetMin     = 8_192
	autoFoldTargetMax     = 10_000_000
	summaryConcurrencyMin = 1
	summaryConcurrencyMax = 32
)

// DefaultSummaryBudget mirrors SUMMARY_DEFAULT_BUDGET.
func DefaultSummaryBudget() SummaryBudget {
	return SummaryBudget{TotalTimeoutMS: 50_000, TargetTimeoutMS: 25_000, MaxSummaryBytes: 64 * 1024}
}

// ExternalSummaryTarget mirrors ExternalSummaryTarget (expanded shape).
type ExternalSummaryTarget struct {
	Name          string            `json:"name"`
	Protocol      PreflightProtocol `json:"protocol"`
	URL           string            `json:"url"`
	Model         string            `json:"model"`
	CredentialRef *string           `json:"credentialRef,omitempty"`
	APIKey        *string           `json:"apiKey,omitempty"`
	ContextWindow int               `json:"contextWindow"`
	OutputTokens  int               `json:"outputTokens"`
	Stream        bool              `json:"stream"`
}

// ExternalSummarySettings mirrors ExternalSummarySettings.
type ExternalSummarySettings struct {
	Enabled              bool                    `json:"enabled"`
	Targets              []ExternalSummaryTarget `json:"targets"`
	Budget               SummaryBudget           `json:"budget"`
	Concurrency          *int                    `json:"concurrency,omitempty"`
	AutoFold             *bool                   `json:"autoFold,omitempty"`
	AutoFoldTargetTokens *int                    `json:"autoFoldTargetTokens,omitempty"`
}

var summaryCredentialNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// ValidSummaryCredentialName mirrors validSummaryCredentialName.
func ValidSummaryCredentialName(value string) bool {
	return summaryCredentialNamePattern.MatchString(value)
}

// summarySettingObject is the TS `object()` helper: arrays rejected.
func summarySettingObject(value any) (map[string]any, error) {
	switch typed := value.(type) {
	case map[string]any:
		return typed, nil
	case *jsObject:
		return typed.asMap(), nil
	}
	return nil, errors.New("Expected an external summary object")
}

func summaryKnownKeys(value map[string]any, allowed []string) error {
	for key := range value {
		found := false
		for _, candidate := range allowed {
			if key == candidate {
				found = true
				break
			}
		}
		if !found {
			return errors.New("Unknown external summary setting; credentials must use credentialRef")
		}
	}
	return nil
}

func summaryBudgetInteger(value any, fallback int, minimum int, maximum int) (int, error) {
	result := fallback
	if value != nil {
		number, ok := jsonInteger(value)
		if !ok {
			return 0, errors.New("Invalid external summary budget")
		}
		result = number
	}
	if result < minimum || result > maximum {
		return 0, errors.New("Invalid external summary budget")
	}
	return result, nil
}

// jsonInteger mirrors a JS `typeof value === "number" && Number.isSafeInteger`
// read for decoded JSON (float64) and Go ints.
func jsonInteger(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case float64:
		if typed != float64(int64(typed)) {
			return 0, false
		}
		return int(typed), true
	}
	return 0, false
}

func summarySettingText(value any, limit int) (string, error) {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" || utf16Units(text) > limit {
		return "", errors.New("Invalid external summary target")
	}
	for _, r := range text {
		if r <= 0x1f || r == 0x7f {
			return "", errors.New("Invalid external summary target")
		}
	}
	return strings.TrimSpace(text), nil
}

func parseSummaryBudget(raw any) (SummaryBudget, error) {
	budgetObject := map[string]any{}
	if raw != nil {
		object, err := summarySettingObject(raw)
		if err != nil {
			return SummaryBudget{}, err
		}
		budgetObject = object
	}
	if err := summaryKnownKeys(budgetObject, []string{"totalTimeoutMs", "targetTimeoutMs", "maxSummaryBytes"}); err != nil {
		return SummaryBudget{}, err
	}
	defaults := DefaultSummaryBudget()
	totalTimeout, err := summaryBudgetInteger(budgetObject["totalTimeoutMs"], defaults.TotalTimeoutMS, 100, 600_000)
	if err != nil {
		return SummaryBudget{}, err
	}
	targetFallback := defaults.TargetTimeoutMS
	if totalTimeout < targetFallback {
		targetFallback = totalTimeout
	}
	targetTimeout, err := summaryBudgetInteger(budgetObject["targetTimeoutMs"], targetFallback, 100, totalTimeout)
	if err != nil {
		return SummaryBudget{}, err
	}
	maxSummaryBytes, err := summaryBudgetInteger(budgetObject["maxSummaryBytes"], defaults.MaxSummaryBytes, 128, 1024*1024)
	if err != nil {
		return SummaryBudget{}, err
	}
	return SummaryBudget{TotalTimeoutMS: totalTimeout, TargetTimeoutMS: targetTimeout, MaxSummaryBytes: maxSummaryBytes}, nil
}

func parseSummaryConcurrency(settings map[string]any) (*int, error) {
	value, present := settings["concurrency"]
	if !present {
		return nil, nil
	}
	number, ok := jsonInteger(value)
	if !ok || number < summaryConcurrencyMin || number > summaryConcurrencyMax {
		return nil, fmt.Errorf("External summary concurrency must be an integer between %d and %d", summaryConcurrencyMin, summaryConcurrencyMax)
	}
	return &number, nil
}

func parseSummaryAutoFold(settings map[string]any) (*bool, *int, error) {
	var autoFold *bool
	if value, present := settings["autoFold"]; present {
		flag, ok := value.(bool)
		if !ok {
			return nil, nil, errors.New("External summary autoFold must be boolean")
		}
		autoFold = &flag
	}
	var target *int
	if value, present := settings["autoFoldTargetTokens"]; present {
		number, ok := jsonInteger(value)
		if !ok || number < AutoFoldTargetMin || number > autoFoldTargetMax {
			return nil, nil, fmt.Errorf("External summary autoFoldTargetTokens must be an integer between %d and %d", AutoFoldTargetMin, autoFoldTargetMax)
		}
		target = &number
	}
	if autoFold == nil || !*autoFold {
		return nil, nil, nil
	}
	return autoFold, target, nil
}

// loopbackHostnames mirrors LOOPBACK_HOSTNAMES (WHATWG hostname form; IPv6
// keeps its brackets).
var loopbackHostnames = []string{"localhost", "127.0.0.1", "[::1]"}

func whatwgHostname(parsed *url.URL) string {
	host := strings.ToLower(parsed.Host)
	if strings.HasPrefix(host, "[") {
		if end := strings.IndexByte(host, ']'); end >= 0 {
			return host[:end+1]
		}
	}
	return strings.ToLower(parsed.Hostname())
}

func isPrivateIPv4(host string) bool {
	parts := strings.Split(host, ".")
	if len(parts) != 4 {
		return false
	}
	values := [4]int{}
	for index, part := range parts {
		number, ok := atoiSafe(part)
		if !ok {
			return false
		}
		values[index] = number
	}
	a, b := values[0], values[1]
	if a == 127 || a == 10 || a == 0 {
		return true
	}
	if a == 172 && b >= 16 && b <= 31 {
		return true
	}
	if a == 192 && b == 168 {
		return true
	}
	if a == 169 && b == 254 {
		return true
	}
	return false
}

func atoiSafe(text string) (int, bool) {
	if text == "" || len(text) > 3 {
		return 0, false
	}
	value := 0
	for _, r := range text {
		if r < '0' || r > '9' {
			return 0, false
		}
		value = value*10 + int(r-'0')
	}
	return value, true
}

// IsPrivateHostname mirrors isPrivateHostname.
func IsPrivateHostname(hostname string) bool {
	host := strings.ToLower(hostname)
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".internal") {
		return true
	}
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	if strings.Contains(host, ":") {
		if host == "::1" || host == "::" {
			return true
		}
		first := strings.SplitN(host, ":", 2)[0]
		if regexp.MustCompile(`^f[cd]`).MatchString(first) {
			return true
		}
		if regexp.MustCompile(`^fe[89ab]`).MatchString(first) {
			return true
		}
		if match := regexp.MustCompile(`::ffff:(\d+\.\d+\.\d+\.\d+)$`).FindStringSubmatch(host); match != nil {
			return isPrivateIPv4(match[1])
		}
		if match := regexp.MustCompile(`::ffff:([0-9a-f]{1,4}):([0-9a-f]{1,4})$`).FindStringSubmatch(host); match != nil {
			w1 := parseHex(match[1])
			w2 := parseHex(match[2])
			return isPrivateIPv4(fmt.Sprintf("%d.%d.%d.%d", w1>>8, w1&0xff, w2>>8, w2&0xff))
		}
		return false
	}
	if regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`).MatchString(host) {
		return isPrivateIPv4(host)
	}
	return false
}

func parseHex(text string) int {
	value := 0
	for _, r := range text {
		switch {
		case r >= '0' && r <= '9':
			value = value*16 + int(r-'0')
		case r >= 'a' && r <= 'f':
			value = value*16 + int(r-'a') + 10
		case r >= 'A' && r <= 'F':
			value = value*16 + int(r-'A') + 10
		}
	}
	return value
}

// AllowPrivateHTTPProviders mirrors allowPrivateHttpProviders: the env knob
// only (the config-file tier is out of this slice).
func AllowPrivateHTTPProviders() bool {
	raw, ok := os.LookupEnv("BILI_ALLOW_PRIVATE_HTTP_PROVIDERS")
	if !ok {
		return false
	}
	return raw == "1" || raw == "true"
}

// PlainHTTPTrusted mirrors plainHttpTrusted.
func PlainHTTPTrusted(parsed *url.URL, allowPrivate bool) bool {
	hostname := whatwgHostname(parsed)
	for _, loopback := range loopbackHostnames {
		if hostname == loopback {
			return true
		}
	}
	return allowPrivate && IsPrivateHostname(hostname)
}

// encodeURIComponent mirrors JavaScript's encodeURIComponent.
func encodeURIComponent(text string) string {
	var builder strings.Builder
	for _, b := range []byte(text) {
		if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') ||
			b == '-' || b == '_' || b == '.' || b == '!' || b == '~' || b == '*' || b == '\'' || b == '(' || b == ')' {
			builder.WriteByte(b)
			continue
		}
		fmt.Fprintf(&builder, "%%%02X", b)
	}
	return builder.String()
}

func summaryEndpointUsable(parsed *url.URL) bool {
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && PlainHTTPTrusted(parsed, AllowPrivateHTTPProviders())) {
		return false
	}
	if parsed.User != nil || parsed.Fragment != "" {
		return false
	}
	for key := range parsed.Query() {
		if key != "alt" {
			return false
		}
	}
	if strings.Contains(parsed.Path, "/bili/") || strings.HasPrefix(parsed.Path, "/__bili/") {
		return false
	}
	return true
}

// ParseExternalSummarySettings mirrors
// parseExternalSummarySettings(value, {inlineKeys}).
func ParseExternalSummarySettings(value any, inlineKeys bool) (ExternalSummarySettings, error) {
	if settings, ok := value.(ExternalSummarySettings); ok {
		return settings, nil
	}
	if settings, ok := value.(*ExternalSummarySettings); ok && settings != nil {
		return *settings, nil
	}
	settings, err := summarySettingObject(value)
	if err != nil {
		return ExternalSummarySettings{}, err
	}
	allowed := []string{"enabled", "targets", "budget", "concurrency", "autoFold", "autoFoldTargetTokens"}
	if err := summaryKnownKeys(settings, allowed); err != nil {
		return ExternalSummarySettings{}, err
	}
	if enabledValue, present := settings["enabled"]; present {
		if _, ok := enabledValue.(bool); !ok {
			return ExternalSummarySettings{}, errors.New("External summary enabled must be boolean")
		}
	}
	enabled := settings["enabled"] == true
	if !enabled {
		return ExternalSummarySettings{Enabled: false, Targets: []ExternalSummaryTarget{}, Budget: DefaultSummaryBudget()}, nil
	}
	targetsValue := settings["targets"]
	var values []any
	if targetsValue != nil {
		array, ok := asArray(targetsValue)
		if !ok {
			return ExternalSummarySettings{}, errors.New("External summary targets must be an array")
		}
		values = array
	}
	if len(values) == 0 || len(values) > 16 {
		return ExternalSummarySettings{}, errors.New("External summary requires 1 to 16 targets when enabled")
	}
	names := map[string]struct{}{}
	targets := make([]ExternalSummaryTarget, 0, len(values))
	for _, raw := range values {
		target, err := summarySettingObject(raw)
		if err != nil {
			return ExternalSummarySettings{}, err
		}
		targetKeys := []string{"name", "protocol", "url", "model", "credentialRef", "contextWindow", "outputTokens", "stream"}
		if inlineKeys {
			targetKeys = append(targetKeys, "apiKey")
		}
		if err := summaryKnownKeys(target, targetKeys); err != nil {
			return ExternalSummarySettings{}, err
		}
		name, err := summarySettingText(target["name"], 64)
		if err != nil {
			return ExternalSummarySettings{}, errors.New("Invalid external summary target")
		}
		if !ValidSummaryCredentialName(name) {
			return ExternalSummarySettings{}, errors.New("External summary target names must be unique identifiers")
		}
		if _, seen := names[name]; seen {
			return ExternalSummarySettings{}, errors.New("External summary target names must be unique identifiers")
		}
		names[name] = struct{}{}
		protocol, _ := target["protocol"].(string)
		if protocol != "anthropic" && protocol != "openai" && protocol != "responses" && protocol != "google" {
			return ExternalSummarySettings{}, errors.New("Invalid external summary protocol")
		}
		endpoint, err := summarySettingText(target["url"], 2048)
		if err != nil {
			return ExternalSummarySettings{}, errors.New("Invalid external summary endpoint")
		}
		parsed, parseErr := url.Parse(endpoint)
		if parseErr != nil {
			return ExternalSummarySettings{}, errors.New("Invalid external summary endpoint")
		}
		if !summaryEndpointUsable(parsed) {
			return ExternalSummarySettings{}, errors.New("Invalid external summary endpoint; use HTTPS and no embedded credentials or proxy recursion")
		}
		var apiKey *string
		if inlineKeys {
			if rawKey, present := target["apiKey"]; present {
				key, ok := rawKey.(string)
				if !ok || key == "" || utf16Units(key) > 8192 {
					return ExternalSummarySettings{}, errors.New("Invalid external summary api key")
				}
				for _, r := range key {
					if r <= 0x20 || r == 0x7f {
						return ExternalSummarySettings{}, errors.New("Invalid external summary api key")
					}
				}
				apiKey = &key
			}
		}
		if apiKey != nil && target["credentialRef"] != nil {
			return ExternalSummarySettings{}, errors.New("External summary target carries both apiKey and credentialRef — exactly one credential is allowed")
		}
		var credentialRef *string
		if apiKey == nil {
			ref, err := summarySettingText(target["credentialRef"], 128)
			if err != nil {
				return ExternalSummarySettings{}, errors.New("Invalid external summary credential reference")
			}
			validEnv := regexp.MustCompile(`^env:[A-Za-z_][A-Za-z0-9_]*$`).MatchString(ref)
			validSecret := strings.HasPrefix(ref, "secret:") && ValidSummaryCredentialName(ref[7:])
			if !validEnv && !validSecret {
				return ExternalSummarySettings{}, errors.New("Invalid external summary credential reference")
			}
			credentialRef = &ref
		}
		contextWindow := 128_000
		if rawWindow, present := target["contextWindow"]; present {
			number, ok := jsonInteger(rawWindow)
			if !ok || number < 2048 || number > 10_000_000 {
				return ExternalSummarySettings{}, errors.New("Invalid external summary budget")
			}
			contextWindow = number
		}
		outputFallback := contextWindow / 4
		if outputFallback > 8192 {
			outputFallback = 8192
		}
		outputTokens := outputFallback
		if rawOutput, present := target["outputTokens"]; present {
			number, ok := jsonInteger(rawOutput)
			if !ok || number < 128 || number >= contextWindow {
				return ExternalSummarySettings{}, errors.New("Invalid external summary budget")
			}
			outputTokens = number
		}
		stream := false
		if rawStream, present := target["stream"]; present {
			flag, ok := rawStream.(bool)
			if !ok {
				return ExternalSummarySettings{}, errors.New("External summary stream must be boolean")
			}
			stream = flag
		}
		model, err := summarySettingText(target["model"], 200)
		if err != nil {
			return ExternalSummarySettings{}, errors.New("Invalid external summary target")
		}
		if protocol == "google" {
			suffix := "generateContent"
			if stream {
				suffix = "streamGenerateContent"
			}
			expected := "/models/" + encodeURIComponent(strings.TrimPrefix(model, "models/")) + ":" + suffix
			if !strings.HasSuffix(parsed.Path, expected) {
				return ExternalSummarySettings{}, errors.New("Google summary endpoint must match the model and stream mode")
			}
		}
		item := ExternalSummaryTarget{
			Name: name, Protocol: PreflightProtocol(protocol), URL: parsed.String(), Model: model,
			CredentialRef: credentialRef, APIKey: apiKey,
			ContextWindow: contextWindow, OutputTokens: outputTokens, Stream: stream,
		}
		targets = append(targets, item)
	}
	budget, err := parseSummaryBudget(settings["budget"])
	if err != nil {
		return ExternalSummarySettings{}, err
	}
	concurrency, err := parseSummaryConcurrency(settings)
	if err != nil {
		return ExternalSummarySettings{}, err
	}
	autoFold, autoFoldTarget, err := parseSummaryAutoFold(settings)
	if err != nil {
		return ExternalSummarySettings{}, err
	}
	return ExternalSummarySettings{
		Enabled: true, Targets: targets, Budget: budget,
		Concurrency: concurrency, AutoFold: autoFold, AutoFoldTargetTokens: autoFoldTarget,
	}, nil
}
