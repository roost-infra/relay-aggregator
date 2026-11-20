package config

import (
	"strings"
	"testing"
	"time"
)

func TestSessionAffinityDefaultsAndPartialSection(t *testing.T) {
	// Absent section (and absent context_compression entirely): the documented
	// enabled default still applies, because affinity is only consulted when
	// the engine exists.
	cfg, err := Parse(withoutCompressionSection(t))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	sa := cfg.ContextCompression.SessionAffinity
	if !sa.Enabled || sa.ChainTTL != 24*time.Hour {
		t.Fatalf("absent-section defaults = %+v, want enabled/24h", sa)
	}

	// A partial nested section keeps the enabled default but honors chain_ttl.
	body := string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  session_affinity:
    chain_ttl: 2h
`
	cfg, err = Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse partial: %v", err)
	}
	sa = cfg.ContextCompression.SessionAffinity
	if !sa.Enabled || sa.ChainTTL != 2*time.Hour {
		t.Fatalf("partial section = %+v, want enabled/2h", sa)
	}

	// An explicit false must survive (bool defaults are the classic trap).
	body = string(withoutCompressionSection(t)) + `
context_compression:
  enabled: true
  session_affinity:
    enabled: false
`
	cfg, err = Parse([]byte(body))
	if err != nil {
		t.Fatalf("Parse disabled: %v", err)
	}
	if cfg.ContextCompression.SessionAffinity.Enabled {
		t.Fatal("explicit session_affinity.enabled=false was overwritten")
	}
	if cfg.ContextCompression.SessionAffinity.ChainTTL != 24*time.Hour {
		t.Fatalf("chain ttl = %s, want 24h", cfg.ContextCompression.SessionAffinity.ChainTTL)
	}
}

func TestSessionAffinityValidation(t *testing.T) {
	base := func() *Config {
		cfg, err := Parse(withoutCompressionSection(t))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		defaults := DefaultContextCompressionConfig()
		defaults.Enabled = true
		defaults.Shadow = false
		cfg.ContextCompression = defaults
		return cfg
	}
	for _, tc := range []struct {
		name string
		ttl  time.Duration
		want string
	}{
		{"zero", 0, "session_affinity.chain_ttl"},
		{"negative", -time.Minute, "session_affinity.chain_ttl"},
		{"too long", 1000 * time.Hour, "session_affinity.chain_ttl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base()
			cfg.ContextCompression.SessionAffinity.ChainTTL = tc.ttl
			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate = %v, want containing %q", err, tc.want)
			}
		})
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
}
