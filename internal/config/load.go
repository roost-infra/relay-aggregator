package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// Defaults for fields that are allowed to be omitted. They are applied by
// Parse/LoadFile before validation; Validate itself never fills in values, so
// an explicitly written zero is still rejected.
const (
	defaultFailureThreshold  = 5
	defaultFailureRatioBPS   = 5000
	defaultCircuitWindow     = 30 * time.Second
	defaultMinRequests       = 10
	defaultCooldown          = 30 * time.Second
	defaultHalfOpenSuccesses = 2
)

// LoadFile reads path, decodes it strictly and validates the result.
func LoadFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("config: load %s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes and validates a YAML document. Unknown fields are rejected.
func Parse(data []byte) (*Config, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, errors.New("config: document is empty")
	}

	// First pass: keep the document tree so defaults can be applied only for
	// keys the operator actually omitted. A YAML zero and an absent key must
	// stay distinguishable (an explicit failure_threshold: 0 is an error).
	var document yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&document); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("config: document is empty")
		}
		return nil, fmt.Errorf("config: decode: %w", err)
	}
	var extra yaml.Node
	switch err := dec.Decode(&extra); {
	case err == nil:
		return nil, errors.New("config: multiple YAML documents are not supported")
	case errors.Is(err, io.EOF):
		// Expected: exactly one document.
	default:
		return nil, fmt.Errorf("config: decode: %w", err)
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) == 0 {
		return nil, errors.New("config: document is empty")
	}

	// Second pass: strict decode. KnownFields rejects any key that is not
	// declared on the corresponding struct, including a misspelled security
	// or billing option.
	cfg := &Config{}
	strict := yaml.NewDecoder(bytes.NewReader(data))
	strict.KnownFields(true)
	if err := strict.Decode(cfg); err != nil {
		return nil, fmt.Errorf("config: decode: %w", err)
	}

	applyDefaults(cfg, document.Content[0])
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Checksum returns a stable hex digest of the validated configuration. It is
// used as the config_version recorded on requests and price snapshots.
func (c *Config) Checksum() (string, error) {
	if c == nil {
		return "", errors.New("config: checksum of nil configuration")
	}
	if err := c.Validate(); err != nil {
		return "", err
	}
	payload, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("config: checksum: %w", err)
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// applyDefaults fills in documented defaults for keys that are absent from the
// decoded document. root is the mapping node of the YAML document.
func applyDefaults(c *Config, root *yaml.Node) {
	if root == nil || root.Kind != yaml.MappingNode {
		return
	}

	if !hasPath(root, "platform", "fail_closed") {
		c.Platform.FailClosed = true
	}
	if !hasPath(root, "billing", "rounding") {
		c.Billing.Rounding = RoundingHalfAwayFromZero
	}
	if !hasPath(root, "billing", "require_max_tokens") {
		c.Billing.RequireMaxTokens = true
	}
	if !hasPath(root, "routing", "price_source") {
		c.Routing.PriceSource = PriceSourceConfigured
	}
	if !hasPath(root, "routing", "default_strategy") {
		c.Routing.DefaultStrategy = StrategyCheapest
	}
	if !hasPath(root, "routing", "reject_stream") {
		c.Routing.RejectStream = true
	}
	if !hasPath(root, "routing", "no_price_policy") {
		c.Routing.NoPricePolicy = NoPricePolicyReject
	}
	if !hasPath(root, "storage", "backend") {
		c.Storage.Backend = StorageBackendMemory
	}

	cb := c.Routing.CircuitBreaker
	if !hasPath(root, "routing", "circuit_breaker", "enabled") {
		cb.Enabled = true
	}
	if !hasPath(root, "routing", "circuit_breaker", "failure_threshold") {
		cb.FailureThreshold = defaultFailureThreshold
	}
	if !hasPath(root, "routing", "circuit_breaker", "failure_ratio_bps") {
		cb.FailureRatioBPS = defaultFailureRatioBPS
	}
	if !hasPath(root, "routing", "circuit_breaker", "window") {
		cb.Window = defaultCircuitWindow
	}
	if !hasPath(root, "routing", "circuit_breaker", "min_requests") {
		cb.MinRequests = defaultMinRequests
	}
	if !hasPath(root, "routing", "circuit_breaker", "cooldown") {
		cb.Cooldown = defaultCooldown
	}
	if !hasPath(root, "routing", "circuit_breaker", "half_open_successes") {
		cb.HalfOpenSuccesses = defaultHalfOpenSuccesses
	}
	c.Routing.CircuitBreaker = cb
}

// hasPath reports whether every key in path exists in the mapping tree rooted
// at node. It walks only explicit mapping keys; there is no merge-key support.
func hasPath(node *yaml.Node, path ...string) bool {
	current := node
	if current == nil {
		return false
	}
	if current.Kind == yaml.DocumentNode && len(current.Content) > 0 {
		current = current.Content[0]
	}
	for _, key := range path {
		if current.Kind != yaml.MappingNode {
			return false
		}
		next := (*yaml.Node)(nil)
		for i := 0; i+1 < len(current.Content); i += 2 {
			name := current.Content[i]
			if name.Kind == yaml.ScalarNode && name.Value == key {
				next = current.Content[i+1]
				break
			}
		}
		if next == nil {
			return false
		}
		current = next
	}
	return true
}
